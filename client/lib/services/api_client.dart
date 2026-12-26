// API-клиент MVP-1 (ТЗ v1.1, раздел 6). Все вызовы /api/v1/*.
//
// Auth/401 (финальный список п.3):
//   • ensureSession() — авторегистрация при старте ДО любых запросов;
//   • токены хранятся в secure_storage, при недоступности Keystore —
//     фоллбек в SharedPreferences (services/token_store.dart);
//   • ровно 1 авто-повтор при 401: refresh → при неудаче перерегистрация
//     device_id (сервер вернёт того же игрока) → повтор исходного запроса;
//   • без токена ни один запрос не отправляется (радар ждёт сессию).
import 'dart:async';
import 'dart:convert';

import 'package:http/http.dart' as http;

import '../models.dart';
import 'device_attestation.dart';
import 'sensor_trace.dart';
import 'token_store.dart';

class ApiException implements Exception {
  final int statusCode;
  final String message;
  ApiException(this.statusCode, this.message);

  @override
  String toString() => 'ApiException($statusCode): $message';
}

/// Доступ к API из глубины экранов без контекста.
class ApiClientHolder {
  static ApiClient? instance;
}

class ApiClient {
  final String baseUrl; // например https://shards.example.com
  final http.Client _http = http.Client();

  String? _access;
  String? _refresh;
  DateTime _accessExp = DateTime.fromMillisecondsSinceEpoch(0);
  final _refreshController = StreamController<String>.broadcast();
  Future<void>? _ensureSession; // single-flight гарантия сессии

  /// Ключ хранения адреса кошелька Kavery (общий для онбординга/профиля).
  static const kaveryAddressKey = 'shards.kavery_address';

  ApiClient({required this.baseUrl});

  String? get accessToken => _access;

  /// Сессия готова: токен есть — можно слать запросы (гейт радара).
  bool get hasSession => _access != null;

  /// Поток событий «нужен новый access» (для WS-переподключения).
  Stream<String> get onAccessRefreshed => _refreshController.stream;

  // ── Auth (ТЗ 3.3) ──

  /// Гарантия сессии ДО любых запросов: восстановить сохранённые токены
  /// или авторегистрация device_id. Идемпотентно, без гонок (single-flight).
  /// При ошибке флаг сбрасывается — можно повторить (сервер мог вернуться).
  Future<void> ensureSession() {
    return _ensureSession ??= _ensureSessionNow().catchError((Object e) {
      _ensureSession = null; // разрешить повторную попытку
      throw e;
    });
  }

  Future<void> _ensureSessionNow() async {
    if (_access != null) return;
    await _restoreTokens();
    if (_access != null) return;
    final id = await DeviceIdentity().deviceId;
    final addr = await TokenStore.read(kaveryAddressKey);
    await register(id, await getDeviceAttestation(), kaveryAddress: addr);
  }

  Future<void> register(
    String deviceId,
    String deviceAttestation, {
    String? kaveryAddress,
  }) async {
    final body = <String, dynamic>{
      'device_id': deviceId,
      'device_attestation': deviceAttestation,
    };
    // Привязка кошелька Kavery при регистрации: только публичный адрес.
    if (kaveryAddress != null && isValidKaveryAddress(kaveryAddress)) {
      body['kavery_address'] = kaveryAddress;
    }
    final out = await _call('POST', '/api/v1/auth/register', body: body, bare: true);
    _applyTokens(out);
    await _persistTokens();
  }

  Future<void> refresh() async {
    final out = await _call('POST', '/api/v1/auth/refresh',
        body: {'refresh_token': _refresh}, bare: true);
    _applyTokens(out);
    await _persistTokens();
  }

  void _applyTokens(Map<String, dynamic> out) {
    _access = out['access_token'] as String?;
    _refresh = out['refresh_token'] as String?;
    final exp = (out['expires_in'] as num?)?.toInt() ?? 900;
    _accessExp = DateTime.now().add(Duration(seconds: exp - 30));
    if (_access != null) _refreshController.add(_access!);
  }

  // ── Хранение сессии: secure_storage → SharedPreferences (fallback) ──

  static const _kAccess = 'shards.access';
  static const _kRefresh = 'shards.refresh';
  static const _kExp = 'shards.access_exp';

  Future<void> _persistTokens() async {
    final a = _access, r = _refresh;
    if (a != null) await TokenStore.write(_kAccess, a);
    if (r != null) await TokenStore.write(_kRefresh, r);
    await TokenStore.write(_kExp, _accessExp.millisecondsSinceEpoch.toString());
  }

  Future<void> _restoreTokens() async {
    final r = await TokenStore.read(_kRefresh);
    if (r == null || r.isEmpty) return;
    _refresh = r;
    _access = await TokenStore.read(_kAccess);
    final expMs = int.tryParse(await TokenStore.read(_kExp) ?? '') ?? 0;
    _accessExp = DateTime.fromMillisecondsSinceEpoch(expMs);
    if (_access == null || DateTime.now().isAfter(_accessExp)) {
      try {
        await refresh();
      } catch (_) {
        // refresh-токен недействителен — перерегистрируемся (тот же device_id,
        // сервер вернёт того же игрока).
        _access = null;
      }
    }
  }

  Future<String> _token() async {
    if (_access == null) throw ApiException(401, 'нет сессии');
    if (DateTime.now().isAfter(_accessExp)) await refresh();
    return _access!;
  }

  // ── User (ТЗ 3.4) ──

  Future<Profile> me() async {
    final out = await _call('GET', '/api/v1/me');
    return Profile.fromJson(out);
  }

  /// Привязка адреса кошелька Kavery («0x» + 40 hex). Приватный ключ
  /// в приложение НЕ вводится — только публичный адрес для выплат.
  Future<Profile> setWallet(String kaveryAddress) async {
    final out = await _call('PATCH', '/api/v1/me/wallet',
        body: {'kavery_address': kaveryAddress});
    return Profile.fromJson(out);
  }

  Future<Profile> updateSettings({required int radarRadiusM}) async {
    final out = await _call('PATCH', '/api/v1/me/settings',
        body: {'radar_radius_m': radarRadiusM});
    return Profile.fromJson(out);
  }

  // ── Spawns (ТЗ 3.1, 6) ──

  /// Сканирование: сервер прогоняет алгоритм спавна для игрока в точке.
  Future<Spawn?> scan({required GeoPoint at}) async {
    final out = await _call('POST', '/api/v1/spawns/scan',
        body: {'lat': at.lat, 'lng': at.lng}, allowConflict: true);
    if (out.isEmpty) return null; // 409: лимит/нет кандидатов — норма (ТЗ 13)
    return Spawn.fromJson(out);
  }

  Future<List<Spawn>> nearby({required GeoPoint at, double radius = 500}) async {
    final out = await _call(
        'GET', '/api/v1/spawns/nearby?lat=${at.lat}&lng=${at.lng}&radius=$radius');
    final list = (out['spawns'] as List?) ?? const [];
    return list.map((e) => Spawn.fromJson(e as Map<String, dynamic>)).toList();
  }

  Future<Map<String, dynamic>> verifySpawn(String spawnId) =>
      _call('GET', '/api/v1/spawns/$spawnId/verify');

  // ── Attestations (ТЗ 3.2, 6) ──

  Future<Map<String, dynamic>> attest({
    required String spawnId,
    required GeoPoint point,
    required String deviceAttestation,
    required List<Map<String, dynamic>> sensorTrace,
  }) async {
    return _call('POST', '/api/v1/attestations', body: {
      'spawn_id': spawnId,
      'timestamp': DateTime.now().millisecondsSinceEpoch,
      'point': point.toJson(),
      'device_attestation': deviceAttestation,
      'sensor_trace': sensorTrace,
    });
  }

  // ── Chain (ТЗ 6) ──

  Future<List<Batch>> batches({int limit = 20}) async {
    final out = await _call('GET', '/api/v1/chain/batches?limit=$limit');
    final list = (out['batches'] as List?) ?? const [];
    return list.map((e) => Batch.fromJson(e as Map<String, dynamic>)).toList();
  }

  // ── общий механизм ──

  /// bare=true — для auth-запросов (register/refresh): без ensureSession
  /// и без 401-повтора (иначе рекурсия).
  Future<Map<String, dynamic>> _call(
    String method,
    String path, {
    Map<String, dynamic>? body,
    bool allowConflict = false,
    bool bare = false,
    bool retried = false,
  }) async {
    // Регистрация/восстановление сессии — до ЛЮБОГО запроса.
    if (!bare) await ensureSession();
    // Без токена запрос не отправляется (радар не шлёт запросы без токена).
    final token = await _token();
    final uri = Uri.parse('$baseUrl$path');
    final req = http.Request(method, uri)
      ..headers['Authorization'] = 'Bearer $token'
      ..headers['Content-Type'] = 'application/json';
    if (body != null) req.body = jsonEncode(body);
    final resp = await _http.send(req);
    final text = await resp.stream.bytesToString();
    // Ровно 1 авто-повтор при 401: refresh → перерегистрация → исходный запрос.
    if (resp.statusCode == 401 && !bare && !retried) {
      try {
        await refresh();
      } catch (_) {
        _access = null;
        final id = await DeviceIdentity().deviceId;
        final addr = await TokenStore.read(kaveryAddressKey);
        await register(id, await getDeviceAttestation(), kaveryAddress: addr);
      }
      return _call(method, path,
          body: body, allowConflict: allowConflict, retried: true);
    }
    if (resp.statusCode >= 200 && resp.statusCode < 300) {
      return text.isEmpty ? <String, dynamic>{} : jsonDecode(text) as Map<String, dynamic>;
    }
    if (resp.statusCode == 409 && allowConflict) return <String, dynamic>{};
    String msg = 'HTTP ${resp.statusCode}';
    try {
      msg = ((jsonDecode(text) as Map<String, dynamic>)['error'] as String?) ?? msg;
    } catch (_) {}
    throw ApiException(resp.statusCode, msg);
  }
}

// API-клиент MVP-1 (ТЗ v1.1, раздел 6). Все вызовы /api/v1/*.
//
// Auth/401 (финальный список п.3, п.4):
//   • ensureSession() — регистрация device_id при старте ДО любых запросов
//     (/me, /spawns/scan, /spawns/nearby, /attestations);
//   • device_id и access_token хранятся в SharedPreferences (+ память),
//     TokenStore; flutter_secure_storage убран — на Android из-за него
//     терялся токен;
//   • device_attestation: реальный токен устройства; если он пуст или сбор
//     упал — константа «dddddddddddddddddddddddddddddddd» (сервер её
//     принимает, длина ≥16);
//   • register/refresh — «bare»-запросы: БЕЗ Authorization и без гейта
//     по токену (токена ещё нет — раньше именно из-за этого register
//     падал с «ApiException(401): нет сессии», не доходя до сервера);
//   • все остальные запросы несут Authorization: Bearer <access_token>;
//   • ровно 1 авто-повтор при 401 на любом запросе, кроме register:
//     перерегистрация device_id → новый токен → повтор исходного запроса;
//   • без токена ни один обычный запрос не отправляется (радар ждёт сессию).
import 'dart:async';
import 'dart:convert';

import 'package:http/http.dart' as http;

import '../models.dart';
import 'device_attestation.dart';
import 'sensor_trace.dart';
import 'token_store.dart';

/// Фоллбек-аттестация (финальный список п.3): принимается сервером MVP-1
/// (BasicVerifier — только проверка длины), используется, если реальный
/// attestation пуст или его получение упало.
const fallbackDeviceAttestation =
    'dddddddddddddddddddddddddddddddd';

/// Таймаут одного HTTP-запроса: защита от «вечного» ожидания (экран профиля
/// дополнительно ограничивает себя 5 с поверх этого).
const defaultRequestTimeout = Duration(seconds: 15);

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
  final http.Client _http;

  String? _access;
  String? _refresh;
  DateTime _accessExp = DateTime.fromMillisecondsSinceEpoch(0);
  final _refreshController = StreamController<String>.broadcast();
  Future<void>? _ensureSession; // single-flight гарантия сессии

  /// Ключ хранения адреса кошелька Kavery (общий для онбординга/профиля).
  static const kaveryAddressKey = 'shards.kavery_address';

  ApiClient({required this.baseUrl, http.Client? httpClient})
      : _http = httpClient ?? http.Client();

  String? get accessToken => _access;

  /// Сохранённый адрес кошелька Kavery (TokenStore) или null, если ещё
  /// не привязан. Только публичный адрес; приватный ключ не хранится.
  Future<String?> get kaveryAddress => TokenStore.read(kaveryAddressKey);

  /// Запомнить адрес кошелька Kavery (TokenStore) локально (уходит на сервер при следующей
  /// перерегистрации device_id).
  Future<bool> saveKaveryAddress(String addr) =>
      TokenStore.write(kaveryAddressKey, addr);

  /// Сессия готова: токен есть — можно слать запросы (гейт радара).
  bool get hasSession => _access != null;

  /// Поток событий «нужен новый access» (для WS-переподключения).
  Stream<String> get onAccessRefreshed => _refreshController.stream;

  // ── Auth (ТЗ 3.3) ──

  /// Гарантия сессии ДО любых запросов: восстановить сохранённые токены
  /// или зарегистрировать device_id. Идемпотентно, без гонок (single-flight).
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
    // Фоллбек: пустая/упавшая аттестация не должна ломать регистрацию.
    final att = deviceAttestation.isEmpty
        ? fallbackDeviceAttestation
        : deviceAttestation;
    final body = <String, dynamic>{
      'device_id': deviceId,
      'device_attestation': att,
    };
    // Привязка кошелька Kavery при регистрации: только публичный адрес.
    // Пустое значение — норма (можно привязать позже в профиле).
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

  // ── Хранение сессии: SharedPreferences + память (TokenStore) ──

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

  /// [traceIncomplete] — MVP-фоллбек (ТЗ-Архимед п.3): датчики недоступны
  /// или стримы не дали ≥3 точек. Подача уходит с флагом вместо отказа —
  /// сервер принимает её (attestation.Request.TraceIncomplete), а не
  /// отклоняет «sensor_trace не прошёл проверку» до награды.
  Future<Map<String, dynamic>> attest({
    required String spawnId,
    required GeoPoint point,
    required String deviceAttestation,
    required List<Map<String, dynamic>> sensorTrace,
    bool traceIncomplete = false,
  }) async {
    final body = <String, dynamic>{
      'spawn_id': spawnId,
      'timestamp': DateTime.now().millisecondsSinceEpoch,
      'point': point.toJson(),
      'device_attestation': deviceAttestation,
      'sensor_trace': sensorTrace,
    };
    if (traceIncomplete) body['trace_incomplete'] = true;
    return _call('POST', '/api/v1/attestations', body: body);
  }

  // ── Chain (ТЗ 6) ──

  Future<List<Batch>> batches({int limit = 20}) async {
    final out = await _call('GET', '/api/v1/chain/batches?limit=$limit');
    final list = (out['batches'] as List?) ?? const [];
    return list.map((e) => Batch.fromJson(e as Map<String, dynamic>)).toList();
  }

  // ── Season (ТЗ 4.1 п.5: кооп-цель сезона «Город собрал X / N») ──

  /// Прогресс кооп-цели сезона: сколько город собрал всего, сколько из
  /// этого у текущего игрока, какая цель (SEASON_GOAL сервера).
  Future<SeasonGoal> seasonGoal() async {
    final out = await _call('GET', '/api/v1/season/goal');
    return SeasonGoal.fromJson(out);
  }

  // ── общий механизм ──

  /// bare=true — для auth-запросов (register/refresh): без ensureSession,
  /// БЕЗ заголовка Authorization и без 401-повтора (иначе рекурсия).
  Future<Map<String, dynamic>> _call(
    String method,
    String path, {
    Map<String, dynamic>? body,
    bool allowConflict = false,
    bool bare = false,
    bool retried = false,
  }) async {
    // Регистрация/восстановление сессии — до ЛЮБОГО обычного запроса.
    if (!bare) await ensureSession();
    final uri = Uri.parse('$baseUrl$path');
    final req = http.Request(method, uri)
      ..headers['Content-Type'] = 'application/json';
    // bare: токена может не быть — запрос без Authorization (иначе register
    // никогда не выполнился бы). Все обычные запросы — Bearer <token>.
    if (!bare) {
      final token = await _token();
      req.headers['Authorization'] = 'Bearer $token';
    }
    if (body != null) req.body = jsonEncode(body);
    final resp = await _http
        .send(req)
        .then((r) => r.stream.bytesToString().then((t) => (r, t)))
        .timeout(defaultRequestTimeout);
    final (httpResponse, text) = resp;
    final code = httpResponse.statusCode;
    // Ровно 1 авто-повтор при 401 (кроме auth-запросов): перерегистрация
    // device_id → новый токен → повтор исходного запроса.
    if (code == 401 && !bare && !retried) {
      _access = null;
      final id = await DeviceIdentity().deviceId;
      final addr = await TokenStore.read(kaveryAddressKey);
      await register(id, await getDeviceAttestation(), kaveryAddress: addr);
      return _call(method, path,
          body: body, allowConflict: allowConflict, retried: true);
    }
    if (code >= 200 && code < 300) {
      return text.isEmpty ? <String, dynamic>{} : jsonDecode(text) as Map<String, dynamic>;
    }
    if (code == 409 && allowConflict) return <String, dynamic>{};
    String msg = 'HTTP $code';
    try {
      msg = ((jsonDecode(text) as Map<String, dynamic>)['error'] as String?) ?? msg;
    } catch (_) {}
    throw ApiException(code, msg);
  }
}

// API-клиент MVP-1 + античит-контур (ТЗ v1.1 раздел 6, ТЗ «закрыть
// читерство» п.2/п.9). Все вызовы /api/v1/*.
//
// Auth/401:
//   • ensureSession() — TEE-регистрация device_id при старте ДО любых
//     запросов: /device/challenge → ключ AndroidKeyStore → /auth/register.
//     Без валидной TEE-аттестации регистрации НЕТ (сервер отвечает
//     403 device_attestation_required, клиент не шлёт фоллбеков);
//   • device_id и access_token хранятся в SharedPreferences (+ память),
//     TokenStore;
//   • register/refresh — «bare»-запросы: БЕЗ Authorization;
//   • ровно 1 авто-повтор при 401 на любом запросе, кроме register;
//   • без токена ни один обычный запрос не отправляется (радар ждёт сессию).
//
// trace_incomplete УДАЛЁН: сервер отвечает 422 trace_incomplete_not_allowed
// и ставит флаг — клиент не отправляет поле вовсе (ТЗ п.3).
import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:http/http.dart' as http;

import '../models.dart';
import 'device_attestation.dart';
import 'token_store.dart';

/// Таймаут одного HTTP-запроса.
const defaultRequestTimeout = Duration(seconds: 15);

/// Максимум авто-повторов при сетевых сбоях (SocketException «Network is
/// unreachable» errno 101 и т.п.). Полевой случай 29.12: после сброса
/// мобильного радио первые секунды все соединения падают с errno 101 —
/// без повтора игрок видел ошибку и был обязан жать «Повторить» вручную.
const _maxNetworkRetries = 2;

class ApiException implements Exception {
  final int statusCode;
  final String message;
  /// Машиночитаемый код ошибки сервера (trace_too_short, mock_location, …).
  final String code;
  /// Секунды до повторной попытки (429 spawn_cooldown / scan_rate_limit:
  /// retry_after_sec + Retry-After от сервера) — обратный отсчёт в UI.
  final int retryAfterSec;
  ApiException(this.statusCode, this.message,
      {this.code = '', this.retryAfterSec = 0});

  @override
  String toString() => 'ApiException($statusCode): $message';
}

/// Человекочитаемый текст любой ошибки для статуса на экране: сетевые
/// исключения переводятся в понятную «Нет сети…», коды сервера — в подсказку
/// (что делать), а не в сырой дамп класса исключения.
String friendlyError(Object e) {
  if (e is ApiException) {
    switch (e.code) {
      case 'spawn_cooldown':
        final s = e.retryAfterSec > 0 ? e.retryAfterSec : 120;
        return 'Cooldown: новый осколок появится через ~$s с '
            '(пауза после предыдущего)';
      case 'scan_rate_limit':
        return 'Слишком часто: не чаще 1 скана в 15 с — подожди немного';
      case 'gps_inaccurate':
        return 'GPS слишком неточен (нужно ≤30 м) — '
            'выйди на открытое место и подожди пару секунд';
      case 'gps_stale':
        return 'Нет свежего GPS-фикса — выйди на открытое место';
      case 'no_candidates':
        return 'Рядом не нашлось места для осколка — пройди немного и повтори';
      case 'district_limit':
        return 'В этом районе слишком много осколков за час — попробуй позже';
      case 'shadowbanned':
        return 'Сканы недоступны (проверка аккаунта)';
    }
    return e.message;
  }
  final s = e.toString();
  if (s.contains('SocketException') ||
      s.contains('Connection failed') ||
      s.contains('Network is unreachable') ||
      s.contains('Connection refused')) {
    return 'Нет сети — проверь мобильные данные/Wi-Fi (если только что '
        'включал авиарежим — сети нужен 10–20 с на подъём) и повтори';
  }
  if (s.contains('TimeoutException')) {
    return 'Сервер не отвечает (таймаут) — попробуй ещё раз';
  }
  return s;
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

  /// Сохранённый адрес кошелька Kavery (TokenStore) или null.
  Future<String?> get kaveryAddress => TokenStore.read(kaveryAddressKey);

  /// Запомнить адрес кошелька Kavery (TokenStore) локально.
  Future<bool> saveKaveryAddress(String addr) =>
      TokenStore.write(kaveryAddressKey, addr);

  /// Сессия готова: токен есть — можно слать запросы (гейт радара).
  bool get hasSession => _access != null;

  /// Поток событий «нужен новый access» (для WS-переподключения).
  Stream<String> get onAccessRefreshed => _refreshController.stream;

  // ── Auth (ТЗ 3.3 + античит п.2) ──

  /// Гарантия сессии ДО любых запросов: TEE-регистрация device_id.
  /// Идемпотентно, без гонок (single-flight). Без TEE — IntegrityException.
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
    await register(id, kaveryAddress: addr);
  }

  /// TEE-регистрация: challenge (kind=register) → ключ AndroidKeyStore →
  /// POST /auth/register. Без валидной аттестации регистрации нет (ТЗ п.2).
  Future<void> register(
    String deviceId, {
    String? kaveryAddress,
  }) async {
    final challenge = await deviceChallenge(kind: 'register', deviceId: deviceId);
    final proof =
        await IntegrityChannel.generateKeyAttestation(challenge: challenge);
    final body = <String, dynamic>{
      'device_id': deviceId,
      'device_attestation': proof.toJson(),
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
        // refresh-токен недействителен — TEE-перерегистрация (тот же device_id,
        // сервер вернёт того же игрока и пере-привяжет ключ).
        _access = null;
      }
    }
  }

  Future<String> _token() async {
    if (_access == null) throw ApiException(401, 'нет сессии');
    return _access!;
  }

  // ── Device challenges (античит п.2/п.9) ──

  /// POST /api/v1/device/challenge: kind=register (без JWT, привязка к
  /// device_id) или kind=device_proof (с JWT, привязка к пользователю).
  Future<DeviceChallenge> deviceChallenge({
    String kind = 'register',
    String? deviceId,
  }) async {
    final out = await _call('POST', '/api/v1/device/challenge',
        body: {'device_id': deviceId ?? '', 'kind': kind},
        bare: kind != 'device_proof');
    return DeviceChallenge.fromJson(out);
  }

  /// POST /api/v1/attestations/challenge: одноразовый challenge, привязанный
  /// к user+spawn (ТЗ п.5.1). Сбор трассы стартует ПОСЛЕ его получения.
  Future<AttestationChallenge> attestationChallenge(String spawnId) async {
    final out = await _call('POST', '/api/v1/attestations/challenge',
        body: {'spawn_id': spawnId});
    return DeviceChallenge.fromJson(out);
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

  // ── Spawns (ТЗ 3.1 + античит п.4) ──

  /// Скан персонального спавна: location + device_proof (TEE-подпись
  /// challenge kind=device_proof). 409 (активный осколок/лимиты) — норма
  /// (ТЗ 13): при spawn_already_active возвращается текущий осколок.
  Future<Spawn?> scan({
    required double lat,
    required double lng,
    required double accuracyM,
    required DeviceProof deviceProof,
    bool mockDetected = false,
  }) async {
    final body = <String, dynamic>{
      'location': {
        'lat': lat,
        'lng': lng,
        'accuracy_m': accuracyM,
        'timestamp_ms': DateTime.now().millisecondsSinceEpoch,
      },
      'device_proof': deviceProof.toJson(),
      'mock_detected': mockDetected,
    };
    final resp = await _raw('POST', '/api/v1/spawns/scan', body);
    if (resp.$1 >= 200 && resp.$1 < 300) {
      return Spawn.fromJson(resp.$2);
    }
    if (resp.$1 == 409) {
      // spawn_already_active: тело содержит текущий осколок — покажем его.
      final cur = resp.$2['spawn'];
      if (cur is Map<String, dynamic>) {
        try {
          return Spawn.fromJson(cur);
        } catch (_) {/* норма: лимиты/нет кандидатов */}
      }
      return null;
    }
    throw ApiException(resp.$1, resp.$2['error'] as String? ?? 'HTTP ${resp.$1}',
        code: resp.$2['code'] as String? ?? '',
        retryAfterSec: (resp.$2['retry_after_sec'] as num?)?.toInt() ?? 0);
  }

  Future<List<Spawn>> nearby({required GeoPoint at, double radius = 500}) async {
    final out = await _call(
        'GET', '/api/v1/spawns/nearby?lat=${at.lat}&lng=${at.lng}&radius=$radius');
    final list = (out['spawns'] as List?) ?? const [];
    return list.map((e) => Spawn.fromJson(e as Map<String, dynamic>)).toList();
  }

  Future<Map<String, dynamic>> verifySpawn(String spawnId) =>
      _call('GET', '/api/v1/spawns/$spawnId/verify');

  // ── Attestations (ТЗ п.5/п.9) ──

  /// Аттестация: challenge_id + трасса 12–20 точек + TEE-аттестация +
  /// trace_hash (SHA256(canonical_json)). Поле trace_incomplete НЕ
  /// отправляется — сервер отклоняет его с 422 и флагом (ТЗ п.3).
  Future<Map<String, dynamic>> attest({
    required String spawnId,
    required AttestationChallenge challenge,
    required DeviceProof deviceAttestation,
    required List<TracePoint> sensorTrace,
    required String traceHash,
  }) async {
    final last = sensorTrace.last;
    final body = <String, dynamic>{
      'spawn_id': spawnId,
      'timestamp': DateTime.now().millisecondsSinceEpoch,
      'point': {'lat': last.lat, 'lng': last.lng},
      'challenge_id': challenge.challengeId,
      'device_attestation': deviceAttestation.toJson(),
      'sensor_trace': sensorTrace.map((p) => p.toJson()).toList(),
      'trace_hash': traceHash,
    };
    final resp = await _raw('POST', '/api/v1/attestations', body);
    if (resp.$1 >= 200 && resp.$1 < 300) {
      return resp.$2;
    }
    throw ApiException(resp.$1, resp.$2['error'] as String? ?? 'HTTP ${resp.$1}',
        code: resp.$2['code'] as String? ?? '');
  }

  // ── Chain (ТЗ 6) ──

  Future<List<Batch>> batches({int limit = 20}) async {
    final out = await _call('GET', '/api/v1/chain/batches?limit=$limit');
    final list = (out['batches'] as List?) ?? const [];
    return list.map((e) => Batch.fromJson(e as Map<String, dynamic>)).toList();
  }

  // ── Season (ТЗ 4.1 п.5: кооп-цель сезона «Город собрал X / N») ──

  Future<SeasonGoal> seasonGoal() async {
    final out = await _call('GET', '/api/v1/season/goal');
    return SeasonGoal.fromJson(out);
  }

  // ── общий механизм ──

  /// bare=true — для auth/challenge-запросов без токена.
  Future<Map<String, dynamic>> _call(
    String method,
    String path, {
    Map<String, dynamic>? body,
    bool allowConflict = false,
    bool bare = false,
    bool retried = false,
  }) async {
    final (code, out) = await _raw(method, path, body, bare: bare);
    // Ровно 1 авто-повтор при 401 (кроме auth-запросов): TEE-перерегистрация
    // → новый токен → повтор исходного запроса.
    if (code == 401 && !bare && !retried) {
      _access = null;
      final id = await DeviceIdentity().deviceId;
      final addr = await TokenStore.read(kaveryAddressKey);
      await register(id, kaveryAddress: addr);
      return _call(method, path,
          body: body, allowConflict: allowConflict, retried: true);
    }
    if (code >= 200 && code < 300) {
      return out;
    }
    if (code == 409 && allowConflict) return <String, dynamic>{};
    throw ApiException(code, out['error'] as String? ?? 'HTTP $code',
        code: out['code'] as String? ?? '',
        retryAfterSec: (out['retry_after_sec'] as num?)?.toInt() ?? 0);
  }

  /// _raw — низкоуровневый вызов: (status, decoded body).
  Future<(int, Map<String, dynamic>)> _raw(
    String method,
    String path,
    Map<String, dynamic>? body, {
    bool bare = false,
  }) async {
    // Регистрация/восстановление сессии — до ЛЮБОГО обычного запроса.
    if (!bare) await ensureSession();
    final uri = Uri.parse('$baseUrl$path');
    final req = http.Request(method, uri)
      ..headers['Content-Type'] = 'application/json';
    if (!bare) {
      final token = await _token();
      req.headers['Authorization'] = 'Bearer $token';
    }
    if (body != null) req.body = jsonEncode(body);

    // Сетевой авто-повтор (полевой случай 29.12, errno 101): сразу после
    // сброса мобильного радио соединения пару секунд падают с «Network is
    // unreachable». Повторяем ТОЛЬКО connect-фазу (сервер гарантированно не
    // получил запрос) и таймауты GET (чтение безопасно повторить). POST с
    // потерянным ответом не повторяем — сервер мог уже обработать запрос.
    final (httpResponse, text) = await _sendWithRetry(req);
    final code = httpResponse.statusCode;
    Map<String, dynamic> out = {};
    if (text.isNotEmpty) {
      try {
        out = jsonDecode(text) as Map<String, dynamic>;
      } catch (_) {
        out = {'error': text};
      }
    }
    return (code, out);
  }

  /// Отправка с авто-повтором при сетевых сбоях (см. _raw).
  Future<(http.StreamedResponse, String)> _sendWithRetry(http.Request req) async {
    var attempt = 0;
    while (true) {
      attempt++;
      try {
        final r = await _http.send(req).timeout(defaultRequestTimeout);
        final text =
            await r.stream.bytesToString().timeout(defaultRequestTimeout);
        return (r, text);
      } on SocketException {
        // Соединение не установлено — сервер запрос не получил: можно повторить.
        if (attempt > _maxNetworkRetries) rethrow;
      } on http.ClientException catch (e) {
        // http-пакет оборачивает connect-ошибки в ClientException; повторяем
        // connect-фазу для всех запросов, обрыв чтения — только для GET.
        final connectPhase = e.message.contains('Failed host lookup') ||
            e.message.contains('Connection refused') ||
            e.message.contains('Connection failed') ||
            e.message.contains('Network is unreachable') ||
            e.message.contains('Connection reset');
        if (attempt > _maxNetworkRetries ||
            (req.method != 'GET' && !connectPhase)) {
          rethrow;
        }
      } on TimeoutException {
        // Таймаут: GET безопасно повторить (чтение), POST — нет.
        if (attempt > _maxNetworkRetries || req.method != 'GET') rethrow;
      }
      await Future.delayed(Duration(milliseconds: 700 * attempt));
    }
  }
}

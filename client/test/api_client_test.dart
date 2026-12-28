// Тесты API-клиента античит-контура (ТЗ «закрыть читерство» п.2/п.9):
//   • TEE-регистрация: device/challenge → ключ → register (bare, без
//     Authorization), повторный register — тот же игрок;
//   • 401 → ровно один повторный register → retry с новым токеном;
//   • скан с device_proof: challenge (kind=device_proof) → TEE → POST scan
//     с location + device_proof (никаких плоских lat/lng);
//   • 409 spawn_already_active возвращает текущий осколок;
//   • attestation challenge → attest с challenge_id + trace_hash;
//   • trace_incomplete НЕ отправляется вовсе (ТЗ п.3);
//   • фоллбек-аттестации больше не существует.
import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;
import 'package:kavery_shards/models.dart';
import 'package:kavery_shards/services/api_client.dart';
import 'package:kavery_shards/services/device_attestation.dart';
import 'package:kavery_shards/services/token_store.dart';
import 'package:shared_preferences/shared_preferences.dart';

import 'fake_integrity.dart';

/// Мок-HTTP: запоминает каждый запрос, ответ выдаёт responder-у.
class FakeHttpClient extends http.BaseClient {
  final List<http.Request> sent = [];

  final Future<http.Response> Function(FakeHttpClient client, http.Request request)
      responder;

  FakeHttpClient(this.responder);

  int get registerCount =>
      sent.where((r) => r.url.path == '/api/v1/auth/register').length;

  @override
  Future<http.StreamedResponse> send(http.BaseRequest base) async {
    final request = base as http.Request;
    sent.add(request);
    final response = await responder(this, request);
    return http.StreamedResponse(
      Stream.fromIterable([response.bodyBytes]),
      response.statusCode,
      headers: response.headers,
    );
  }
}

Future<ApiClient> freshApiClient(FakeHttpClient fake) async {
  SharedPreferences.setMockInitialValues({});
  TokenStore.resetForTests();
  return ApiClient(baseUrl: 'http://test.local', httpClient: fake);
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  setUp(() {
    SharedPreferences.setMockInitialValues({});
    TokenStore.resetForTests();
    mockIntegrityChannel();
  });
  tearDown(resetIntegrityChannel);

  test(
      'TEE-регистрация: challenge → подпись → register → токен → 401 → повтор → retry',
      () async {
    final fake = FakeHttpClient((client, req) async {
      switch (req.url.path) {
        case '/api/v1/device/challenge':
          // kind=register (bare) — challenge привязан к device_id.
          expect((jsonDecode(req.body) as Map<String, dynamic>)['kind'],
              'register');
          expect(req.headers.containsKey('Authorization'), isFalse);
          return deviceChallengeResponse(testChallengeId, testChallengeHex);
        case '/api/v1/auth/register':
          final n = client.registerCount;
          return registerResponse('token-$n');
        case '/api/v1/me':
          if (req.headers['Authorization'] == 'Bearer token-1') {
            return json({'error': 'token expired'}, 401);
          }
          return json({
            'id': 'user-1',
            'balance': 2500000,
            'reputation': 95,
            'settings': {'radar_radius_m': 300},
            'kavery_address': '',
          });
        default:
          return json({'error': 'unexpected path ${req.url.path}'}, 500);
      }
    });
    final api = await freshApiClient(fake);

    final profile = await api.me(); // register → me → 401 → register → retry

    expect(profile.id, 'user-1');
    expect(fake.registerCount, 2,
        reason: 'стартовый register + перерегистрация после 401');

    // 1) challenge идёт ПЕРВЫМ (bare, kind=register).
    expect(fake.sent[0].url.path, '/api/v1/device/challenge');
    // 2) register с device_attestation-объектом (не строкой!).
    final reg = fake.sent[1];
    expect(reg.url.path, '/api/v1/auth/register');
    expect(reg.headers.containsKey('Authorization'), isFalse,
        reason: 'bare-запрос: без Authorization');
    final regBody = jsonDecode(reg.body) as Map<String, dynamic>;
    expect(DeviceIdentity.isValidUUIDv4(regBody['device_id'] as String),
        isTrue,
        reason: 'device_id — случайный UUID v4 (хардкод-фоллбек удалён)');
    final att = regBody['device_attestation'] as Map<String, dynamic>;
    expect(att['challenge_id'], testChallengeId);
    expect((att['cert_chain'] as List).length, 3);
    expect((att['signature_base64'] as String).isNotEmpty, isTrue);
    expect(regBody.containsKey('kavery_address'), isFalse,
        reason: 'пустой адрес кошелька не ломает регистрацию');

    // 3) 401 → ровно один повторный register (challenge + register).
    final paths = fake.sent.map((r) => r.url.path).toList();
    expect(paths.where((p) => p == '/api/v1/auth/register').length, 2);
    expect(paths.where((p) => p == '/api/v1/device/challenge').length, 2);

    // retry исходного запроса с новым токеном.
    expect(fake.sent.last.url.path, '/api/v1/me');
    expect(fake.sent.last.headers['Authorization'], 'Bearer token-2');

    // Токен сохранён — сессия переживёт рестарт.
    expect(await TokenStore.read('shards.access'), 'token-2');
    expect(api.hasSession, isTrue);
  });

  test('скан с device_proof: challenge(kind=device_proof) → TEE → POST scan',
      () async {
    final fake = FakeHttpClient((client, req) async {
      switch (req.url.path) {
        case '/api/v1/device/challenge':
          final body = jsonDecode(req.body) as Map<String, dynamic>;
          if (body['kind'] == 'device_proof') {
            expect(req.headers['Authorization'], 'Bearer tok-1');
            return deviceChallengeResponse('ch-scan-1', testChallengeHex);
          }
          return deviceChallengeResponse(testChallengeId, testChallengeHex);
        case '/api/v1/auth/register':
          return registerResponse('tok-1');
        case '/api/v1/spawns/scan':
          return json({
            'id': 'spawn-1',
            'point': {'lat': 55.76, 'lng': 37.62},
            'seed_server_hash': 'aa' * 32,
            'status': 'active',
            'reward': 1000000,
            'partner': false,
            'expires_at': DateTime.now().toUtc().add(const Duration(minutes: 10)).toIso8601String(),
            'user_id': 'user-1',
          }, 201);
        default:
          return json({'error': 'unexpected ${req.url.path}'}, 500);
      }
    });
    final api = await freshApiClient(fake);
    await api.ensureSession();

    final challenge = await api.deviceChallenge(kind: 'device_proof');
    expect(challenge.challengeId, 'ch-scan-1');
    final proof = await IntegrityChannel.generateKeyAttestation(challenge: challenge);
    final spawn = await api.scan(
      lat: 55.75,
      lng: 37.61,
      accuracyM: 8,
      deviceProof: proof,
    );

    expect(spawn, isNotNull);
    expect(spawn!.userId, 'user-1', reason: 'спавн персональный (ТЗ п.4.1)');
    final scanReq = fake.sent.last;
    final body = jsonDecode(scanReq.body) as Map<String, dynamic>;
    final loc = body['location'] as Map<String, dynamic>;
    expect(loc['lat'], 55.75);
    expect(loc['lng'], 37.61);
    expect(loc['accuracy_m'], 8);
    expect((loc['timestamp_ms'] as int) > 0, isTrue);
    final dp = body['device_proof'] as Map<String, dynamic>;
    expect(dp['challenge_id'], 'ch-scan-1');
    expect(body.containsKey('lat'), isFalse,
        reason: 'плоский формат больше не отправляется');
  });

  test('409 spawn_already_active возвращает текущий осколок', () async {
    final fake = FakeHttpClient((client, req) async {
      switch (req.url.path) {
        case '/api/v1/device/challenge':
          return deviceChallengeResponse('ch-x', testChallengeHex);
        case '/api/v1/auth/register':
          return registerResponse('tok-1');
        case '/api/v1/spawns/scan':
          return json({
            'error': 'spawn_already_active: у игрока уже есть активный осколок',
            'code': 'spawn_already_active',
            'spawn': {
              'id': 'spawn-current',
              'point': {'lat': 55.76, 'lng': 37.62},
              'status': 'active',
              'reward': 1000000,
              'partner': false,
              'expires_at': DateTime.now().toUtc().add(const Duration(minutes: 10)).toIso8601String(),
            },
          }, 409);
        default:
          return json({'error': 'unexpected ${req.url.path}'}, 500);
      }
    });
    final api = await freshApiClient(fake);
    await api.ensureSession();
    final challenge = await api.deviceChallenge(kind: 'device_proof');
    final proof = await IntegrityChannel.generateKeyAttestation(challenge: challenge);

    final spawn = await api.scan(
      lat: 55.75, lng: 37.61, accuracyM: 8, deviceProof: proof);

    expect(spawn, isNotNull);
    expect(spawn!.id, 'spawn-current',
        reason: '409 возвращает текущий активный осколок (ТЗ п.4.3)');
  });

  test('аттестация: challenge → attest c challenge_id/trace_hash, БЕЗ trace_incomplete',
      () async {
    Map<String, dynamic>? attestBody;
    final fake = FakeHttpClient((client, req) async {
      switch (req.url.path) {
        case '/api/v1/device/challenge':
          return deviceChallengeResponse(testChallengeId, testChallengeHex);
        case '/api/v1/auth/register':
          return registerResponse('tok-1');
        case '/api/v1/attestations/challenge':
          expect(req.headers['Authorization'], 'Bearer tok-1');
          return deviceChallengeResponse('ch-att-1', testChallengeHex);
        case '/api/v1/attestations':
          attestBody = jsonDecode(req.body) as Map<String, dynamic>;
          return json({
            'accepted': true,
            'balance': 1000000,
            'reward': 1000000,
            'attestation': {'id': 'att-1', 'verified': true, 'trace_hash': 'x'},
          }, 201);
        default:
          return json({'error': 'unexpected ${req.url.path}'}, 500);
      }
    });
    final api = await freshApiClient(fake);
    await api.ensureSession();

    final challenge = await api.attestationChallenge('spawn-1');
    expect(challenge.challengeId, 'ch-att-1');
    final proof = await IntegrityChannel.generateKeyAttestation(
        challenge: challenge,
        payloadHashHex: 'spawn-1|deadbeef');
    final trace = [
      const TracePoint(tMs: 0, lat: 55.7501, lng: 37.6182, accuracyM: 8, accM: 9.8, gyroM: 0.05, magM: 47.5, headingDeg: 359.5),
      const TracePoint(tMs: 250, lat: 55.7502, lng: 37.6182, accuracyM: 8.5, accM: 10.2, gyroM: 0.0625, magM: 48.25, headingDeg: 0.5),
    ];
    await api.attest(
      spawnId: 'spawn-1',
      challenge: challenge,
      deviceAttestation: proof,
      sensorTrace: trace,
      traceHash: traceHashOf(trace),
    );

    expect(attestBody, isNotNull);
    expect(attestBody!['challenge_id'], 'ch-att-1');
    expect(attestBody!['trace_hash'], isNotEmpty);
    expect(attestBody!.containsKey('trace_incomplete'), isFalse,
        reason: 'ТЗ п.3: поле trace_incomplete удалено');
    final att = attestBody!['device_attestation'] as Map<String, dynamic>;
    expect(att['challenge_id'], 'ch-att-1');
    final point = attestBody!['point'] as Map<String, dynamic>;
    expect(point['lat'], 55.7502, reason: 'point = последняя точка трассы');
  });

  test('скан-ошибка сервера несёт машиночитаемый код (mock_location и др.)',
      () async {
    final fake = FakeHttpClient((client, req) async {
      switch (req.url.path) {
        case '/api/v1/device/challenge':
          return deviceChallengeResponse(testChallengeId, testChallengeHex);
        case '/api/v1/auth/register':
          return registerResponse('tok-1');
        case '/api/v1/spawns/scan':
          return json({'error': 'mock_location: обнаружена подмена', 'code': 'mock_location'}, 422);
        default:
          return json({'error': 'unexpected ${req.url.path}'}, 500);
      }
    });
    final api = await freshApiClient(fake);
    await api.ensureSession();
    final challenge = await api.deviceChallenge(kind: 'device_proof');
    final proof = await IntegrityChannel.generateKeyAttestation(challenge: challenge);

    await expectLater(
      api.scan(lat: 55.75, lng: 37.61, accuracyM: 8, deviceProof: proof),
      throwsA(isA<ApiException>()
          .having((e) => e.code, 'code', 'mock_location')
          .having((e) => e.statusCode, 'status', 422)),
    );
  });

  test('device_id: случайный UUID v4, стабилен между вызовами', () async {
    final identity = DeviceIdentity();
    final id = await identity.deviceId;
    expect(DeviceIdentity.isValidUUIDv4(id), isTrue,
        reason: 'свежая установка получает случайный UUID v4');
    expect(id, isNot(DeviceIdentity.legacyDefaultDeviceId),
        reason: 'хардкод-фоллбек «11111111-…» удалён');
    expect(await TokenStore.read('shards.device_id'), id);
    expect(await identity.deviceId, id);
    await TokenStore.write('shards.device_id',
        '9f8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d');
    expect(await identity.deviceId, '9f8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d');
    await TokenStore.write('shards.device_id', 'not-a-uuid');
    final regenerated = await identity.deviceId;
    expect(DeviceIdentity.isValidUUIDv4(regenerated), isTrue,
        reason: 'битое значение заменяется новым случайным UUID v4');
    expect(regenerated, isNot(DeviceIdentity.legacyDefaultDeviceId));
  });

  test('фоллбек-аттестации больше НЕТ: без TEE регистрация не отправляется',
      () async {
    var registerHits = 0;
    final fake = FakeHttpClient((client, req) async {
      switch (req.url.path) {
        case '/api/v1/device/challenge':
          return deviceChallengeResponse(testChallengeId, testChallengeHex);
        case '/api/v1/auth/register':
          registerHits++;
          return registerResponse('tok-x');
        default:
          return json({'error': 'unexpected'}, 500);
      }
    });
    resetIntegrityChannel();
    mockIntegrityChannel(keystoreError: 'TEE недоступен');
    final api = await freshApiClient(fake);

    await expectLater(
      api.register('9f8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d'),
      throwsA(isA<IntegrityException>()),
    );
    expect(registerHits, 0,
        reason: 'без TEE регистрация не отправляется вовсе (fail-closed)');
  });
}

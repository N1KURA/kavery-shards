// Интеграционный сценарий финального списка п.8 (мок-HTTP вместо httptest):
//   register → получили токен → запрос с Bearer → 401 → повторный register
//   → новый токен → повтор исходного запроса.
// Плюс: register всегда идёт ДО /spawns/scan; пустой kavery_address не
// ломает тело; дефолтный device_id — валидный UUID v4; пустая аттестация
// заменяется фоллбек-константой; bare-запросы не зацикливаются.
import 'dart:async';
import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;
import 'package:kavery_shards/models.dart';
import 'package:kavery_shards/services/api_client.dart';
import 'package:kavery_shards/services/sensor_trace.dart';
import 'package:kavery_shards/services/token_store.dart';
import 'package:shared_preferences/shared_preferences.dart';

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

http.Response json(Map<String, dynamic> body, [int code = 200]) =>
    http.Response(jsonEncode(body), code,
        headers: {'content-type': 'application/json'});

Future<ApiClient> freshApiClient(FakeHttpClient fake) async {
  SharedPreferences.setMockInitialValues({});
  TokenStore.resetForTests();
  return ApiClient(baseUrl: 'http://test.local', httpClient: fake);
}

void main() {
  test(
      'register → токен → Bearer → 401 → повторный register → retry с новым токеном',
      () async {
    final fake = FakeHttpClient((client, req) async {
      switch (req.url.path) {
        case '/api/v1/auth/register':
          final n = client.registerCount; // 1-я регистрация → token-1, 2-я → token-2
          return json({
            'access_token': 'token-$n',
            'refresh_token': 'refresh-$n',
            'expires_in': 900,
          });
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

    final profile = await api.me(); // внутри: register → me → 401 → register → retry

    expect(profile.id, 'user-1');
    expect(fake.registerCount, 2, reason: 'стартовый register + перерегистрация после 401');

    // 1) register идёт ПЕРВЫМ и без Authorization (токена ещё нет).
    expect(fake.sent[0].method, 'POST');
    expect(fake.sent[0].url.path, '/api/v1/auth/register');
    expect(fake.sent[0].headers.containsKey('Authorization'), isFalse,
        reason: 'bare-запрос: без Authorization');
    final regBody = jsonDecode(fake.sent[0].body) as Map<String, dynamic>;
    expect(regBody['device_id'], DeviceIdentity.defaultDeviceId);
    expect(DeviceIdentity.isValidUUIDv4(regBody['device_id'] as String), isTrue);
    expect((regBody['device_attestation'] as String).length, greaterThanOrEqualTo(16));
    expect(regBody.containsKey('kavery_address'), isFalse,
        reason: 'пустой адрес кошелька не ломает регистрацию');

    // 2) исходный запрос с Bearer token-1.
    expect(fake.sent[1].url.path, '/api/v1/me');
    expect(fake.sent[1].headers['Authorization'], 'Bearer token-1');

    // 3) 401 → ровно один повторный register.
    expect(fake.sent[2].url.path, '/api/v1/auth/register');

    // 4) retry исходного запроса с новым токеном.
    expect(fake.sent[3].url.path, '/api/v1/me');
    expect(fake.sent[3].headers['Authorization'], 'Bearer token-2');

    // Токен сохранён (SharedPreferences-слой TokenStore) — сессия переживёт рестарт.
    expect(await TokenStore.read('shards.access'), 'token-2');
    expect(api.hasSession, isTrue);
  });

  test('register выполняется ДО /spawns/scan, scan несёт Bearer', () async {
    final fake = FakeHttpClient((client, req) async {
      switch (req.url.path) {
        case '/api/v1/auth/register':
          final n = client.registerCount;
          return json({
            'access_token': 'tok-$n',
            'refresh_token': 'r-$n',
            'expires_in': 900,
          });
        case '/api/v1/spawns/scan':
          return json({}); // 409-норма: нет кандидатов
        default:
          return json({'error': 'unexpected path ${req.url.path}'}, 500);
      }
    });
    final api = await freshApiClient(fake);

    final spawn = await api.scan(at: const GeoPoint(lat: 55.75, lng: 37.61));

    expect(spawn, isNull); // пустой ответ — осколка нет (норма ТЗ 13)
    expect(fake.sent[0].url.path, '/api/v1/auth/register',
        reason: 'сессия ДО любого запроса радара');
    expect(fake.sent[1].url.path, '/api/v1/spawns/scan');
    expect(fake.sent[1].headers['Authorization'], 'Bearer tok-1');
    expect(jsonDecode(fake.sent[1].body), {'lat': 55.75, 'lng': 37.61});
  });

  test('401 повторяется ровно один раз: нет зацикливания, ошибка наружу', () async {
    final fake = FakeHttpClient((client, req) async {
      switch (req.url.path) {
        case '/api/v1/auth/register':
          final n = client.registerCount;
          return json({
            'access_token': 'bad-$n',
            'refresh_token': 'r-$n',
            'expires_in': 900,
          });
        case '/api/v1/me':
          return json({'error': 'token rejected'}, 401);
        default:
          return json({'error': 'unexpected'}, 500);
      }
    });
    final api = await freshApiClient(fake);

    await expectLater(api.me(), throwsA(isA<ApiException>()));
    // register (1) + me (2) + register (3) + me retry (4) — и стоп.
    expect(fake.sent.length, 4);
    expect(fake.registerCount, 2);
  });

  test('device_id: дефолт — валидный UUID v4, стабилен между вызовами', () async {
    SharedPreferences.setMockInitialValues({});
    TokenStore.resetForTests();
    final identity = DeviceIdentity();
    final id = await identity.deviceId;
    expect(id, DeviceIdentity.defaultDeviceId);
    expect(DeviceIdentity.isValidUUIDv4(id), isTrue);
    // сохранён и повторно отдан тем же значением (стабильность сессии)
    expect(await TokenStore.read('shards.device_id'), id);
    expect(await identity.deviceId, id);
    // сохранённый валидный id перекрывает дефолт
    await TokenStore.write('shards.device_id',
        '9f8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d');
    expect(await identity.deviceId, '9f8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d');
    // мусор в хранилище отбрасывается — сервер принимает только UUID v4
    await TokenStore.write('shards.device_id', 'not-a-uuid');
    expect(await identity.deviceId, DeviceIdentity.defaultDeviceId);
  });

  test('пустая аттестация заменяется фоллбек-константой', () async {
    final fake = FakeHttpClient((client, req) async {
      return json({
        'access_token': 't',
        'refresh_token': 'r',
        'expires_in': 900,
      });
    });
    final api = await freshApiClient(fake);

    await api.register(DeviceIdentity.defaultDeviceId, '');

    final body = jsonDecode(fake.sent[0].body) as Map<String, dynamic>;
    expect(body['device_attestation'], fallbackDeviceAttestation);
  });
}

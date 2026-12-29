// Тесты полевых фиксов 29.12:
//   • сетевой авто-повтор: SocketException «Network is unreachable» (errno
//     101 после сброса мобильного радио) → повтор соединения → успех;
//   • 429 spawn_cooldown / scan_rate_limit: retry_after_sec парсится в
//     ApiException.retryAfterSec и попадает в понятный текст friendlyError;
//   • friendlyError: сетевые исключения → «Нет сети…», не сырой дамп класса.
import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;
import 'package:kavery_shards/models.dart';
import 'package:kavery_shards/services/api_client.dart';
import 'package:kavery_shards/services/token_store.dart';
import 'package:shared_preferences/shared_preferences.dart';

import 'fake_integrity.dart';

/// Мок-HTTP, который первые N вызовов кидает SocketException (как реальный
/// «Network is unreachable» сразу после сброса радио), потом отвечает.
class FlakyHttpClient extends http.BaseClient {
  int failTimes;
  final http.Response Function(http.Request request) responder;
  FlakyHttpClient(this.failTimes, this.responder);

  @override
  Future<http.StreamedResponse> send(http.BaseRequest base) async {
    if (failTimes > 0) {
      failTimes--;
      throw const SocketException('Connection failed (OS Error: Network is '
          'unreachable, errno = 101)');
    }
    final response = responder(base as http.Request);
    return http.StreamedResponse(
      Stream.fromIterable([response.bodyBytes]),
      response.statusCode,
      headers: response.headers,
    );
  }
}

http.Response json(Map<String, dynamic> body, int status) => http.Response(
    jsonEncode(body), status,
    headers: {'content-type': 'application/json'});

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  setUp(() {
    SharedPreferences.setMockInitialValues({});
    TokenStore.resetForTests();
    mockIntegrityChannel();
  });
  tearDown(resetIntegrityChannel);

  test('nearby повторяется при errno 101 и проходит со второй попытки',
      () async {
    final client = ApiClient(
      baseUrl: 'http://test.local',
      httpClient: FlakyHttpClient(1, (req) {
        if (req.url.path == '/api/v1/device/challenge') {
          return json({
            'challenge_id': 'c0',
            'challenge_hex': 'ab' * 16,
            'expires_at_ms':
                DateTime.now().millisecondsSinceEpoch + 60000,
          }, 200);
        }
        if (req.url.path == '/api/v1/auth/register') {
          return json({
            'access_token': 'a1',
            'refresh_token': 'r1',
            'expires_in': 900,
          }, 200);
        }
        return json({
          'spawns': [
            {
              'id': 'sp1',
              'point': {'lat': 55.7, 'lng': 49.1},
              'status': 'active',
              'expires_at':
                  DateTime.now().toUtc().add(const Duration(minutes: 10))
                      .toIso8601String(),
              'reward': 1000000,
              'user_id': 'u1',
            }
          ],
        }, 200);
      }),
    );
    // ensureSession шлёт challenge/register — их тоже сопровождает флак;
    // важно, что В ИТОГЕ запрос завершился успехом без ручных повторов.
    final list = await client.nearby(
        at: const GeoPoint(lat: 55.7, lng: 49.1), radius: 500);
    expect(list, hasLength(1));
    expect(list.first.id, 'sp1');
  });

  test('scan 429 spawn_cooldown парсит retry_after_sec', () async {
    final client = ApiClient(
      baseUrl: 'http://test.local',
      httpClient: FlakyHttpClient(0, (req) => req.url.path ==
              '/api/v1/device/challenge'
          ? json({
              'challenge_id': 'c1',
              'challenge_hex': 'ab' * 16,
              'expires_at_ms': DateTime.now().millisecondsSinceEpoch + 60000,
            }, 200)
          : req.url.path == '/api/v1/auth/register'
              ? json({
                  'access_token': 'a1',
                  'refresh_token': 'r1',
                  'expires_in': 900,
                }, 200)
              : json({
                  'error': 'spawn_cooldown: cooldown между спавнами (120 с)',
                  'code': 'spawn_cooldown',
                  'retry_after_sec': 97,
                }, 429)),
    );
    await client.ensureSession();
    try {
      await client.scan(
        lat: 55.7,
        lng: 49.1,
        accuracyM: 7,
        deviceProof: DeviceProof(
          challengeId: 'c1',
          certChain: const ['x'],
          signatureBase64: 'c2ln',
        ),
      );
      fail('должна быть ApiException');
    } on ApiException catch (e) {
      expect(e.statusCode, 429);
      expect(e.code, 'spawn_cooldown');
      expect(e.retryAfterSec, 97);
      expect(friendlyError(e), contains('97 с'));
    }
  });

  test('friendlyError: сетевые исключения → понятный текст', () {
    final text = friendlyError(const SocketException(
        'Connection failed (OS Error: Network is unreachable, errno = 101)'));
    expect(text, contains('Нет сети'));
    expect(text, isNot(contains('SocketException')));

    final timeout = friendlyError(TimeoutException('t'));
    expect(timeout, contains('не отвечает'));

    final gate = friendlyError(ApiException(422, 'gps_inaccurate: …',
        code: 'gps_inaccurate'));
    expect(gate, contains('GPS'));
  });
}

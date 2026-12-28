// Тесты правок кооп-цели сезона и адреса Kavery:
//   • контракт /api/v1/season/goal — ровно {"goal", "collected", "me"};
//     SeasonGoal.fromJson читает ключ "me" (без собирательных имён);
//   • профиль показывает реальную «Город собрал X / N» и «всего
//     аттестаций в батчах» из поля me (не сумму по пагинированным батчам);
//   • онбординг сохраняет ПОЛНЫЙ 42-символьный адрес (0x + 40 hex):
//     мусорные символы клавиатуры отсекаются фильтром ввода, hex не теряется.
import 'dart:async';
import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:geolocator_platform_interface/geolocator_platform_interface.dart';
import 'package:http/http.dart' as http;
import 'package:kavery_shards/models.dart';
import 'package:kavery_shards/screens/onboarding_screen.dart';
import 'package:kavery_shards/screens/profile_screen.dart';
import 'package:kavery_shards/services/api_client.dart';
import 'package:kavery_shards/services/token_store.dart';
import 'package:shared_preferences/shared_preferences.dart';

import 'fake_integrity.dart';

/// Мок-HTTP (как в api_client_test.dart): запоминает запросы, отвечает
/// responder-ом.
class FakeHttpClient extends http.BaseClient {
  final List<http.Request> sent = [];
  final Future<http.Response> Function(FakeHttpClient client, http.Request request)
      responder;

  FakeHttpClient(this.responder);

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

/// Полный валидный адрес: 0x + 40 hex (42 символа).
const fullAddress = '0xa1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2';

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  setUp(() {
    SharedPreferences.setMockInitialValues({});
    TokenStore.resetForTests();
    mockIntegrityChannel();
  });
  tearDown(resetIntegrityChannel);

  test('SeasonGoal.fromJson читает ключ "me" из ответа сервера', () {
    final g = SeasonGoal.fromJson({
      'goal': 1000,
      'collected': 7,
      'me': 3,
    });
    expect(g.goal, 1000);
    expect(g.collected, 7);
    expect(g.me, 3);
  });

  test('SeasonGoal.fromJson: недостающие ключи — безопасные дефолты', () {
    final g = SeasonGoal.fromJson({});
    expect(g.goal, 1000);
    expect(g.collected, 0);
    expect(g.me, 0);
  });

  test('seasonGoal() ходит в GET /api/v1/season/goal и берёт ключ "me"',
      () async {
    final fake = FakeHttpClient((client, req) async {
      switch (req.url.path) {
        case '/api/v1/device/challenge':
          return deviceChallengeResponse(testChallengeId, testChallengeHex);
        case '/api/v1/auth/register':
          return json({'access_token': 'token-1', 'refresh_token': 'r1',
              'expires_in': 900});
        case '/api/v1/season/goal':
          expect(req.headers['Authorization'], 'Bearer token-1');
          return json({'goal': 1000, 'collected': 7, 'me': 3});
      }
      return json({'error': 'unexpected ${req.url.path}'}, 404);
    });
    final api = ApiClient(baseUrl: 'http://test.local', httpClient: fake);
    final g = await api.seasonGoal();
    expect(g.goal, 1000);
    expect(g.collected, 7);
    expect(g.me, 3);
    expect(
      fake.sent.any((r) => r.url.path == '/api/v1/season/goal'),
      isTrue,
    );
  });

  testWidgets('профиль: кооп-цель и «всего аттестаций в батчах» из ключа me',
      (tester) async {
    // Батчи дают сумму 1+1=2, а сервер говорит me=3 — если профиль покажет 3,
    // значит значение взято из /season/goal (ключ me), а не из пагинации.
    final fake = FakeHttpClient((client, req) async {
      switch (req.url.path) {
        case '/api/v1/device/challenge':
          return deviceChallengeResponse(testChallengeId, testChallengeHex);
        case '/api/v1/auth/register':
          return json({'access_token': 'token-1', 'refresh_token': 'r1',
              'expires_in': 900});
        case '/api/v1/me':
          return json({'id': 'user-1', 'balance': 3000000, 'reputation': 100,
              'settings': {'radar_radius_m': 300}, 'kavery_address': ''});
        case '/api/v1/chain/batches':
          return json({'batches': [
            {'id': 1, 'merkle_root': 'aa' * 32, 'tx_id': 'tx1',
             'block_height': 116669, 'attestations_count': 1},
            {'id': 2, 'merkle_root': 'bb' * 32, 'tx_id': 'tx2',
             'block_height': 116743, 'attestations_count': 1},
          ]});
        case '/api/v1/season/goal':
          return json({'goal': 1000, 'collected': 7, 'me': 3});
      }
      return json({'error': 'unexpected ${req.url.path}'}, 404);
    });
    ApiClientHolder.instance =
        ApiClient(baseUrl: 'http://test.local', httpClient: fake);
    await tester.pumpWidget(const MaterialApp(home: ProfileScreen()));
    // pumpAndSettle не применим (прогресс-бар), ждём данные фиксированными pump.
    for (var i = 0;
        i < 10 &&
            find.text('Город собрал 7 / 1000 осколков').evaluate().isEmpty;
        i++) {
      await tester.pump(const Duration(milliseconds: 100));
    }
    expect(find.text('Город собрал 7 / 1000 осколков'), findsOneWidget);
    // me=3 ≠ суммы батчей (2): счёт пришёл из ключа me.
    expect(find.textContaining('всего аттестаций в батчах: 3'), findsOneWidget);
  });

  testWidgets('онбординг сохраняет ПОЛНЫЙ 42-символьный адрес Kavery',
      (tester) async {
    // Мок геолокации: диалог разрешения не нужен — проверяем только адрес.
    GeolocatorPlatform.instance = _MockGeolocator();
    await tester.pumpWidget(const MaterialApp(home: OnboardingScreen()));
    await tester.pumpAndSettle();

    // Доезжаем до слайда «Сервер» (3 флинга влево по PageView).
    for (var i = 0; i < 3; i++) {
      await tester.fling(find.byType(PageView), const Offset(-600, 0), 1000);
      await tester.pumpAndSettle();
    }
    expect(find.text('Сервер'), findsOneWidget);

    // Вводим адрес с мусором клавиатуры (пробелы + «g» вне hex):
    // фильтр ввода отсекает мусор, hex-символы не теряются — в поле ровно
    // 42 символа полного адреса.
    await tester.enterText(find.byType(TextField).at(1), '  $fullAddress  g  ');

    // Кнопка последнего слайда: сохранить (валидация + TokenStore) →
    // дать доступ (мок вернёт разрешение).
    await tester.tap(find.text('Дать доступ к геолокации'));
    await tester.pump(const Duration(milliseconds: 200));
    await tester.pump(const Duration(milliseconds: 200));

    // Сохранён ПОЛНЫЙ 42-символьный адрес, без обрезки и без мусора.
    expect(await TokenStore.read(ApiClient.kaveryAddressKey), fullAddress);
  });
}

/// Геолокация в тестах: разрешение выдаётся сразу, потоки не нужны.
class _MockGeolocator extends GeolocatorPlatform {
  @override
  Future<LocationPermission> checkPermission() async =>
      LocationPermission.denied;

  @override
  Future<LocationPermission> requestPermission() async =>
      LocationPermission.whileInUse;
}

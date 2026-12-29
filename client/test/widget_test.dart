// Smoke: приложение строится и СРАЗУ открывает радар (финальный список п.1:
// онбординг не блокирует запуск). Сессия добирается в фоне; без сервера
// радар показывает статус ошибки и кнопку «Повторить».
// pumpAndSettle не применим: компас/радар анимируются, поэтому фиксированный pump.
//
// Запуск в CI/локально: SHARDS_URL указывает на закрытый порт, чтобы тест
// не обращался к реальному серверу пилота:
//   flutter test --dart-define=SHARDS_URL=http://127.0.0.1:9
import 'package:flutter_test/flutter_test.dart';
import 'package:kavery_shards/main.dart';
import 'package:kavery_shards/screens/radar_screen.dart';
import 'package:kavery_shards/services/token_store.dart';
import 'package:shared_preferences/shared_preferences.dart';

void main() {
  testWidgets('app opens radar right away (onboarding is not a gate)',
      (tester) async {
    SharedPreferences.setMockInitialValues({});
    TokenStore.resetForTests();
    await tester.pumpWidget(const ShardsApp());
    await tester.pump(const Duration(milliseconds: 300));
    expect(find.byType(ShardsApp), findsOneWidget);
    expect(find.byType(RadarScreen), findsOneWidget);
    expect(find.text('Kavery Shards'), findsOneWidget);
  });

  testWidgets('radar shows retry button when register fails', (tester) async {
    SharedPreferences.setMockInitialValues({});
    TokenStore.resetForTests();
    await tester.pumpWidget(const ShardsApp());
    // Сессия (register на SHARDS_URL=http://127.0.0.1:9) падает быстро, но
    // НЕ мгновенно: сетевой авто-повтор соединения (errno 101-контур) даёт
    // паузы 700+1400 мс на каждый из двух запросов (challenge+register);
    // даём FutureBuilder и attach-фьюче дожить (несколько pumps).
    for (var i = 0; i < 30 && find.text('Повторить').evaluate().isEmpty; i++) {
      await tester.pump(const Duration(milliseconds: 200));
    }
    expect(find.text('Повторить'), findsOneWidget);
    expect(find.textContaining('Ошибка сессии'), findsOneWidget);
  });
}

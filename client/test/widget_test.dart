import 'package:flutter_test/flutter_test.dart';

import 'package:kavery_shards/main.dart';

// Smoke: приложение строится (онбординг) без ошибок.
// pumpAndSettle не применим: радар анимируется постоянно (пульс точек),
// поэтому фиксированный pump.
void main() {
  testWidgets('app builds', (tester) async {
    await tester.pumpWidget(const ShardsApp());
    await tester.pump(const Duration(seconds: 1));
    expect(find.byType(ShardsApp), findsOneWidget);
  });
}

// Тесты сборщика трассы (ТЗ п.5.1):
//   • 12–20 точек с t_ms 0, 250, 500… (окно 2.5–5 с);
//   • points → traceHash корректен;
//   • GPS без свежих фиксов → TraceException gps_stale (подача не отправляется);
//   • плохие фиксы (accuracy>20 / скачок>30 м) не попадают в трассу;
//   • координаты/heading/accuracy попадают в точки;
//   • полевой случай 31.12: трасса 1 Гц с паузами 1–2 с (accuracy 6–20 м)
//     собирается, «5 точек → тишина 3 с» даёт понятную gps_stale.
//
// Поток фиксов инъецируется напрямую (positions:): контур collector →
// GpsService → geolocator покрывают тесты services/gps_service_test.dart
// (обычные тесты на реальном event loop — fake-async widget-тестов клинится
// на cancel подписки broadcast-контроллера при живом источнике, quirk
// flutter 3.50/FakeAsync; прод-код этим не ограничен).
import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:geolocator/geolocator.dart';
import 'package:kavery_shards/services/sensor_trace.dart';

import 'fake_integrity.dart';

/// Управляемый «GPS-чип»: фиксы добавляются тестом по тикам (250 мс).
class _GpsFeed {
  final native = StreamController<Position>.broadcast();
  int i = 0;

  Position _make({double? lat, double acc = 8, double? heading}) {
    i++;
    return Position(
      longitude: 37.61 + i * 0.000008,
      latitude: lat ?? (55.75 + i * 0.000008),
      timestamp: DateTime.now(),
      accuracy: acc,
      altitude: 150,
      altitudeAccuracy: 10,
      heading: heading ?? (5 + i * 1.5),
      headingAccuracy: 5,
      speed: 1.4,
      speedAccuracy: 0.5,
    );
  }

  void push({double? lat, double acc = 8, double? heading}) =>
      native.add(_make(lat: lat, acc: acc, heading: heading));

  Future<void> close() => native.close();
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  setUp(() {
    mockIntegrityChannel();
  });
  tearDown(resetIntegrityChannel);

  testWidgets('сбор даёт 12–20 точек с монотонным t_ms 0,250,500…', (
    tester,
  ) async {
    final feed = _GpsFeed();
    final collector = SensorTraceCollector(
      startLat: 55.75,
      startLng: 37.61,
      positions: feed.native.stream,
    );
    final future = collector.collect();
    // Прокачиваем фейковые часы: 250 мс за пумп. Фикс — каждый тик (шаг
    // ~0.9 м — пешеходная скорость). Сбор завершается на 12-м тике
    // (≥12 точек, окно 3.0 с ≥ 2.5 с), лишние пумпы — no-op.
    feed.push(lat: 55.75);
    for (var i = 0; i < 20; i++) {
      await tester.pump(const Duration(milliseconds: 250));
      feed.push();
    }
    final result = await future;
    await feed.close();

    expect(
      result.points.length,
      inInclusiveRange(traceMinPoints, traceMaxPoints),
    );
    for (var i = 0; i < result.points.length; i++) {
      expect(
        result.points[i].tMs,
        i * traceIntervalMs,
        reason: 't_ms строго монотонны с шагом 250 мс',
      );
    }
    // Окно 2.5–5 с (серверная проверка trace_timing).
    final window = result.points.last.tMs - result.points.first.tMs;
    expect(window, inInclusiveRange(traceMinWindowMs, traceMaxWindowMs));
    // Поля точки: координаты/точность/heading из фиксов, датчики — модули.
    final p = result.points.first;
    expect(p.lat, closeTo(55.75, 0.001));
    expect(p.accuracyM, 8);
    expect(p.headingDeg, inInclusiveRange(0, 360));
    expect(p.accM, greaterThan(0));
    // trace_hash корректен (64 hex).
    expect(result.traceHash, matches(RegExp(r'^[0-9a-f]{64}$')));
  });

  testWidgets('heading нормализуется в [0, 360) (wrap-around)', (tester) async {
    final feed = _GpsFeed();
    final collector = SensorTraceCollector(
      startLat: 55.75,
      startLng: 37.61,
      positions: feed.native.stream,
    );
    final future = collector.collect();
    feed.push(heading: 358);
    for (var i = 0; i < 20; i++) {
      await tester.pump(const Duration(milliseconds: 250));
      feed.push(heading: 358 + (i + 1) * 1.4); // 359.4 → 0.8 → 2.2 …
    }
    final result = await future;
    await feed.close();
    for (final p in result.points) {
      expect(p.headingDeg, inInclusiveRange(0, 360));
    }
  });

  testWidgets('фиксов нет вовсе (без радарного) → gps_stale сразу', (
    tester,
  ) async {
    final feed = _GpsFeed();
    // Без радарного фикса (startLat=null) GPS-стрим молчит → gps_stale
    // на первом же тике: писать трассу не из чего.
    final collector = SensorTraceCollector(positions: feed.native.stream);
    final future = collector.collect();
    // Слушатель подключаем ДО пумпов: ошибка не должна остаться без обработчика.
    final expectation = expectLater(
      future,
      throwsA(isA<TraceException>().having((e) => e.code, 'code', 'gps_stale')),
    );
    for (var i = 0; i < 12; i++) {
      await tester.pump(const Duration(milliseconds: 250));
    }
    await expectation;
    await feed.close();
  });

  testWidgets('радарный фикс без единого свежего фикса за окно → gps_stale', (
    tester,
  ) async {
    // Стартовая позиция от радара есть, но GPS-стрим молчит ВСЁ окно:
    // к концу минимального окна (2.5–3 с) отказ gps_stale — трасса из одного
    // старого фикса не доказательство движения (ТЗ п.5.1). Ровно полевой
    // случай 31.12: «Идёт запись трассы (5/16)» → «Нет сигнала GPS».
    final feed = _GpsFeed();
    final collector = SensorTraceCollector(
      startLat: 55.75,
      startLng: 37.61,
      positions: feed.native.stream,
    );
    final future = collector.collect();
    final expectation = expectLater(
      future,
      throwsA(
        isA<TraceException>()
            .having((e) => e.code, 'code', 'gps_stale')
            .having((e) => e.message, 'message', contains('ни одного')),
      ),
    );
    for (var i = 0; i < 22; i++) {
      await tester.pump(const Duration(milliseconds: 250));
    }
    await expectation;
    await feed.close();
  });

  testWidgets('плохие фиксы (accuracy>20 / скачок>30 м) не попадают в трассу', (
    tester,
  ) async {
    final feed = _GpsFeed();
    final collector = SensorTraceCollector(
      startLat: 55.75,
      startLng: 37.61,
      positions: feed.native.stream,
    );
    final future = collector.collect();
    // «Полевой» GPS: хороший фикс чередуется с плохой точностью (25 м) и
    // телепорт-скачком (60 м) — фильтр клиента обязан их отсечь.
    const base = 55.75;
    feed.push(lat: base, acc: 5);
    for (var i = 0; i < 20; i++) {
      await tester.pump(const Duration(milliseconds: 250));
      switch (i % 4) {
        case 0:
          feed.push(lat: base + 50.0 / 111320.0, acc: 25); // плохая точность
        case 1:
          feed.push(lat: base + 60.0 / 111320.0, acc: 6); // скачок 60 м
        default:
          feed.push(lat: base + 0.9 / 111320.0, acc: 4); // хороший, рядом
      }
    }
    final result = await future;
    await feed.close();
    for (final p in result.points) {
      expect(
        p.accuracyM,
        lessThanOrEqualTo(20),
        reason: 'фикс с accuracy 25 не должен попасть в трассу',
      );
    }
    for (var i = 1; i < result.points.length; i++) {
      final d = Geolocator.distanceBetween(
        result.points[i - 1].lat,
        result.points[i - 1].lng,
        result.points[i].lat,
        result.points[i].lng,
      );
      expect(
        d,
        lessThan(5.0),
        reason: 'скачок 60 м между фиксами не должен попасть в трассу',
      );
    }
  });

  testWidgets('onProgress отдаёт растущее число точек', (tester) async {
    final feed = _GpsFeed();
    final collector = SensorTraceCollector(
      startLat: 55.75,
      startLng: 37.61,
      positions: feed.native.stream,
    );
    final progress = <int>[];
    final future = collector.collect(onProgress: progress.add);
    feed.push(lat: 55.75);
    for (var i = 0; i < 20; i++) {
      await tester.pump(const Duration(milliseconds: 250));
      feed.push();
    }
    final result = await future;
    await feed.close();
    expect(progress, isNotEmpty);
    expect(progress.last, result.points.length);
    expect(progress, everyElement(inInclusiveRange(1, traceMaxPoints)));
  });

  testWidgets(
      'полевой случай 31.12: трасса 1 Гц с паузами 1–2 с и accuracy 6–20 м '
      'собирается полностью', (tester) async {
    // Фиксы подаются как на живом телефоне: ~1 Гц с паузами 1–1.75 с
    // (чип GPS + дистанционный фильтр), accuracy 6–20 м. Фейковые часы —
    // инъекцией (wall-clock в widget-тестах не двигается).
    var fake = DateTime(2027, 1, 1, 12, 24);
    final fixes = StreamController<Position>.broadcast();
    addTearDown(fixes.close);
    var lat = 55.75;
    Position fix(double acc) => Position(
          longitude: 37.61,
          latitude: lat,
          timestamp: fake,
          accuracy: acc,
          altitude: 150,
          altitudeAccuracy: 10,
          heading: 10,
          headingAccuracy: 5,
          speed: 1.4,
          speedAccuracy: 0.5,
        );

    final collector = SensorTraceCollector(
      startLat: 55.75,
      startLng: 37.61,
      positions: fixes.stream,
      now: () => fake,
    );
    final future = collector.collect();
    Future<void> step() async {
      await tester.pump(const Duration(milliseconds: 250));
      fake = fake.add(const Duration(milliseconds: 250));
    }

    fixes.add(fix(8)); // стартовый фикс
    for (var i = 0; i < 4; i++) {
      await step(); // пауза 1.0 с
    }
    lat += 1.4 / 111320.0;
    fixes.add(fix(14));
    for (var i = 0; i < 7; i++) {
      await step(); // пауза 1.75 с
    }
    lat += 2.45 / 111320.0;
    fixes.add(fix(20));
    for (var i = 0; i < 5; i++) {
      await step(); // пауза 1.25 с
    }
    lat += 1.75 / 111320.0;
    fixes.add(fix(6));

    final result = await future;
    expect(
      result.points.length,
      inInclusiveRange(traceMinPoints, traceMaxPoints),
    );
    expect(result.points.first.accuracyM, 8);
    expect(
      result.points.map((p) => p.accuracyM).every((a) => a >= 6 && a <= 20),
      isTrue,
      reason: 'точность фиксов 6–20 м обязана попадать в трассу',
    );
    final lats = result.points.map((p) => p.lat).toSet();
    expect(lats.length, greaterThanOrEqualTo(3),
        reason: 'ступеньки позиций от разных фиксов (позиция живёт до '
            'следующего фикса) — реальная форма трассы');
    final window = result.points.last.tMs - result.points.first.tMs;
    expect(window, inInclusiveRange(traceMinWindowMs, traceMaxWindowMs));
  });

  testWidgets('5 точек, потом тишина 3 с → gps_stale с понятной ошибкой',
      (tester) async {
    // Тест-спецификация полевого случая 31.12: фиксы идут первые ~1 с,
    // затем стрим замолкает. Сбор НЕ должен «успешно» завершиться на
    // мёртвом хвосте из переносимой позиции: финиш требует свежий фикс
    // (traceMaxFixGapTicks), тишина дорастает до 3 с → gps_stale, подача
    // не отправляется.
    var fake = DateTime(2027, 1, 1, 12, 24);
    final fixes = StreamController<Position>.broadcast();
    addTearDown(fixes.close);
    final collector = SensorTraceCollector(
      startLat: 55.75,
      startLng: 37.61,
      positions: fixes.stream,
      now: () => fake,
    );
    final future = collector.collect();
    final expectation = expectLater(
      future,
      throwsA(
        isA<TraceException>()
            .having((e) => e.code, 'code', 'gps_stale')
            .having((e) => e.message, 'message', contains('3000')),
      ),
    );

    Future<void> step() async {
      await tester.pump(const Duration(milliseconds: 250));
      fake = fake.add(const Duration(milliseconds: 250));
    }

    var lat = 55.75;
    void fix() {
      lat += 1.2 / 111320.0;
      fixes.add(Position(
        longitude: 37.61,
        latitude: lat,
        timestamp: fake,
        accuracy: 9,
        altitude: 150,
        altitudeAccuracy: 10,
        heading: 10,
        headingAccuracy: 5,
        speed: 1.2,
        speedAccuracy: 0.5,
      ));
    }

    fix(); // 1-й фикс сразу
    for (var i = 0; i < 4; i++) {
      await step(); // пауза 1 с
    }
    fix(); // 2-й фикс (fake ≈ 1.0 с, на экране ~5 точек) — дальше тишина
    for (var i = 0; i < 16; i++) {
      await step(); // тишина 4 с: финиш заблокирован (хвост мёртвый), на
      // 3-й секунде тишины — gps_stale «нет свежего GPS-фикса более 3000 мс».
    }

    await expectation;
  });
}

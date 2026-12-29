// Тесты сборщика трассы (ТЗ п.5.1):
//   • 12–20 точек с t_ms 0, 250, 500… (окно 2.5–5 с);
//   • points → traceHash корректен;
//   • GPS без свежих фиксов → TraceException gps_stale (подача не отправляется);
//   • плохие фиксы (accuracy>20 / скачок>30 м) не попадают в трассу;
//   • координаты/heading/accuracy попадают в точки.
import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:geolocator/geolocator.dart';
import 'package:geolocator_platform_interface/geolocator_platform_interface.dart';
import 'package:kavery_shards/services/sensor_trace.dart';

import 'fake_integrity.dart';

/// Мок геолокации: позиции каждые 200 мс (шаг ~0.6 м — пешеходная скорость).
class _MockGeo extends GeolocatorPlatform {
  @override
  Stream<Position> getPositionStream({LocationSettings? locationSettings}) {
    var i = 0;
    return Stream.periodic(const Duration(milliseconds: 200), (_) {
      i++;
      return _pos(i);
    });
  }
}

/// Мок «GPS молчит»: стрим не отдаёт ни одного события.
class _SilentGeo extends GeolocatorPlatform {
  @override
  Stream<Position> getPositionStream({LocationSettings? locationSettings}) =>
      const Stream.empty();
}

/// «Полевой» GPS: нормальный фикс чередуется с плохой точностью (25 м) и
/// телепорт-скачком (60 м) — фильтр клиента обязан их отсечь.
class _NoisyGeo extends GeolocatorPlatform {
  @override
  Stream<Position> getPositionStream({LocationSettings? locationSettings}) {
    var i = 0;
    return Stream.periodic(const Duration(milliseconds: 200), (_) {
      i++;
      const base = 55.75;
      switch (i % 4) {
        case 1:
          return _posAt(base, 5); // хороший фикс
        case 2:
          return _posAt(base + 50.0 / 111320.0, 25); // плохая точность
        case 3:
          return _posAt(base + 60.0 / 111320.0, 6); // скачок 60 м
        default:
          return _posAt(base + 0.9 / 111320.0, 4); // хороший, рядом
      }
    });
  }
}

Position _posAt(double lat, double acc) => Position(
  longitude: 37.61,
  latitude: lat,
  timestamp: DateTime.now(),
  accuracy: acc,
  altitude: 150,
  altitudeAccuracy: 10,
  heading: 10,
  headingAccuracy: 5,
  speed: 1.2,
  speedAccuracy: 0.5,
);

/// Геолокация с heading, пересекающим 0° (wrap-around).
class _HeadingGeo extends GeolocatorPlatform {
  @override
  Stream<Position> getPositionStream({LocationSettings? locationSettings}) {
    var i = 0;
    return Stream.periodic(const Duration(milliseconds: 200), (_) {
      i++;
      final p = _pos(i);
      return Position(
        longitude: p.longitude,
        latitude: p.latitude,
        timestamp: p.timestamp,
        accuracy: p.accuracy,
        altitude: p.altitude,
        altitudeAccuracy: p.altitudeAccuracy,
        heading: 358 + i * 1.4, // 359.4 → 0.8 → 2.2 …
        headingAccuracy: p.headingAccuracy,
        speed: p.speed,
        speedAccuracy: p.speedAccuracy,
      );
    });
  }
}

Position _pos(int i) => Position(
  longitude: 37.61 + i * 0.000008,
  latitude: 55.75 + i * 0.000008,
  timestamp: DateTime.now(),
  accuracy: 8,
  altitude: 150,
  altitudeAccuracy: 10,
  heading: 5 + i * 1.5,
  headingAccuracy: 5,
  speed: 1.4,
  speedAccuracy: 0.5,
);

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  setUp(() {
    mockIntegrityChannel();
  });
  tearDown(resetIntegrityChannel);

  testWidgets('сбор даёт 12–20 точек с монотонным t_ms 0,250,500…', (
    tester,
  ) async {
    GeolocatorPlatform.instance = _MockGeo();
    final collector = SensorTraceCollector(startLat: 55.75, startLng: 37.61);
    final future = collector.collect();
    // Прокачиваем фейковые часы: 250 мс за пумп, цель 16 точек (4 с).
    // 20 пумпов хватает: сбор завершается на 16-м тике, лишние — no-op.
    for (var i = 0; i < 20; i++) {
      await tester.pump(const Duration(milliseconds: 250));
    }
    final result = await future;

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
    GeolocatorPlatform.instance = _HeadingGeo();
    final collector = SensorTraceCollector(startLat: 55.75, startLng: 37.61);
    final future = collector.collect();
    for (var i = 0; i < 20; i++) {
      await tester.pump(const Duration(milliseconds: 250));
    }
    final result = await future;
    for (final p in result.points) {
      expect(p.headingDeg, inInclusiveRange(0, 360));
    }
  });

  testWidgets('фиксов нет вовсе (без радарного) → gps_stale сразу', (
    tester,
  ) async {
    GeolocatorPlatform.instance = _SilentGeo();
    // Без радарного фикса (startLat=null) GPS-стрим молчит → gps_stale
    // на первом же тике: писать трассу не из чего.
    final collector = SensorTraceCollector();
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
  });

  testWidgets('радарный фикс без единого свежего фикса за окно → gps_stale', (
    tester,
  ) async {
    // Стартовая позиция от радара есть, но GPS-стрим молчит ВСЁ окно:
    // к концу минимального окна (2.5–3 с) отказ gps_stale — трасса из одного
    // старого фикса не доказательство движения (ТЗ п.5.1).
    GeolocatorPlatform.instance = _SilentGeo();
    final collector = SensorTraceCollector(startLat: 55.75, startLng: 37.61);
    final future = collector.collect();
    final expectation = expectLater(
      future,
      throwsA(isA<TraceException>().having((e) => e.code, 'code', 'gps_stale')),
    );
    // Отказ на 11–12-м тике (конец минимального окна); качаем с запасом.
    for (var i = 0; i < 22; i++) {
      await tester.pump(const Duration(milliseconds: 250));
    }
    await expectation;
  });

  testWidgets('плохие фиксы (accuracy>20 / скачок>30 м) не попадают в трассу', (
    tester,
  ) async {
    GeolocatorPlatform.instance = _NoisyGeo();
    final collector = SensorTraceCollector(startLat: 55.75, startLng: 37.61);
    final future = collector.collect();
    for (var i = 0; i < 20; i++) {
      await tester.pump(const Duration(milliseconds: 250));
    }
    final result = await future;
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
    GeolocatorPlatform.instance = _MockGeo();
    final collector = SensorTraceCollector(startLat: 55.75, startLng: 37.61);
    final progress = <int>[];
    final future = collector.collect(onProgress: progress.add);
    for (var i = 0; i < 20; i++) {
      await tester.pump(const Duration(milliseconds: 250));
    }
    final result = await future;
    expect(progress, isNotEmpty);
    expect(progress.last, result.points.length);
    expect(progress, everyElement(inInclusiveRange(1, traceMaxPoints)));
  });
}

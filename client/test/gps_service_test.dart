// Тесты общего GPS-стрима (полевой баг 31.12, 12:24 MSK).
//
// Раньше каждый экран/сборщик подписывался на getPositionStream напрямую:
// когда последний слушатель уходил, geolocator_platform_interface сбрасывал
// кэш и снимал нативную подписку, а перезапуск локационного сервиса (2–5 с)
// не успевал за окно сбора трассы 2.5 с → gps_stale → «Нет сигнала GPS» на
// каждой повторной попытке. GpsService обязан держать ЕДИНСТВЕННУЮ
// нативную подписку, которую не отменяет уход последнего слушателя.
//
// Тесты — обычные (не testWidgets): контракт сервиса — чистая асинхронщина
// без таймеров кадра; fake-async widget-тестов клинится на cancel/re-listen
// broadcast-контроллера при живом периодическом источнике (quirk
// flutter 3.50/FakeAsync), реальный event loop даёт честные задержки ~20 мс.
import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:geolocator/geolocator.dart';
import 'package:geolocator_platform_interface/geolocator_platform_interface.dart';
import 'package:kavery_shards/services/gps_service.dart';

/// Платформа-заглушка: «нативный» поток подаёт тест через контроллер
/// (без таймеров — события добавляются явно, как фиксы от чипа).
class _ControllerGeo extends GeolocatorPlatform {
  final Stream<Position> stream;
  _ControllerGeo(this.stream);

  @override
  Stream<Position> getPositionStream({LocationSettings? locationSettings}) =>
      stream;
}

Position _p(double lat, double acc) => Position(
      longitude: 37.61,
      latitude: lat,
      timestamp: DateTime.now(),
      accuracy: acc,
      altitude: 150,
      altitudeAccuracy: 10,
      heading: 10,
      headingAccuracy: 5,
      speed: 1.4,
      speedAccuracy: 0.5,
    );

Future<void> _settle() => Future<void>.delayed(const Duration(milliseconds: 20));

void main() {
  setUp(() async {
    await GpsService.instance.resetForTests();
  });
  tearDown(() async {
    await GpsService.instance.resetForTests();
  });

  test(
      'последний слушатель ушёл и вернулся — фиксы продолжаются '
      '(полевой баг 31.12)', () async {
    final native = StreamController<Position>.broadcast();
    GeolocatorPlatform.instance = _ControllerGeo(native.stream);
    final gps = GpsService.instance;
    final events = <Position>[];

    final sub1 = gps.stream.listen(events.add);
    native.add(_p(55.75, 8));
    await _settle();
    expect(events, isNotEmpty);
    expect(gps.lastPosition, isNotNull);
    expect(gps.lastAgeSec, isNotNull);

    // Уходит ЕДИНСТВЕННЫЙ слушатель (сборщик трассы закончил / экран
    // закрыт): нативная подписка обязана выжить — именно её отмена
    // глушила GPS (removeLocationUpdates → перезапуск 2–5 с → gps_stale).
    await sub1.cancel();

    // Новый слушатель (повторный заход в подписание) — фиксы сразу, без
    // пересоздания канала и без ожидания перезапуска сервиса.
    final sub2 = gps.stream.listen(events.add);
    final before = events.length;
    native.add(_p(55.75 + 0.000009, 8));
    await _settle();
    expect(events.length, greaterThan(before),
        reason: 'после ухода последнего слушателя стрим обязан продолжить '
            'без пересоздания канала');

    await sub2.cancel();
    await native.close();
  });

  test('два слушателя получают один и тот же поток фиксов', () async {
    final native = StreamController<Position>.broadcast();
    GeolocatorPlatform.instance = _ControllerGeo(native.stream);
    final gps = GpsService.instance;
    final a = <Position>[];
    final b = <Position>[];
    final sa = gps.stream.listen(a.add);
    final sb = gps.stream.listen(b.add);

    native.add(_p(55.75, 8));
    await _settle();
    expect(a, isNotEmpty);
    expect(b, isNotEmpty);
    expect(a.length, b.length,
        reason: 'радар и сборщик трассы слушают общий broadcast-поток');

    // Отписка одного не влияет на другого.
    await sa.cancel();
    final before = b.length;
    native.add(_p(55.75 + 0.000009, 8));
    await _settle();
    expect(b.length, greaterThan(before));

    await sb.cancel();
    await native.close();
  });

  test('resetForTests отключает старых слушателей и переподключается',
      () async {
    final native = StreamController<Position>.broadcast();
    GeolocatorPlatform.instance = _ControllerGeo(native.stream);
    final gps = GpsService.instance;
    final events = <Position>[];
    final sub = gps.stream.listen(events.add);
    native.add(_p(55.75, 8));
    await _settle();
    expect(events, isNotEmpty);

    await GpsService.instance.resetForTests();
    // После сброса сервис чист: старый слушатель больше не получает фиксы,
    // новое подключение создаёт новую нативную подписку.
    native.add(_p(55.76, 8));
    await _settle();
    expect(events.length, 1,
        reason: 'после resetForTests старые слушатели отключены');

    final events2 = <Position>[];
    final sub2 = gps.stream.listen(events2.add);
    native.add(_p(55.77, 8));
    await _settle();
    expect(events2, isNotEmpty,
        reason: 'после сброса сервис подключается заново');
    await sub2.cancel();
    await sub.cancel();
    await native.close();
  });
}

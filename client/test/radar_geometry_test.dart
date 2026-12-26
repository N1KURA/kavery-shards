// Юнит-тесты геометрии радара (ТЗ «Радар — один режим, без смешивания»):
//   - head-up: точка обходит круг ровно на 360° при повороте на 360°;
//     при взгляде на осколок (heading == bearing) точка СВЕРХУ (угол 0);
//     стрелка «вперёд» всегда вверх (angle 0) — в painter, здесь — формула;
//   - north-up: точка неподвижна при любом heading (angle == bearing);
//   - коллинеарность: линия на цель и точка — один и тот же экранный угол;
//   - bearing геодезический, нормализован 0..360;
//   - поворот экрана: portrait/landscape дают корректный «вперёд»;
//   - кватернион rotation vector → азимуты (матрица AOSP) — полный круг.
import 'dart:math' as math;

import 'package:flutter_test/flutter_test.dart';
import 'package:kavery_shards/services/compass_service.dart';
import 'package:kavery_shards/services/radar_geometry.dart';

void main() {
  group('norm360', () {
    test('нормализация в 0..360', () {
      expect(RadarGeometry.norm360(-90), closeTo(270, 1e-9));
      expect(RadarGeometry.norm360(0), 0);
      expect(RadarGeometry.norm360(359.9), closeTo(359.9, 1e-9));
      expect(RadarGeometry.norm360(720), 0);
      expect(RadarGeometry.norm360(450), 90);
    });
  });

  group('bearingDeg (геодезический, 0..360)', () {
    test('на север/восток/юг/запад', () {
      // Москва: от центра строго на север/восток.
      expect(RadarGeometry.bearingDeg(55.75, 37.61, 55.76, 37.61),
          closeTo(0, 0.5));
      expect(RadarGeometry.bearingDeg(55.75, 37.61, 55.75, 37.62),
          closeTo(90, 0.5));
      expect(RadarGeometry.bearingDeg(55.75, 37.61, 55.74, 37.61),
          closeTo(180, 0.5));
      expect(RadarGeometry.bearingDeg(55.75, 37.61, 55.75, 37.60),
          closeTo(270, 0.5));
    });

    test('нормализация через север (запад → 270, не −90)', () {
      final b = RadarGeometry.bearingDeg(55.75, 37.61, 55.75, 37.60);
      expect(b, greaterThanOrEqualTo(0));
      expect(b, lessThan(360));
    });

    test('не путает знак/rad/deg (юго-восток ≈ 135)', () {
      // На экваторе градусы широты и долготы изотропны: равные смещения
      // на юг и восток дают ровно юго-восток — 135°.
      final b = RadarGeometry.bearingDeg(0.0, 0.0, -0.005, 0.005);
      expect(b, closeTo(135, 2.0));
      // Сходимость меридианов: на широте 55,75° градус долготы короче в
      // cos(55,75°)≈0,563 раза, поэтому «равные смещения» lat/lng на
      // юго-восток дают геодезические ≈150,6°, а не 135 (реальный пилот —
      // Москва; поправка учтена формулой bearingDeg как есть).
      final b55 = RadarGeometry.bearingDeg(55.7500, 37.6100, 55.7450, 37.6150);
      expect(b55, closeTo(150.6, 1.0));
    });
  });

  group('pointScreenAngleDeg: один режим без смешивания', () {
    test('head-up: при взгляде на осколок (heading==bearing) точка сверху', () {
      final a = RadarGeometry.pointScreenAngleDeg(
          mode: RadarMode.headUp, heading: 40, bearing: 40);
      expect(a, closeTo(0, 1e-9));
    });

    test('head-up: точка обходит круг ровно на 360° при повороте на 360°', () {
      const bearing = 267.0;
      double? prev;
      double total = 0;
      for (var h = 0; h <= 360; h++) {
        final a = RadarGeometry.pointScreenAngleDeg(
            mode: RadarMode.headUp, heading: h.toDouble(), bearing: bearing);
        if (prev != null) {
          var d = a - prev!;
          if (d > 180) d -= 360;
          if (d < -180) d += 360;
          total += d;
        }
        prev = a;
      }
      // Точка прошла ровно −360° (обход круга ровно на 360°).
      expect(total, closeTo(-360, 1e-6));
    });

    test('north-up: точка неподвижна при любом heading', () {
      const bearing = 267.0;
      for (var h = 0; h < 360; h += 17) {
        final a = RadarGeometry.pointScreenAngleDeg(
            mode: RadarMode.northUp, heading: h.toDouble(), bearing: bearing);
        expect(a, closeTo(bearing, 1e-9));
      }
    });

    test('north-up без компаса (heading null): точка по bearing', () {
      final a = RadarGeometry.pointScreenAngleDeg(
          mode: RadarMode.northUp, heading: null, bearing: 10);
      expect(a, closeTo(10, 1e-9));
    });
  });

  group('forwardDeg: поворот экрана (portrait/landscape)', () {
    final r =
        const CompassReading(azimuthTopDeg: 350, azimuthRightDeg: 80, ok: true);

    test('portrait: вперёд = верхняя кромка', () {
      expect(RadarGeometry.forwardDeg(r, 0), closeTo(350, 1e-9));
    });

    test('landscapeLeft: вперёд = правая кромка', () {
      expect(RadarGeometry.forwardDeg(r, 1), closeTo(80, 1e-9));
    });

    test('landscapeRight: вперёд = левая кромка (правая + 180)', () {
      expect(RadarGeometry.forwardDeg(r, 3), closeTo(260, 1e-9));
    });

    test('reverse portrait: нижняя кромка', () {
      expect(RadarGeometry.forwardDeg(r, 2), closeTo(170, 1e-9));
    });
  });

  group('modeFor', () {
    test('достоверный компас → head-up', () {
      expect(
          RadarGeometry.modeFor(const CompassReading(
              azimuthTopDeg: 10, azimuthRightDeg: 100, ok: true)),
          RadarMode.headUp);
    });

    test('недостоверный/нет данных → north-up (fallback)', () {
      expect(
          RadarGeometry.modeFor(const CompassReading(
              azimuthTopDeg: 10,
              azimuthRightDeg: 100,
              ok: false,
              problem: 'нет датчика')),
          RadarMode.northUp);
      expect(RadarGeometry.modeFor(null), RadarMode.northUp);
    });
  });

  group('angularDelta / сглаживание компаса', () {
    test('переход через 0/360 по кратчайшей дуге', () {
      expect(CompassService.angularDelta(350, 10), closeTo(20, 1e-9));
      expect(CompassService.angularDelta(10, 350), closeTo(-20, 1e-9));
      expect(CompassService.angularDelta(0, 180), closeTo(180, 1e-9));
    });
  });

  group('azimuthsFromQuat (матрица AOSP getRotationMatrixFromVector)', () {
    const s = 0.7071067811865476; // sin(45°)

    test('единичный кватернион: верх = север (0°), право = восток (90°)', () {
      final az = CompassService.azimuthsFromQuat(0, 0, 0, 1);
      expect(az.$1, closeTo(0, 1e-6));
      expect(az.$2, closeTo(90, 1e-6));
    });

    test('верх телефона на восток → 90° (право = юг 180°)', () {
      // Поворот на -90° вокруг вертикали: верх (+Y) → восток.
      final az = CompassService.azimuthsFromQuat(0, 0, -s, s);
      expect(az.$1, closeTo(90, 1e-6));
      expect(az.$2, closeTo(180, 1e-6));
    });

    test('верх телефона на запад → 270°', () {
      final az = CompassService.azimuthsFromQuat(0, 0, s, s);
      expect(az.$1, closeTo(270, 1e-6));
    });

    test('полный оборот 360°: азимут обходит круг ровно один раз', () {
      // Повороты вокруг вертикали от 0 до 360° шагом 5° — верх монотонно
      // проходит 0..360 ровно один раз (критерий ТЗ для head-up).
      double prev = 0;
      double total = 0;
      for (var i = 1; i <= 72; i++) {
        final half = (i * 5.0 / 2) * math.pi / 180;
        final az = CompassService.azimuthsFromQuat(0, 0, -math.sin(half), math.cos(half));
        final a = az.$1;
        var d = a - prev;
        if (d > 180) d -= 360;
        if (d < -180) d += 360;
        total += d;
        prev = a;
      }
      expect(total, closeTo(360, 1e-3));
    });
  });
}

import 'dart:math' as math;

import 'compass_service.dart';

/// Режим радара (ТЗ «Радар — один режим, без смешивания»):
///   headUp  — верх экрана = куда смотрит телефон; белая стрелка «вперёд»
///             ВСЕГДА вверх, точка осколка = bearing − heading;
///   northUp — точка неподвижна по bearing от севера, белая линия = курс
///             телефона; fallback при недоступном/неточном компасе.
enum RadarMode { headUp, northUp }

/// Чистая геометрия радара — без Flutter-виджетов, покрывается юнит-тестами.
class RadarGeometry {
  RadarGeometry._();

  /// Нормализация угла в 0..360 (градусы, по часовой от севера).
  static double norm360(double deg) => (deg % 360 + 360) % 360;

  /// «Вперёд» экрана (азимут направления вверх экрана) по повороту дисплея
  /// (Surface rotation: 0 portrait, 1 landscapeLeft, 2 reverse portrait,
  /// 3 landscapeRight). Компас отдаёт азимуты верхней и правой кромок.
  static double forwardDeg(CompassReading r, int rotation) {
    switch (rotation) {
      case 1:
        return r.azimuthRightDeg; // экран «вверх» = правая кромка
      case 3:
        return norm360(r.azimuthRightDeg + 180); // левая кромка
      case 2:
        return norm360(r.azimuthTopDeg + 180); // нижняя кромка
      default:
        return r.azimuthTopDeg; // portrait: верхняя кромка
    }
  }

  /// Режим: компас достоверен → head-up; иначе north-up (fallback, ТЗ:
  /// «при плохой точности/отсутствии датчика — fallback north-up»).
  static RadarMode modeFor(CompassReading? r) =>
      (r != null && r.ok) ? RadarMode.headUp : RadarMode.northUp;

  /// Экранный угол точки осколка: 0 = верх экрана, по часовой стрелке.
  ///   head-up:  bearing − heading (при взгляде на осколок точка сверху);
  ///   north-up: bearing (точка неподвижна при повороте на месте).
  /// heading == null (компас недоступен) → эквивалент north-up.
  static double pointScreenAngleDeg({
    required RadarMode mode,
    double? heading,
    required double bearing,
  }) {
    if (mode == RadarMode.headUp && heading != null) {
      return norm360(bearing - heading);
    }
    return norm360(bearing);
  }

  /// Геодезический bearing из точки игрока в точку осколка, 0..360
  /// (начальный азимут большого круга; формула совместима с
  /// server/internal/geo.BearingDeg и geolocator).
  static double bearingDeg(double lat1, double lng1, double lat2, double lng2) {
    final dLon = _rad(lng2 - lng1);
    final la1 = _rad(lat1);
    final la2 = _rad(lat2);
    final y = math.sin(dLon) * math.cos(la2);
    final x = math.cos(la1) * math.sin(la2) -
        math.sin(la1) * math.cos(la2) * math.cos(dLon);
    return norm360(math.atan2(y, x) * 180.0 / math.pi);
  }

  static double _rad(double deg) => deg * math.pi / 180.0;
}

import 'dart:async';
import 'dart:math' as math;

import 'package:sensors_plus/sensors_plus.dart';

/// Компас без NDK (DeepSeek, 26.12): азимут из магнитометра + акселерометра.
///
/// Математика — SensorManager.getRotationMatrix из AOSP:
///   g  — гравитация (низкочастотный фильтр акселерометра);
///   H  = g × m, нормированный (горизонтальная составляющая поля);
///   M' = H × g;
///   R (строки — оси мира east/north/up в координатах телефона)
///   azimuth = atan2(R[1], R[4]) — направление верха телефона,
///   спроецированное на горизонталь: 0° = север, 90° = восток.
/// Ровно та формула, которую официальная документация Android даёт для
/// getOrientation; flutter_compass не нужен (jni/NDK).
///
/// Сглаживание EMA по углу с корректным переходом через 0/360.
/// Деклинация для MVP-1 не учитывается (погрешность ~5–10°, для стрелки радара
/// достаточно; учёт WMM — Этап 2).
class CompassService {
  CompassService._();
  static final CompassService instance = CompassService._();

  final _controller = StreamController<double>.broadcast();
  Stream<double> get azimuthStream => _controller.stream;

  StreamSubscription<AccelerometerEvent>? _accelSub;
  StreamSubscription<MagnetometerEvent>? _magSub;

  // Гравитация: низкочастотный фильтр (EMA) — акселерометр сыплет ускорением
  // вместе с гравитацией; при ходьбе тряска уходит в фильтр.
  double _gx = 0, _gy = 0, _gz = -9.81;
  bool _gravityReady = false;
  // Магнитометр: тоже EMA, иначе стрелка дрожит.
  double _mx = 0, _my = 0, _mz = 0;
  bool _magReady = false;

  double _lastAzimuth = 0;
  bool _started = false;

  static const double _alpha = 0.15; // коэффициент фильтра (0..1; меньше — глаже)
  static const double _minField = 15.0; // мкТл: слабое поле — компас недостоверен

  void start() {
    if (_started) return;
    _started = true;
    _accelSub = accelerometerEventStream(samplingPeriod: const Duration(milliseconds: 50))
        .listen((e) {
      _gx = _ema(_gx, e.x);
      _gy = _ema(_gy, e.y);
      _gz = _ema(_gz, e.z);
      _gravityReady = true;
      _recompute();
    }, onError: (_) {/* нет датчиков/плагина — стрелка просто не двигается */});
    _magSub = magnetometerEventStream(samplingPeriod: const Duration(milliseconds: 50))
        .listen((e) {
      _mx = _ema(_mx, e.x);
      _my = _ema(_my, e.y);
      _mz = _ema(_mz, e.z);
      _magReady = true;
      _recompute();
    }, onError: (_) {/* нет магнитометра — держим прежний азимут */});
  }

  void stop() {
    _accelSub?.cancel();
    _magSub?.cancel();
    _accelSub = null;
    _magSub = null;
    _started = false;
  }

  double _ema(double prev, double cur) =>
      prev == 0 && cur != 0 ? cur : prev + _alpha * (cur - prev);

  void _recompute() {
    if (!_gravityReady || !_magReady) return;
    final double ax = _gx, ay = _gy, az = _gz;
    final double field = math.sqrt(_mx * _mx + _my * _my + _mz * _mz);
    if (field < _minField) return; // рядом металл/магнитные помехи — держим прежний азимут

    // H = g × m (в координатах телефона)
    double hx = ay * _mz - az * _my;
    double hy = az * _mx - ax * _mz;
    double hz = ax * _my - ay * _mx;
    final double hn = math.sqrt(hx * hx + hy * hy + hz * hz);
    if (hn < 1e-9) return; // телефон параллелен полю — сингулярность, пропускаем
    hx /= hn; hy /= hn; hz /= hn;

    // нормированная гравитация
    final double an =
        math.sqrt(ax * ax + ay * ay + az * az);
    if (an < 1e-6) return;
    // ny не участвует в формуле азимута (нужны восток H.y и север M'.y)
    final double nx = ax / an, nz = az / an;

    // M' = H × g — северная ось мира в координатах телефона.
    // R (строки — оси мира east/north/up в координатах телефона):
    //   row0 = H (east), row1 = M' (north), row2 = g (up).
    // Нужен только север (row1.y), восток берём из H.y.
    final double my = hz * nx - hx * nz;

    // Столбец 1 (индексы 1, 4, 7 плоского массива) — направление +Y телефона
    // (верх) в мире: (H.y, M'.y, g.y). Горизонтальная проекция: east=H.y,
    // north=M'.y → азимут по официальной формуле atan2(R[1], R[4]).
    final double east = hy;   // R[1]
    final double north = my;  // R[4]
    if (east.abs() < 1e-9 && north.abs() < 1e-9) return;

    double azim = math.atan2(east, north) * 180.0 / math.pi; // -180..180
    if (azim < 0) azim += 360.0;

    // EMA с переходом через 0/360 (двигаемся по кратчайшей дуге)
    double delta = azim - _lastAzimuth;
    if (delta > 180) delta -= 360;
    if (delta < -180) delta += 360;
    _lastAzimuth = (_lastAzimuth + delta * 0.5) % 360;
    if (_lastAzimuth < 0) _lastAzimuth += 360;
    _controller.add(_lastAzimuth);
  }
}

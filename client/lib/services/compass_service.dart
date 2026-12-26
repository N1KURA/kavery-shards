import 'dart:async';
import 'dart:math' as math;

import 'package:flutter/services.dart';
import 'package:sensors_plus/sensors_plus.dart';

/// Компас MVP-1 (ТЗ «Компас: fused orientation/rotation vector с
/// tilt-компенсацией, проверка accuracy; при плохой точности/отсутствии
/// датчика — fallback north-up»):
///
/// Основной путь — FUSED: TYPE_ROTATION_VECTOR из MainActivity через
/// EventChannel «kavery/orientation» ({x,y,z,w,accuracy}). Tilt-компенсация
/// внутри сенсора; матрица R строится ровно как
/// SensorManager.getRotationMatrixFromVector (AOSP), азимуты:
///   +Y (верх телефона) = atan2(R[1], R[4]) — как getOrientation values[0];
///   +X (право телефона) = atan2(R[0], R[3]);
/// 0° = север, 90° = восток. Не сырой магнитометр.
///
/// Fallback — акселерометр + магнитометр (формула SensorManager
/// .getRotationMatrix из AOSP, tilt-компенсация вручную) — если поток
/// rotation vector не появился за 1.5 с или упал с ошибкой.
///
/// Фильтрация: круговая EMA по кратчайшей дуге (переход через 0/360 корректен).
/// Контроль качества:
///   - accuracy сенсора: UNRELIABLE (0) → ok=false «низкая точность»
///     (радар уходит в north-up); LOW (1) остаётся достоверным (многие
///     устройства держат LOW постоянно);
///   - скачок > 90° за один тик (50 мс) — помеха: не публикуем, копим
///     счётчик; 5 помех подряд → ok=false;
///   - слабое магнитное поле (<15 мкТл, fallback-путь) → ok=false;
///   - нет событий/нет сенсора → ok=false c причиной.
///
/// Азимуты публикуются для ДВУХ кромок: верхней (+Y) и правой (+X).
/// Телефон — жёсткое тело: поворот вокруг вертикали сдвигает оба азимута
/// одинаково, поэтому azimuthRight = azimuthTop + 90 в горизонтальном
/// положении; выбор кромки для «вперёд экрана» — RadarGeometry.forwardDeg
/// по повороту дисплея (MethodChannel kavery/display, Surface rotation 0..3).
class CompassReading {
  final double azimuthTopDeg; // азимут верхней кромки (+Y), 0..360
  final double azimuthRightDeg; // азимут правой кромки (+X), 0..360
  final bool ok; // достоверные данные (источник жив, точность достаточна)
  final String? problem; // причина недостоверности (для предупреждения)

  const CompassReading({
    required this.azimuthTopDeg,
    required this.azimuthRightDeg,
    required this.ok,
    this.problem,
  });
}

class CompassService {
  CompassService._();
  static final CompassService instance = CompassService._();

  static const _rotationChannel = MethodChannel('kavery/display');
  static const _orientationChannel = EventChannel('kavery/orientation');

  final _controller = StreamController<CompassReading>.broadcast();
  Stream<CompassReading> get azimuthStream => _controller.stream;

  CompassReading? get lastReading => _last;
  CompassReading? _last;

  StreamSubscription? _fusedSub;
  StreamSubscription<AccelerometerEvent>? _accelSub;
  StreamSubscription<MagnetometerEvent>? _magSub;
  Timer? _fusedWatch;
  Timer? _legacyWatch;

  bool _started = false;
  bool _fusedAlive = false;
  bool _legacyStarted = false;
  int _spikes = 0;

  // Текущие сглаженные азимуты (публикуются и при ok=false — радар
  // в north-up замирает на последнем валидном значении, без хаоса).
  double _top = 0;
  double _right = 90;

  // Гравитация/поле для fallback-пути (EMA).
  double _gx = 0, _gy = 0, _gz = -9.81;
  double _mx = 0, _my = 0, _mz = 0;
  bool _gravityReady = false, _magReady = false;

  static const double _alpha = 0.35; // круговая EMA (0..1; меньше — глаже)
  static const double _minField = 15.0; // мкТл: слабое поле — компас недостоверен
  static const double _maxJumpDeg = 90; // скачок за тик — помеха

  /// Поворот дисплея (Surface rotation 0..3) для пересчёта «вперёд экрана».
  /// В тестах/без платформы — 0 (portrait).
  Future<int> displayRotation() async {
    try {
      final r = await _rotationChannel.invokeMethod<int>('rotation');
      return r ?? 0;
    } catch (_) {
      return 0;
    }
  }

  void start() {
    if (_started) return;
    _started = true;

    // 1) Fused: rotation vector из MainActivity (tilt-компенсация в сенсоре).
    _fusedSub = _orientationChannel.receiveBroadcastStream().listen(
      (data) {
        try {
          _onFused(Map<String, dynamic>.from(data as Map));
        } catch (_) {/* битое событие пропускаем */}
      },
      onError: (_) => _fallbackToLegacy('нет датчика ориентации'),
    );
    // 2) Fused молчит (сенсора нет/не эмулируется) → fallback через 1.5 с.
    _fusedWatch = Timer(const Duration(milliseconds: 1500), () {
      if (!_fusedAlive) {
        _fallbackToLegacy('нет данных ориентации');
      }
    });
  }

  void stop() {
    _fusedSub?.cancel();
    _accelSub?.cancel();
    _magSub?.cancel();
    _fusedWatch?.cancel();
    _legacyWatch?.cancel();
    _fusedSub = null;
    _accelSub = null;
    _magSub = null;
    _fusedWatch = null;
    _legacyWatch = null;
    _fusedAlive = false;
    _legacyStarted = false;
    _started = false;
  }

  // ── Fused: rotation vector (матрица = getRotationMatrixFromVector, AOSP) ──

  void _onFused(Map<String, dynamic> m) {
    _fusedAlive = true;
    final x = (m['x'] as num?)?.toDouble() ?? 0;
    final y = (m['y'] as num?)?.toDouble() ?? 0;
    final z = (m['z'] as num?)?.toDouble() ?? 0;
    final wRaw = (m['w'] as num?)?.toDouble() ?? 0;
    final w = wRaw > 0 ? wRaw : math.sqrt(math.max(0.0, 1 - x * x - y * y - z * z));
    final accuracy = (m['accuracy'] as num?)?.toInt() ?? 3;

    // Проверка accuracy сенсора (ТЗ): UNRELIABLE → недостоверный.
    if (accuracy == 0) {
      _publish(_top, _right, ok: false, problem: 'низкая точность компаса');
      return;
    }
    final az = azimuthsFromQuat(x, y, z, w);
    _publish(az.$1, az.$2);
  }

  /// Азимуты кромок из кватерниона rotation vector: (верх +Y, право +X).
  /// Матрица R — ровно SensorManager.getRotationMatrixFromVector (AOSP):
  /// R[1]/R[4] — восток/север для +Y (азимут как getOrientation values[0]),
  /// R[0]/R[3] — восток/север для +X. Чистая функция — покрыта тестами.
  static (double, double) azimuthsFromQuat(double x, double y, double z, double w) {
    final q1 = x, q2 = y, q3 = z, q0 = w;
    final sqQ1 = 2 * q1 * q1, sqQ2 = 2 * q2 * q2, sqQ3 = 2 * q3 * q3;
    final q0Q1 = 2 * q0 * q1, q0Q2 = 2 * q0 * q2, q0Q3 = 2 * q0 * q3;
    final q1Q2 = 2 * q1 * q2;
    final r0 = 1 - sqQ2 - sqQ3; // R[0]: east·X
    final r1 = q1Q2 - q0Q3; // R[1]: east·Y
    final r3 = q1Q2 + q0Q3; // R[3]: north·X
    final r4 = 1 - sqQ1 - sqQ3; // R[4]: north·Y
    return (
      norm360(math.atan2(r1, r4) * 180.0 / math.pi),
      norm360(math.atan2(r0, r3) * 180.0 / math.pi),
    );
  }

  void _fallbackToLegacy(String reason) {
    if (_legacyStarted || !_started) return;
    _legacyStarted = true;
    _fusedSub?.cancel();
    _fusedSub = null;
    _fusedWatch?.cancel();
    _fusedWatch = null;
    _accelSub = accelerometerEventStream(
      samplingPeriod: const Duration(milliseconds: 50),
    ).listen((e) {
      _gx = _ema(_gx, e.x);
      _gy = _ema(_gy, e.y);
      _gz = _ema(_gz, e.z);
      _gravityReady = true;
      _recomputeLegacy();
    }, onError: (_) {
      _publish(_top, _right, ok: false, problem: 'нет датчиков');
    });
    _magSub = magnetometerEventStream(
      samplingPeriod: const Duration(milliseconds: 50),
    ).listen((e) {
      _mx = _ema(_mx, e.x);
      _my = _ema(_my, e.y);
      _mz = _ema(_mz, e.z);
      _magReady = true;
      _recomputeLegacy();
    }, onError: (_) {
      _publish(_top, _right, ok: false, problem: 'нет магнитометра');
    });
    // Если оба fallback-потока молчат — фиксируем причину.
    _legacyWatch?.cancel();
    _legacyWatch = Timer(const Duration(milliseconds: 1500), () {
      if (_started && !_gravityReady) {
        _publish(_top, _right, ok: false, problem: reason);
      }
    });
  }

  // ── Fallback: акселерометр + магнитометр (AOSP getRotationMatrix) ──

  double _ema(double prev, double cur) =>
      prev == 0 && cur != 0 ? cur : prev + _alpha * (cur - prev);

  void _recomputeLegacy() {
    if (!_gravityReady || !_magReady) return;
    final ax = _gx, ay = _gy, az = _gz;
    final field = math.sqrt(_mx * _mx + _my * _my + _mz * _mz);
    if (field < _minField) {
      _publish(_top, _right, ok: false, problem: 'слабое магнитное поле');
      return;
    }

    // H = g × m (восточная ось мира в координатах телефона).
    double hx = ay * _mz - az * _my;
    double hy = az * _mx - ax * _mz;
    double hz = ax * _my - ay * _mx;
    final hn = math.sqrt(hx * hx + hy * hy + hz * hz);
    if (hn < 1e-9) return; // сингулярность (телефон параллелен полю)
    hx /= hn;
    hy /= hn;
    hz /= hn;

    final an = math.sqrt(ax * ax + ay * ay + az * az);
    if (an < 1e-6) return;
    final nx = ax / an, ny = ay / an, nz = az / an;

    // M' = H × g — северная ось мира в координатах телефона:
    //   M'x = hy*nz - hz*ny; M'y = hz*nx - hx*nz.
    final mx = hy * nz - hz * ny;
    final my = hz * nx - hx * nz;

    // Азимут верхней кромки (+Y): atan2(R[1], R[4]) — официальная формула.
    final topRad = math.atan2(hy, my);
    // Азимут правой кромки (+X): atan2(R[0], R[3]).
    final rightRad = math.atan2(hx, mx);
    _publish(
      norm360(topRad * 180.0 / math.pi),
      norm360(rightRad * 180.0 / math.pi),
    );
  }

  // ── Публикация с круговой EMA и контролем скачков ──

  void _publish(double topRaw, double rightRaw, {bool? ok, String? problem}) {
    // ok=false — недостоверные данные: публикуем сырые значения без сглаживания
    // (радар в north-up замирает на последнем значении, без хаоса).
    if (ok == false) {
      _last = CompassReading(
        azimuthTopDeg: topRaw,
        azimuthRightDeg: rightRaw,
        ok: false,
        problem: problem,
      );
      _controller.add(_last!);
      return;
    }
    // Скачок > 90° за тик (50 мс) — помеха: копим счётчик, значение не
    // применяем; 5 помех подряд → ok=false (fallback north-up, ТЗ).
    final jump = angularDelta(_top, norm360(topRaw)).abs();
    if (jump > _maxJumpDeg) {
      _spikes++;
      if (_spikes >= 5) {
        _spikes = 0;
        _last = CompassReading(
          azimuthTopDeg: _top,
          azimuthRightDeg: _right,
          ok: false,
          problem: 'помехи (скачки азимута)',
        );
        _controller.add(_last!);
        return;
      }
      return; // одиночный скачок пропускаем
    }
    _spikes = 0;
    _top = _smooth(_top, topRaw);
    _right = _smooth(_right, rightRaw);
    _last = CompassReading(
      azimuthTopDeg: _top,
      azimuthRightDeg: _right,
      ok: true,
    );
    _controller.add(_last!);
  }

  double _smooth(double prev, double cur) =>
      norm360(prev + angularDelta(prev, cur) * _alpha);

  static double norm360(double deg) => (deg % 360 + 360) % 360;

  static double angularDelta(double from, double to) {
    var d = to - from;
    if (d > 180) d -= 360;
    if (d < -180) d += 360;
    return d;
  }
}

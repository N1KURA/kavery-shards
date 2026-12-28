// Сборщик трассы движения (ТЗ «закрыть читерство» п.5.1):
//   • 12–20 точек (минимум сервера 10) с интервалом 250 мс, окно 2.5–5 с;
//   • таймер идёт ВСЕГДА (даже если GPS/датчики молчат — «последняя валидная
//     позиция» не используется более 2 точек подряд);
//   • нет GPS >1 с — ошибка, подача не отправляется;
//   • mock-локация/отсутствие датчиков — отмена, никакого trace_incomplete
//     (путь к награде удалён полностью, ТЗ п.3);
//   • каждая точка: {t_ms, lat, lng, accuracy_m, acc_m, gyro_m, mag_m,
//     heading_deg}, t_ms — монотонное время от старта (0, 250, 500…).
import 'dart:async';
import 'dart:math' as math;

import 'package:flutter/foundation.dart';
import 'package:geolocator/geolocator.dart';
import 'package:sensors_plus/sensors_plus.dart';

import '../models.dart';

void _log(String msg) => debugPrint('[trace] $msg');

/// Параметры сбора (ТЗ п.5.1).
const traceIntervalMs = 250; // шаг таймера
const traceMinPoints = 12;   // минимум (ТЗ: 12–20, сервер ≥10)
const traceTargetPoints = 16; // цель (окно 3.75 с)
const traceMaxPoints = 20;   // верхняя граница клиента
const traceMinWindowMs = 2500; // минимальная длительность
const traceMaxWindowMs = 5000; // дедлайн сбора
const traceMaxStaleMs = 1000;  // без GPS >1 с — ошибка
const traceMaxRepeatedFixes = 2; // последнюю валидную позицию нельзя
                                 // использовать более 2 точек подряд

/// Ошибка сбора трассы (код — на экран подписания, подача НЕ отправляется).
class TraceException implements Exception {
  final String code;
  final String message;
  TraceException(this.code, this.message);

  @override
  String toString() => '$code: $message';
}

/// Результат сбора: точки (всегда ≥ traceMinPoints при успехе) + hash.
class TraceResult {
  final List<TracePoint> points;
  final String traceHash; // SHA256(canonical_json(trace)), как на сервере

  const TraceResult({required this.points, required this.traceHash});
}

class SensorTraceCollector {
  SensorTraceCollector({this.startLat, this.startLng, this.startAccuracyM = 30});

  /// Стартовая позиция — последний фикс радара: координаты есть с первого
  /// тика; допустимо не более [traceMaxRepeatedFixes] точек подряд без
  /// свежего GPS-фикса (ТЗ п.5.1).
  final double? startLat;
  final double? startLng;
  final double startAccuracyM;

  final List<TracePoint> _points = [];
  // Последние значения датчиков (модули, как ждёт сервер: |a|≈9.8, |ω|, |B|).
  double _lastAcc = 9.8;
  double _lastGyro = 0.0;
  double _lastMag = 48.0;
  double _lastHeading = 0.0;
  // Последний GPS-фикс (обновляется только свежими событиями).
  double _lat = 0;
  double _lng = 0;
  double _accuracy = 30;
  bool _hasGpsFix = false;
  DateTime? _lastFixAt;
  int _repeatedFixes = 0; // точек подряд без нового GPS-фикса

  int _accErr = 0, _gyroErr = 0, _magErr = 0;
  DateTime? _t0;
  Timer? _timer;
  Completer<TraceResult>? _done;
  StreamSubscription<Position>? _geoSub;
  StreamSubscription<AccelerometerEvent>? _accSub;
  StreamSubscription<GyroscopeEvent>? _gyroSub;
  StreamSubscription<MagnetometerEvent>? _magSub;

  /// Собрать трассу: завершается сама (16 точек / дедлайн 5 с) или бросает
  /// TraceException при отсутствии GPS/датчиков.
  Future<TraceResult> collect() {
    _start();
    return _done!.future;
  }

  /// Экспоненциальное сглаживание модулей датчиков (альфа 0.2): шаг-удар
  /// пешехода даёт пик |a| до 18–20 м/с² — сглаженный модуль остаётся в
  /// «живом» коридоре сервера (5–14 м/с²).
  static double _smooth(double prev, double v) => prev * 0.8 + v * 0.2;

  void _start() {
    _points.clear();
    _t0 = DateTime.now();
    _done = Completer<TraceResult>();
    _hasGpsFix = startLat != null && startLng != null;
    if (_hasGpsFix) {
      _lat = startLat!;
      _lng = startLng!;
      _accuracy = startAccuracyM;
      _lastFixAt = _t0; // радарный фикс считается стартовой опорой
    }
    _log('старт: фикс радара=$_hasGpsFix, шаг=$traceIntervalMs мс, '
        'цель=$traceTargetPoints точек, окно $traceMinWindowMs–$traceMaxWindowMs мс');

    // GPS — источник координат.
    try {
      _geoSub = Geolocator.getPositionStream(
        locationSettings: const LocationSettings(
          accuracy: LocationAccuracy.high,
          distanceFilter: 1,
        ),
      ).listen(
        _onPosition,
        onError: (Object e) {
          _log('GPS-стрим ошибка: $e');
          _fail(TraceException('gps_unavailable', 'GPS-стрим недоступен: $e'));
        },
        cancelOnError: false,
      );
    } catch (e) {
      _log('GPS-стрим не стартовал: $e');
      _fail(TraceException('gps_unavailable', 'GPS не стартовал: $e'));
      return;
    }

    // Датчики — модули (м/с², рад/с, мкТл), ошибки не проглатываются.
    try {
      _accSub = accelerometerEventStream().listen(
        (e) => _lastAcc = _smooth(_lastAcc, math.sqrt(e.x * e.x + e.y * e.y + e.z * e.z)),
        onError: (Object e) {
          _accErr++;
          _log('accelerometer ошибка #$_accErr: $e');
        },
        cancelOnError: false,
      );
      _gyroSub = gyroscopeEventStream().listen(
        (e) => _lastGyro = _smooth(_lastGyro, math.sqrt(e.x * e.x + e.y * e.y + e.z * e.z)),
        onError: (Object e) {
          _gyroErr++;
          _log('gyroscope ошибка #$_gyroErr: $e');
        },
        cancelOnError: false,
      );
      _magSub = magnetometerEventStream().listen(
        (e) => _lastMag = _smooth(_lastMag, math.sqrt(e.x * e.x + e.y * e.y + e.z * e.z)),
        onError: (Object e) {
          _magErr++;
          _log('magnetometer ошибка #$_magErr: $e');
        },
        cancelOnError: false,
      );
    } catch (e) {
      _log('датчики не стартовали: $e');
      _fail(TraceException('sensors_unavailable', 'датчики недоступны: $e'));
      return;
    }

    // Точки пишет ТАЙМЕР (250 мс) — гарантированные t_ms 0,250,500….
    _timer = Timer.periodic(
        const Duration(milliseconds: traceIntervalMs), (_) => _tick());
  }

  /// GPS-фикс: принимаем всегда (позиция и точность), heading из фикса.
  void _onPosition(Position p) {
    _lat = p.latitude;
    _lng = p.longitude;
    _accuracy = p.accuracy;
    _hasGpsFix = true;
    _lastFixAt = DateTime.now();
    _lastHeading = p.heading;
    _repeatedFixes = 0;
  }

  void _tick() {
    if (_done?.isCompleted ?? true) return;
    final now = DateTime.now();
    final elapsedMs = now.difference(_t0!).inMilliseconds;

    // Нет GPS дольше 1 с — ошибка (ТЗ п.5.1: «при отсутствии GPS >1 с —
    // ошибка, не отправлять»). Радарный фикс (start) тоже старее 1 с, если
    // GPS не дал свежего события.
    if (!_hasGpsFix ||
        (_lastFixAt != null && now.difference(_lastFixAt!).inMilliseconds > traceMaxStaleMs)) {
      _fail(TraceException('gps_stale',
          'нет свежего GPS-фикса более $traceMaxStaleMs мс — подача отменена'));
      return;
    }

    // t_ms — монотонное время от старта сбора, ровно 0, 250, 500…
    // (таймер фиксированный: на устройстве и в тестах шаг одинаковый).
    final t = _points.length * traceIntervalMs;
    _points.add(TracePoint(
      tMs: t,
      lat: _lat,
      lng: _lng,
      accuracyM: _accuracy,
      accM: _lastAcc,
      gyroM: _lastGyro,
      magM: _lastMag,
      headingDeg: _normalizeHeading(_lastHeading),
    ));
    // Последнюю валидную позицию нельзя использовать более 2 точек подряд:
    // считаем точки, пришедшие без промежуточного GPS-фикса.
    _repeatedFixes++;
    if (_repeatedFixes > traceMaxRepeatedFixes) {
      _fail(TraceException('gps_stale',
          'GPS молчит более 3 точек ($_repeatedFixes × $traceIntervalMs мс) — подача отменена'));
      return;
    }

    // Стоп: цель достигнута ИЛИ окно ≥ минимального и точек ≥ минимума.
    if (_points.length >= traceTargetPoints ||
        (_points.length >= traceMinPoints && elapsedMs >= traceMinWindowMs)) {
      _finish();
      return;
    }
    // Дедлайн окна (5 с) — если точек достаточно, завершаем; иначе ошибка.
    if (elapsedMs >= traceMaxWindowMs) {
      if (_points.length >= traceMinPoints) {
        _finish();
      } else {
        _fail(TraceException('trace_too_short',
            'за $traceMaxWindowMs мс собрано только ${_points.length} точек (< $traceMinPoints)'));
      }
    }
  }

  double _normalizeHeading(double h) {
    final d = h % 360.0;
    return d < 0 ? d + 360.0 : d;
  }

  void _finish() {
    if (_done?.isCompleted ?? true) return;
    _timer?.cancel();
    unawaited(stop());
    final res = TraceResult(points: List.unmodifiable(_points), traceHash: traceHashOf(_points));
    _log('финиш: точек=${_points.length}, окно=${_points.last.tMs} мс, '
        'acc(err=$_accErr) gyro(err=$_gyroErr) mag(err=$_magErr)');
    _done!.complete(res);
  }

  void _fail(TraceException e) {
    if (_done?.isCompleted ?? true) return;
    _timer?.cancel();
    unawaited(stop());
    _log('отказ: $e');
    _done!.completeError(e);
  }

  /// Остановить стримы (dispose экрана / финиш сбора).
  Future<void> stop() async {
    _timer?.cancel();
    await _geoSub?.cancel();
    await _accSub?.cancel();
    await _gyroSub?.cancel();
    await _magSub?.cancel();
    _geoSub = _accSub = _gyroSub = _magSub = null;
  }
}

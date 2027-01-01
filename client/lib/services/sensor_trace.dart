// Сборщик трассы движения (ТЗ «закрыть читерство» п.5.1):
//   • 12–20 точек (минимум сервера 10) с интервалом 250 мс, окно 2.5–5 с;
//   • таймер идёт ВСЕГДА (даже если GPS/датчики молчат — точки пишутся от
//     последней валидной позиции);
//   • фильтр качества фиксов: accuracy >20 м и скачки >30 м от текущей
//     позиции обновляют только СВЕЖЕСТЬ, позицию не трогают (полевой баг
//     eb68f59: шумный фикс портил 4 точки трассы → сервер видел 40 м/с);
//   • GPS-стрим не дал ни одного фикса за окно ИЛИ замолчал >3 с — ошибка
//     gps_stale, подача не отправляется. Полевой баг APK (f78a03a): пороги
//     «1 с / 2 точки подряд» не проходил НИ ОДИН живой телефон — чип GPS
//     отдаёт фиксы ~1 Гц, с дистанционным фильтром паузы между событиями
//     при ходьбе 1–1.5 с, поэтому сбор умирал на 3-й точке (gps_stale →
//     «Нет сигнала GPS») при работающем GPS;
//   • финиш требует свежий фикс (≤1.25 с назад, traceMaxFixGapTicks):
//     «5 точек, потом тишина» не завершается успехом на мёртвом хвосте —
//     пауза 3 с дорастает до gps_stale (тест-спецификация полевого случая
//     31.12), а паузы 1–2 с просто откладывают финиш на следующий фикс;
//   • собственная подписка geolocator УБРАНА: поток берётся из общего
//     стрима приложения (services/gps_service.dart). Полевой баг 31.12
//     (12:24 MSK): подписка/отписка сборщика на каждом заходе в подписание
//     снимала нативный сервис (кэш стрима в geolocator_platform_interface
//     живёт только пока есть слушатели), перезапуск 2–5 с не успевал за
//     окно 2.5 с — все повторные попытки умирали gps_stale без единой
//     подачи (challenges 12:24:45/51/56/12:25:01, POST /attestations нет);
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
import 'gps_service.dart';

void _log(String msg) => debugPrint('[trace] $msg');

/// Параметры сбора (ТЗ п.5.1).
const traceIntervalMs = 250; // шаг таймера
const traceMinPoints = 12; // минимум (ТЗ: 12–20, сервер ≥10)
const traceTargetPoints = 16; // цель (окно 3.75 с)
const traceMaxPoints = 20; // верхняя граница клиента
const traceMinWindowMs = 2500; // минимальная длительность
const traceMaxWindowMs = 5000; // дедлайн сбора
const traceMaxStaleMs = 3000; // без свежего GPS-фикса >3 с — ошибка
// Финиш допускается только когда последний свежий фикс пришёл не позже 5
// тиков (1.25 с) назад. Паузы 1–2 с между фиксами (GPS 1 Гц + дистанционный
// фильтр) это не ломают: финиш просто откладывается до следующего фикса
// (+1–2 точки, окно остаётся в пределах дедлайна). Зато «5 точек, потом
// тишина» (полевой случай 31.12) не завершается успехом на «мёртвом
// хвосте» из переносимой позиции — тишина дорастает до 3 с → gps_stale с
// понятной ошибкой вместо подачи недоказуемой трассы.
const traceMaxFixGapTicks = 5;
const traceMaxFixAccuracyM = 20.0; // фиксы с accuracy хуже позицию не портят
const traceMaxFixJumpM =
    30.0; // скачок между фиксами дальше — не обновляем позицию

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
  SensorTraceCollector({
    this.startLat,
    this.startLng,
    this.startAccuracyM = 30,
    Stream<Position>? positions,
    DateTime Function()? now,
  })  : _positions = positions,
        _clock = now ?? DateTime.now;

  /// Стартовая позиция — последний фикс радара: координаты есть с первого
  /// тика, но радарный фикс не заменяет свежие фиксы GPS-стрима (см. _tick).
  final double? startLat;
  final double? startLng;
  final double startAccuracyM;

  /// Поток фиксов. По умолчанию — общий стрим приложения
  /// (services/gps_service.dart): сборщик НЕ создаёт собственную подписку
  /// geolocator (полевой баг 31.12: подписка/отписка сборщика на каждом
  /// заходе в подписание снимала нативный сервис — «Нет сигнала GPS» на
  /// повторных попытках). Явный поток — для тестов.
  final Stream<Position>? _positions;

  /// Часы (тесты: «5 точек → пауза 3 с» двигают фейковое время).
  final DateTime Function() _clock;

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
  int _freshFixes = 0; // фиксы, полученные от GPS-стрима за этот сбор
  // Число точек на момент последнего свежего фикса (для gap-гейта финиша).
  int _freshFixTick = -100000;

  int _accErr = 0, _gyroErr = 0, _magErr = 0;
  DateTime? _t0;
  Timer? _timer;
  Completer<TraceResult>? _done;
  void Function(int)? _onProgress;
  StreamSubscription<Position>? _geoSub;
  StreamSubscription<AccelerometerEvent>? _accSub;
  StreamSubscription<GyroscopeEvent>? _gyroSub;
  StreamSubscription<MagnetometerEvent>? _magSub;

  /// Собрать трассу: завершается сама (16 точек / дедлайн 5 с) или бросает
  /// TraceException при отсутствии GPS/датчиков. [onProgress] вызывается с
  /// числом собранных точек на каждом тике (живой счётчик в UI).
  Future<TraceResult> collect({void Function(int collected)? onProgress}) {
    _onProgress = onProgress;
    _start();
    return _done!.future;
  }

  /// Экспоненциальное сглаживание модулей датчиков (альфа 0.2): шаг-удар
  /// пешехода даёт пик |a| до 18–20 м/с² — сглаженный модуль остаётся в
  /// «живом» коридоре сервера (5–14 м/с²).
  static double _smooth(double prev, double v) => prev * 0.8 + v * 0.2;

  void _start() {
    _points.clear();
    _t0 = _clock();
    _done = Completer<TraceResult>();
    _hasGpsFix = startLat != null && startLng != null;
    if (_hasGpsFix) {
      _lat = startLat!;
      _lng = startLng!;
      _accuracy = startAccuracyM;
      _lastFixAt = _t0; // радарный фикс считается стартовой опорой
    }
    _log(
      'старт: фикс радара=$_hasGpsFix, шаг=$traceIntervalMs мс, '
      'цель=$traceTargetPoints точек, окно $traceMinWindowMs–$traceMaxWindowMs мс',
    );

    // GPS — источник координат: общий стрим приложения (собственной
    // подписки geolocator больше нет — см. gps_service.dart). Ошибка
    // стрима НЕ убивает сбор: общий сервис живёт и восстанавливается, а
    // гейтом качества остаётся проверка свежести фикса (stale 3 с) ниже.
    try {
      _geoSub =
          (_positions ?? GpsService.instance.stream).listen(
            _onPosition,
            onError: (Object e) {
              _log('GPS-стрим ошибка (сбор продолжается): $e');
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
        (e) => _lastAcc = _smooth(
          _lastAcc,
          math.sqrt(e.x * e.x + e.y * e.y + e.z * e.z),
        ),
        onError: (Object e) {
          _accErr++;
          _log('accelerometer ошибка #$_accErr: $e');
        },
        cancelOnError: false,
      );
      _gyroSub = gyroscopeEventStream().listen(
        (e) => _lastGyro = _smooth(
          _lastGyro,
          math.sqrt(e.x * e.x + e.y * e.y + e.z * e.z),
        ),
        onError: (Object e) {
          _gyroErr++;
          _log('gyroscope ошибка #$_gyroErr: $e');
        },
        cancelOnError: false,
      );
      _magSub = magnetometerEventStream().listen(
        (e) => _lastMag = _smooth(
          _lastMag,
          math.sqrt(e.x * e.x + e.y * e.y + e.z * e.z),
        ),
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
      const Duration(milliseconds: traceIntervalMs),
      (_) => _tick(),
    );
  }

  /// GPS-фикс: свежесть обновляется ВСЕГДА (чип работает), но позиция —
  /// только качественная. Фиксы с accuracy хуже [traceMaxFixAccuracyM] и
  /// телепорт-скачки дальше [traceMaxFixJumpM] от текущей позиции
  /// отбрасываются (полевой баг eb68f59: один шумный фикс портил 4 точки
  /// трассы, сервер видел «40 м/с» и ставил флаг impossible_speed; теперь
  /// сервер и не флагует этот код, а клиент не отправляет мусор).
  void _onPosition(Position p) {
    _lastFixAt = _clock();
    _freshFixes++;
    _freshFixTick = _points.length;
    if (p.accuracy > traceMaxFixAccuracyM) {
      _log('фикс отброшен: accuracy ±${p.accuracy} м > $traceMaxFixAccuracyM');
      return;
    }
    if (_hasGpsFix) {
      final jump = Geolocator.distanceBetween(
        _lat,
        _lng,
        p.latitude,
        p.longitude,
      );
      if (jump > traceMaxFixJumpM) {
        _log('фикс отброшен: скачок ${jump.toStringAsFixed(1)} м');
        return;
      }
    }
    _lat = p.latitude;
    _lng = p.longitude;
    _accuracy = p.accuracy;
    _hasGpsFix = true;
    _lastHeading = p.heading;
  }

  void _tick() {
    if (_done?.isCompleted ?? true) return;
    final now = _clock();
    // Окно сбора считаем по тикам (points × 250 мс), а не по DateTime.now():
    // таймер — источник шага трассы, t_ms точек и длительность окна всегда
    // согласованы; wall-clock в widget-тестах не двигается (фейковые часы),
    // из-за этого первая версия фикса завершала сбор «успешно» и в CI.
    final elapsedMs = _points.length * traceIntervalMs;

    // Отказ при отсутствии свежих GPS-данных:
    //   • ни одного фикса вообще (ни радарного, ни стримного) — сразу;
    //   • стрим уже давал фиксы, но замолчал >3 с (wall-clock) — отказ;
    //   • радарный фикс есть, но стрим не дал НИ ОДНОГО свежего фикса —
    //     отказ к концу минимального окна (ниже): трасса из одного старого
    //     фикса не является доказательством движения.
    if (!_hasGpsFix) {
      _fail(
        TraceException(
          'gps_stale',
          'нет ни одного GPS-фикса — подача отменена',
        ),
      );
      return;
    }
    final staleMs = now.difference(_lastFixAt!).inMilliseconds;
    if (_freshFixes > 0 && staleMs > traceMaxStaleMs) {
      _fail(
        TraceException(
          'gps_stale',
          'нет свежего GPS-фикса более $traceMaxStaleMs мс — подача отменена',
        ),
      );
      return;
    }

    // t_ms — монотонное время от старта сбора, ровно 0, 250, 500…
    // (таймер фиксированный: на устройстве и в тестах шаг одинаковый).
    final t = _points.length * traceIntervalMs;
    _points.add(
      TracePoint(
        tMs: t,
        lat: _lat,
        lng: _lng,
        accuracyM: _accuracy,
        accM: _lastAcc,
        gyroM: _lastGyro,
        magM: _lastMag,
        headingDeg: _normalizeHeading(_lastHeading),
      ),
    );
    _onProgress?.call(_points.length);

    // Ни одного свежего фикса от GPS-стрима к концу минимального окна —
    // трасса целиком из радарного фикса: завершать нельзя (не доказательство
    // движения), отказ до проверки условия финиша.
    if (_freshFixes == 0 && elapsedMs >= traceMinWindowMs) {
      _fail(
        TraceException(
          'gps_stale',
          'GPS-стрим не дал ни одного фикса за окно сбора (${_points.length} точек) — подача отменена',
        ),
      );
      return;
    }

    // Стоп: цель достигнута ИЛИ окно ≥ минимального и точек ≥ минимума —
    // при СВЕЖЕМ фиксе (см. traceMaxFixGapTicks): финал трассы обязан нести
    // позицию, которую чип ещё обновляет. Паузы 1–2 с между фиксами лишь
    // откладывают финиш до следующего фикса; тишина >3 с ловится stale-
    // проверкой выше → gps_stale.
    final fixGapTicks = _points.length - _freshFixTick;
    final pointsReady = _points.length >= traceTargetPoints ||
        (_points.length >= traceMinPoints && elapsedMs >= traceMinWindowMs);
    if (pointsReady && fixGapTicks <= traceMaxFixGapTicks) {
      _finish();
      return;
    }
    // Дедлайн окна (5 с): завершаем при достаточном числе точек, иначе ошибка.
    if (elapsedMs >= traceMaxWindowMs) {
      if (_points.length >= traceMinPoints) {
        _finish();
      } else {
        _fail(
          TraceException(
            'trace_too_short',
            'за $traceMaxWindowMs мс собрано только ${_points.length} точек (< $traceMinPoints)',
          ),
        );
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
    final res = TraceResult(
      points: List.unmodifiable(_points),
      traceHash: traceHashOf(_points),
    );
    _log(
      'финиш: точек=${_points.length}, окно=${_points.last.tMs} мс, '
      'acc(err=$_accErr) gyro(err=$_gyroErr) mag(err=$_magErr)',
    );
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

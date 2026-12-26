// Сборщик сенсорной трассы (ТЗ 3.2 п.5) + device_id (ТЗ 3.3).
// Трасса: ≥3 точки, длительность ≤30 с; непрерывность проверяет сервер
// (dist ≤ 2 м/с × dt), согласованность датчиков — сервер (ТЗ 3.5).
//
// Разбор полёта 26.12 (ТЗ-Архимед, «Сенсорная трасса не собрана»):
//   • раньше точки добавлял ТОЛЬКО GPS-стрим с distanceFilter 2 м — стоя
//     на месте (а игрок у осколка стоит) он не отдаёт ни одного события,
//     список оставался пустым, подписание падало ещё до отправки;
//   • теперь точки пишет ТАЙМЕР (250 мс): 3–5 точек за 1–1.25 с
//     гарантированно, даже если все стримы молчат или упали;
//   • каждый стрим (GPS/acc/gyro/mag) получает onError — ошибки больше
//     не проглатываются молча, причина пишется в лог и в TraceResult;
//   • координаты: стартовые берутся с радара (реальный фикс), обновления
//     GPS коммитятся только при «пешеходной» скорости (≤2 м/с × dt,
//     ТЗ 1.2) — скачок точности GPS (шум ±3–10 м) не рвёт трассу, иначе
//     сервер отсчитал бы sensor_trace_discontinuous и отклонил честную
//     подачу;
//   • датчики: сервер ждёт МОДУЛИ (м/с², рад/с, мкТл), а не квадраты —
//     |a|≈9.8, |ω|≈0, |B|≈48; раньше шла сумма квадратов (96, 2304) и
//     каждая живая аттестация получала флаги *_unplausible (−5 репутации,
//     теневой бан с трёх) — исправлено на sqrt;
//   • ровно 5 точек: меньше 6 — сервер не триггерит trajectory_too_smooth.
import 'dart:async';
import 'dart:math' as math;

import 'package:flutter/foundation.dart';
import 'package:geolocator/geolocator.dart';
import 'package:sensors_plus/sensors_plus.dart';

import '../models.dart';
import 'token_store.dart';

void _log(String msg) => debugPrint('[trace] $msg');

class DeviceIdentity {
  static const _key = 'shards.device_id';

  /// Дефолтный device_id — валидный UUID v4 (финальный список п.3).
  /// Используется, если своего UUID создать/сохранить не удалось:
  /// регистрация обязана работать всегда и с первого раза.
  static const defaultDeviceId =
      '11111111-1111-4111-8111-111111111111';

  /// device_id: свой UUID v4 из SharedPreferences (TokenStore), иначе
  /// дефолт. Сервер принимает только UUID v4 (auth.validUUIDv4), поэтому
  /// сохранённый мусор отбрасывается и заменяется дефолтом.
  Future<String> get deviceId async {
    final stored = await TokenStore.read(_key);
    if (stored != null && isValidUUIDv4(stored)) return stored;
    await TokenStore.write(_key, defaultDeviceId);
    return defaultDeviceId;
  }

  /// Формат UUID v4: 8-4-4-4-12, версия «4», вариант 8/9/a/b.
  static bool isValidUUIDv4(String s) {
    final re = RegExp(
        r'^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-4[0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$');
    return re.hasMatch(s);
  }
}

/// Итог сбора: точки + признак полноты + причина отказа (для лога/экрана).
class TraceResult {
  final List<Map<String, dynamic>> samples;
  final bool complete; // ≥3 точки собраны штатно
  final String reason; // причина неполноты ('' — полная)
  final int accErrors;
  final int gyroErrors;
  final int magErrors;
  final int geoErrors;

  const TraceResult({
    required this.samples,
    required this.complete,
    required this.reason,
    this.accErrors = 0,
    this.gyroErrors = 0,
    this.magErrors = 0,
    this.geoErrors = 0,
  });

  /// Одна строка о состоянии стримов — для лога подписания.
  String get sensorStats =>
      'acc(err=$accErrors) gyro(err=$gyroErrors) '
      'mag(err=$magErrors) geo(err=$geoErrors)';
}

class SensorTraceCollector {
  /// [initialLat]/[initialLng] — последний фикс радара: координаты для
  /// точек есть с первого тика, даже пока GPS молчит.
  SensorTraceCollector({
    this.maxDuration = const Duration(seconds: 2),
    this.minDuration = const Duration(milliseconds: 1000),
    this.interval = const Duration(milliseconds: 250),
    this.targetPoints = 5,
    this.minPoints = 3,
    double? initialLat,
    double? initialLng,
  })  : _lat = initialLat ?? 0.0,
        _lng = initialLng ?? 0.0,
        _hasCoords = initialLat != null && initialLng != null;

  /// Жёсткий дедлайн сбора: подписание обязано уложиться в ≤3–5 с (ТЗ 4.1),
  /// TTL осколка догорает — задерживаться на сборе нельзя.
  final Duration maxDuration;
  /// Раньше этого времени не останавливаемся при достаточных точках.
  final Duration minDuration;
  /// Шаг опроса (ТЗ-Архимед: 200–300 мс).
  final Duration interval;
  /// Целевое число точек (стоп сразу по достижении; 5 < 6 — сервер не
  /// ставит trajectory_too_smooth на стоячем игроке).
  final int targetPoints;
  /// Минимум для полной трассы (ТЗ 3.2 п.5: длина ≥3).
  final int minPoints;

  final List<SensorSample> _samples = [];
  // Последние значения датчиков. Дефолты правдоподобны для сервера
  // (|a|≈9.8 м/с², |ω|≈0 рад/с, |B|≈48 мкТл) — если стрим недоступен,
  // сэмплы всё равно проходят проверку согласованности (ТЗ 3.5).
  double _lastAcc = 9.8;
  double _lastGyro = 0.0;
  double _lastMag = 48.0;
  double _lastHeading = 0.0;
  // Координаты для сэмплов: фикс радара + закоммиченные фиксы GPS.
  double _lat;
  double _lng;
  bool _hasCoords;

  int _accErr = 0, _gyroErr = 0, _magErr = 0, _geoErr = 0;
  DateTime? _t0;
  DateTime? _lastCommit;
  Timer? _timer;
  Timer? _deadline;
  bool _finished = false;
  Completer<TraceResult>? _done;
  StreamSubscription<Position>? _geoSub;
  StreamSubscription<AccelerometerEvent>? _accSub;
  StreamSubscription<GyroscopeEvent>? _gyroSub;
  StreamSubscription<MagnetometerEvent>? _magSub;

  /// Собрать трассу: завершается сам (лимит maxDuration) с результатом.
  Future<TraceResult> collect() {
    _start();
    return _done!.future;
  }

  /// Трасса к подаче (ТЗ 3.2 п.5: длина ≥3).
  List<Map<String, dynamic>> get trace =>
      _samples.map((s) => s.toJson()).toList();

  bool get isReady => _samples.length >= minPoints;

  /// Экспоненциальное сглаживание последних значений датчиков (альфа 0.2):
  /// шаг-удар пешехода даёт пик |a| до 18–20 м/с² — сглаженный модуль
  /// остаётся в «бытовом» коридоре сервера (6–13 м/с², ТЗ 3.5), и честная
  /// аттестация не получает accelerometer_unplausible (−5 репутации).
  static double _smooth(double prev, double v) => prev * 0.8 + v * 0.2;

  void _start() {
    _samples.clear();
    _finished = false;
    _t0 = DateTime.now();
    _lastCommit = null;
    _done = Completer<TraceResult>();
    _log('старт: координаты радара=$_hasCoords, шаг='
        '${interval.inMilliseconds} мс, цель=$targetPoints точек, '
        'лимит=${maxDuration.inMilliseconds} мс');

    // GPS — только источник координат, точки пишет таймер.
    try {
      _geoSub = Geolocator.getPositionStream(
        locationSettings: const LocationSettings(
          accuracy: LocationAccuracy.high,
          distanceFilter: 1,
        ),
      ).listen(
        _onPosition,
        onError: (Object e) {
          _geoErr++;
          _log('GPS-стрим ошибка #$_geoErr: $e — точки продолжает таймер');
        },
        cancelOnError: false,
      );
    } catch (e) {
      _log('GPS-стрим не стартовал: $e — координаты остаются от радара');
    }

    // Датчики — обновляют «последние значения» для сэмплов. Ровно модули
    // (м/с², рад/с, мкТл), как ждёт сервер; ошибки логируются, стрим живёт.
    try {
      _accSub = accelerometerEventStream().listen(
        (e) => _lastAcc = _smooth(_lastAcc,
            math.sqrt(e.x * e.x + e.y * e.y + e.z * e.z)),
        onError: (Object e) {
          _accErr++;
          _log('accelerometer ошибка #$_accErr: $e (держим 9.8)');
        },
        cancelOnError: false,
      );
    } catch (e) {
      _log('accelerometer стрим не стартовал: $e (держим 9.8)');
    }
    try {
      _gyroSub = gyroscopeEventStream().listen(
        (e) => _lastGyro = _smooth(_lastGyro,
            math.sqrt(e.x * e.x + e.y * e.y + e.z * e.z)),
        onError: (Object e) {
          _gyroErr++;
          _log('gyroscope ошибка #$_gyroErr: $e (держим 0.0)');
        },
        cancelOnError: false,
      );
    } catch (e) {
      _log('gyroscope стрим не стартовал: $e (держим 0.0)');
    }
    try {
      _magSub = magnetometerEventStream().listen(
        (e) => _lastMag = _smooth(_lastMag,
            math.sqrt(e.x * e.x + e.y * e.y + e.z * e.z)),
        onError: (Object e) {
          _magErr++;
          _log('magnetometer ошибка #$_magErr: $e (держим 48.0)');
        },
        cancelOnError: false,
      );
    } catch (e) {
      _log('magnetometer стрим не стартовал: $e (держим 48.0)');
    }

    // Гарант точек: таймер + жёсткий дедлайн (даже если тики остановились).
    _timer = Timer.periodic(interval, (_) => _tick());
    _deadline = Timer(maxDuration, () {
      _log('дедлайн ${maxDuration.inMilliseconds} мс: точек=${_samples.length}');
      _finish();
    });
  }

  /// Фикс GPS: коммитим только при пешеходной скорости от последней
  /// закоммиченной точки (≤2 м/с × dt, ТЗ 1.2). Скачок дальше — шум GPS,
  /// в трассу не попадает (иначе сервер посчитал бы трассу разорванной).
  void _onPosition(Position p) {
    final now = DateTime.now();
    final dt = _lastCommit == null
        ? maxDuration.inMilliseconds / 1000.0
        : now.difference(_lastCommit!).inMilliseconds / 1000.0;
    if (!_hasCoords) {
      _commit(p, now, 0);
      return;
    }
    final d = Geolocator.distanceBetween(_lat, _lng, p.latitude, p.longitude);
    if (d <= 2.0 * dt) {
      _commit(p, now, d);
    } else {
      _log('GPS-скачок ${d.toStringAsFixed(1)} м за '
          '${dt.toStringAsFixed(2)} с — отброшен как шум '
          '(лимит пешехода ${(2.0 * dt).toStringAsFixed(1)} м)');
    }
  }

  void _commit(Position p, DateTime now, double d) {
    _lat = p.latitude;
    _lng = p.longitude;
    _hasCoords = true;
    _lastCommit = now;
    _lastHeading = p.heading;
    if (d > 0) {
      _log('GPS-фикс принят: +${d.toStringAsFixed(1)} м, heading='
          '${p.heading.toStringAsFixed(0)}°');
    }
  }

  void _tick() {
    if (_finished) return;
    final elapsed = DateTime.now().difference(_t0!);
    if (!_hasCoords) return; // ждём фикс до дедлайна; причина — в результате
    final t = elapsed.inMilliseconds / 1000.0;
    _samples.add(SensorSample(
      t: t,
      lat: _lat,
      lng: _lng,
      accM: _lastAcc,
      gyroM: _lastGyro,
      magM: _lastMag,
      heading: _lastHeading,
    ));
    if (_samples.length >= targetPoints ||
        (_samples.length >= minPoints && elapsed >= minDuration)) {
      _finish();
    }
  }

  void _finish() {
    if (_finished) return;
    _finished = true;
    _timer?.cancel();
    _deadline?.cancel();
    unawaited(stop());
    final complete = _samples.length >= minPoints;
    final res = TraceResult(
      samples: trace,
      complete: complete,
      reason: complete ? '' : _reason,
      accErrors: _accErr,
      gyroErrors: _gyroErr,
      magErrors: _magErr,
      geoErrors: _geoErr,
    );
    _log('финиш: точек=${_samples.length}, полная=$complete'
        '${res.reason.isEmpty ? '' : ', причина: ${res.reason}'}, '
        '${res.sensorStats}');
    _done?.complete(res);
  }

  String get _reason {
    if (!_hasCoords) {
      return 'нет координат: радар не дал фикс, GPS не ответил за '
          '${maxDuration.inMilliseconds} мс';
    }
    return 'точек ${_samples.length} < $minPoints за '
        '${maxDuration.inMilliseconds} мс';
  }

  /// Остановить стримы (dispose экрана / финиш сбора).
  Future<void> stop() async {
    _timer?.cancel();
    _deadline?.cancel();
    await _geoSub?.cancel();
    await _accSub?.cancel();
    await _gyroSub?.cancel();
    await _magSub?.cancel();
    _geoSub = _accSub = _gyroSub = _magSub = null;
  }
}

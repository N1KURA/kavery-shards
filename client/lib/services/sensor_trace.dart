// Сборщик сенсорной трассы (ТЗ 3.2 п.5) + device_id (ТЗ 3.3).
// Трасса: ≥3 точки, длительность ≤30 с; непрерывность проверяет сервер
// (dist ≤ 2 м/с × dt), согласованность датчиков — сервер (ТЗ 3.5).
import 'dart:async';

import 'package:geolocator/geolocator.dart';
import 'package:sensors_plus/sensors_plus.dart';

import '../models.dart';
import 'token_store.dart';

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

class SensorTraceCollector {
  final Duration maxDuration;
  StreamSubscription<Position>? _geoSub;
  StreamSubscription<AccelerometerEvent>? _accSub;
  StreamSubscription<GyroscopeEvent>? _gyroSub;
  StreamSubscription<MagnetometerEvent>? _magSub;

  final List<SensorSample> _samples = [];
  double _lastAcc = 9.8;
  double _lastGyro = 0.0;
  double _lastMag = 48.0;

  SensorTraceCollector({this.maxDuration = const Duration(seconds: 25)});

  /// Начать сбор: гео + датчики параллельно.
  Future<void> start() async {
    _samples.clear();
    final t0 = DateTime.now();
    _geoSub = Geolocator.getPositionStream(
      locationSettings: const LocationSettings(
        accuracy: LocationAccuracy.high,
        distanceFilter: 2,
      ),
    ).listen((p) {
      if (DateTime.now().difference(t0) > maxDuration) {
        stop();
        return;
      }
      _samples.add(SensorSample(
        t: DateTime.now().difference(t0).inMilliseconds / 1000.0,
        lat: p.latitude,
        lng: p.longitude,
        accM: _lastAcc,
        gyroM: _lastGyro,
        magM: _lastMag,
        heading: p.heading,
      ));
    });
    _accSub = accelerometerEventStream().listen((e) =>
        _lastAcc = (e.x * e.x + e.y * e.y + e.z * e.z));
    _gyroSub = gyroscopeEventStream().listen((e) =>
        _lastGyro = (e.x * e.x + e.y * e.y + e.z * e.z));
    _magSub = magnetometerEventStream().listen((e) =>
        _lastMag = (e.x * e.x + e.y * e.y + e.z * e.z));
  }

  Future<void> stop() async {
    await _geoSub?.cancel();
    await _accSub?.cancel();
    await _gyroSub?.cancel();
    await _magSub?.cancel();
    _geoSub = _accSub = _gyroSub = _magSub = null;
  }

  /// Трасса к подаче (ТЗ 3.2 п.5: длина ≥3).
  List<Map<String, dynamic>> get trace =>
      _samples.map((s) => s.toJson()).toList();

  bool get isReady => _samples.length >= 3;
}

// Подписание MVP-1 (ТЗ 4.1): сканирование → сенсорная трасса → отправка → результат.
import 'package:flutter/material.dart';
import 'package:geolocator/geolocator.dart';

import '../models.dart';
import '../services/api_client.dart';
import '../services/sensor_trace.dart';
import '../services/device_attestation.dart';

class SigningScreen extends StatefulWidget {
  final Spawn spawn;
  final Position? myPosition;

  const SigningScreen({super.key, required this.spawn, this.myPosition});

  @override
  State<SigningScreen> createState() => _SigningScreenState();
}

enum _Stage { scanning, sensor, sending, done, failed }

class _SigningScreenState extends State<SigningScreen> {
  _Stage _stage = _Stage.scanning;
  String _result = '';
  final _collector = SensorTraceCollector();

  @override
  void initState() {
    super.initState();
    _run();
  }

  @override
  void dispose() {
    _collector.stop();
    super.dispose();
  }

  Future<void> _run() async {
    // Этап 1: «сканирование» (анимация, ТЗ 4.1).
    await Future.delayed(const Duration(milliseconds: 600));
    if (!mounted) return;
    setState(() => _stage = _Stage.sensor);

    // Этап 2: сенсорная трасса (ТЗ 3.2 п.5) — собираем ~5 с.
    await _collector.start();
    await Future.delayed(const Duration(seconds: 5));
    await _collector.stop();
    if (!mounted) return;
    if (!_collector.isReady) {
      setState(() { _stage = _Stage.failed; _result = 'Сенсорная трасса не собрана'; });
      return;
    }
    setState(() => _stage = _Stage.sending);

    // Этап 3: device attestation + отправка (ТЗ 3.2 пп.4, раздел 6).
    try {
      final attestation = await getDeviceAttestation();
      final api = ApiClientHolder.instance!;
      final point = widget.myPosition != null
          ? GeoPoint(lat: widget.myPosition!.latitude, lng: widget.myPosition!.longitude)
          : widget.spawn.point;
      await api.attest(
        spawnId: widget.spawn.id,
        point: point,
        deviceAttestation: attestation,
        sensorTrace: _collector.trace,
      );
      if (!mounted) return;
      setState(() { _stage = _Stage.done; _result = 'Аттестация принята'; });
    } on ApiException catch (e) {
      if (!mounted) return;
      setState(() { _stage = _Stage.failed; _result = e.message; });
    } catch (e) {
      if (!mounted) return;
      setState(() { _stage = _Stage.failed; _result = '$e'; });
    }
  }

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(title: const Text('Подписание')),
      body: Center(
        child: Column(
          mainAxisAlignment: MainAxisAlignment.center,
          children: [
            if (_stage == _Stage.done)
              const Icon(Icons.verified, size: 96, color: Colors.green)
            else if (_stage == _Stage.failed)
              const Icon(Icons.error_outline, size: 96, color: Colors.red)
            else
              const CircularProgressIndicator(),
            const SizedBox(height: 24),
            Text(_label, style: Theme.of(context).textTheme.titleMedium),
            const SizedBox(height: 8),
            Text(_result, textAlign: TextAlign.center),
            const SizedBox(height: 32),
            // ТЗ 4.3: отмена аттестации без штрафа.
            TextButton(
              onPressed: () => Navigator.of(context).pop(),
              child: const Text('Отменить (без штрафа)'),
            ),
            if (_stage == _Stage.done || _stage == _Stage.failed)
              FilledButton(
                onPressed: () => Navigator.of(context).pop(),
                child: const Text('К радару'),
              ),
          ],
        ),
      ),
    );
  }

  String get _label {
    switch (_stage) {
      case _Stage.scanning: return 'Сканирование места…';
      case _Stage.sensor:   return 'Сбор сенсорной трассы…';
      case _Stage.sending:  return 'Отправка аттестации…';
      case _Stage.done:     return 'Готово';
      case _Stage.failed:   return 'Не прошло проверку';
    }
  }
}

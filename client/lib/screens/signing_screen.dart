// Подписание MVP-1 (ТЗ 4.1): сканирование → сенсорная трасса → отправка → результат.
//
// Разбор полёта 26.12 (ТЗ-Архимед):
//   • сбор трассы ≤2 с (было 5 с «и висим»: на 1 м оставалось 38 с TTL —
//     подписание обязано занимать ≤3–5 с);
//   • TTL проверяется ДО сбора и ПОСЛЕ — «осколок истёк» вместо
//     «Сенсорная трасса не собрана» (та ошибка была про пустой GPS-стрим,
//     стоя на месте игрок не получал событий и падал до отправки);
//   • фоллбек MVP: датчики недоступны/трасса пустая — подписание НЕ
//     блокируется, уходит с флагом trace_incomplete (сервер принимает
//     с флагом, а не отказом);
//   • все ошибки стримов и отправки логируются с явной причиной.
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:geolocator/geolocator.dart';

import '../models.dart';
import '../services/api_client.dart';
import '../services/sensor_trace.dart';
import '../services/device_attestation.dart';

void _log(String msg) => debugPrint('[sign] $msg');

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
  SensorTraceCollector? _collector;

  @override
  void initState() {
    super.initState();
    _run();
  }

  @override
  void dispose() {
    _collector?.stop();
    super.dispose();
  }

  /// TTL-гейт: осколок догорел — не тратим ни секунды на сбор трассы.
  bool get _expired => widget.spawn.ttlSeconds <= 0;

  void _fail(String msg) {
    if (!mounted) return;
    setState(() { _stage = _Stage.failed; _result = msg; });
  }

  Future<void> _run() async {
    // Этап 1: «сканирование» (анимация, ТЗ 4.1).
    await Future.delayed(const Duration(milliseconds: 600));
    if (!mounted) return;
    _log('старт: ttl=${widget.spawn.ttlSeconds} с, '
        'позиция радара=${widget.myPosition != null ? 'есть' : 'нет'}');

    if (_expired) {
      _fail('Осколок истёк — возьмите новый на радаре');
      return;
    }

    // Этап 2: сенсорная трасса — таймер 250 мс, ≤2 с, 3–5 точек
    // гарантированно (стоя на месте в том числе).
    setState(() => _stage = _Stage.sensor);
    final collector = SensorTraceCollector(
      initialLat: widget.myPosition?.latitude,
      initialLng: widget.myPosition?.longitude,
    );
    _collector = collector;
    final trace = await collector.collect();
    _log('трасса: ${trace.samples.length} точек, полная=${trace.complete}'
        '${trace.reason.isEmpty ? '' : ', причина: ${trace.reason}'}, '
        '${trace.sensorStats}');

    // TTL мог догореть за время сбора (≤2 с) — проверяем ещё раз.
    if (_expired) {
      _fail('Осколок истёк — возьмите новый на радаре');
      return;
    }
    setState(() => _stage = _Stage.sending);

    // Этап 3: device attestation + отправка (ТЗ 3.2 пп.4, раздел 6).
    // Фоллбек MVP: неполная/пустая трасса не блокирует подписание.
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
        sensorTrace: trace.samples,
        traceIncomplete: !trace.complete,
      );
      if (!mounted) return;
      setState(() { _stage = _Stage.done; _result = 'Аттестация принята'; });
    } on ApiException catch (e) {
      if (!mounted) return;
      _log('отправка отклонена: $e');
      // TTL умер на отправке — человеческим языком, не «трасса не собрана».
      if (e.message.toLowerCase().contains('ttl')) {
        _fail('Осколок истёк — возьмите новый на радаре');
      } else {
        _fail(e.message);
      }
    } catch (e) {
      if (!mounted) return;
      _log('отправка упала: $e');
      _fail('Нет связи с сервером: $e');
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
            // ТЗ 4.3: отмена аттестации без штрафа — только пока аттестация
            // ещё НЕ принята. На экране «Готово. Аттестация принята» кнопки
            // отмены нет (финальный список п.3): отменять уже нечего.
            if (_stage != _Stage.done)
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

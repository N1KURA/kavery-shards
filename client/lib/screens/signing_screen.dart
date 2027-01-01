// Подписание (ТЗ 4.1 + ТЗ «закрыть читерство» п.5/п.10):
// mock/датчики-гейт → ЖДЁМ ТОЧНЫЙ GPS → attestations/challenge → СБОР
// ТРАССЫ 12–20 точек (250 мс, окно 2.5–5 с, подсказка двигаться к осколку)
// → TEE-аттестация → отправка → результат.
//
//   • сбор трассы стартует ПОСЛЕ получения challenge (привязан user+spawn);
//   • «Готово» без кнопки отмены (отменять нечего); при отказе — причина
//     сервера/клиента (too_far, no_movement, mock_location, trace_too_short…)
//     и БЕЗ кнопки повторной отправки: повтор только с новым challenge и
//     новым сбором (повторный заход с радара);
//   • trace_incomplete не существует: при любой ошибке сбора подача не
//     отправляется вовсе (ТЗ п.3).
import 'dart:async';

import 'package:flutter/material.dart';
import 'package:geolocator/geolocator.dart';

import '../models.dart';
import '../services/api_client.dart';
import '../services/device_attestation.dart';
import '../services/gps_service.dart';
import '../services/sensor_trace.dart';

class SigningScreen extends StatefulWidget {
  final Spawn spawn;
  final Position? myPosition;

  const SigningScreen({super.key, required this.spawn, this.myPosition});

  @override
  State<SigningScreen> createState() => _SigningScreenState();
}

enum _Stage {
  checking,  // mock/датчики/TEE-гейт
  gpsWait,   // ждём ТОЧНЫЙ GPS-фикс (≤20 м) ДО challenge — полевой случай 29.12
  challenge, // attestations/challenge
  recording, // сбор трассы 12–20 точек
  attesting, // TEE-ключ + отправка
  done,
  failed,
}

class _SigningScreenState extends State<SigningScreen> {
  _Stage _stage = _Stage.checking;
  String _result = '';
  SensorTraceCollector? _collector;
  int _recordedPoints = 0;
  String _gpsWaitInfo = ''; // живой прогресс ожидания: «сейчас ±N м»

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

  /// Ждём точный GPS-фикс (≤[traceMaxFixAccuracyM] м), максимум 45 с.
  /// Последний известный фикс — мгновенный старт, если он свежий и точный;
  /// иначе стрим с живым прогрессом «сейчас ±N м» в статусе.
  ///
  /// Стрим берётся ТОЛЬКО из общего сервиса (GpsService): собственная
  /// подписка getPositionStream здесь была одной из причин полевого бага
  /// 31.12 — её отписка (finally) после точного фикса снимала нативный
  /// сервис, и сборщик трассы, стартовав следом, не получал ни одного
  /// фикса за окно (gps_stale → «Нет сигнала GPS» на повторных попытках).
  Future<Position> _waitForAccurateFix() async {
    // Самый свежий фикс общего стрима — мгновенный старт.
    final gps = GpsService.instance;
    final last = gps.lastPosition;
    final lastAt = gps.lastAt;
    if (last != null &&
        lastAt != null &&
        last.accuracy <= traceMaxFixAccuracyM &&
        DateTime.now().difference(lastAt).inMinutes < 2) {
      return last;
    }
    // Платформенный «последний известный» — запасной мгновенный старт.
    try {
      final known = await Geolocator.getLastKnownPosition();
      if (known != null &&
          known.accuracy <= traceMaxFixAccuracyM &&
          DateTime.now().difference(known.timestamp).inMinutes < 2) {
        return known;
      }
    } catch (_) {/* нет последней позиции — ждём общий стрим */}
    final completer = Completer<Position>();
    StreamSubscription<Position>? sub;
    Timer? timeout;
    sub = gps.stream.listen((p) {
      if (completer.isCompleted) return;
      if (p.accuracy <= traceMaxFixAccuracyM) {
        completer.complete(p);
      } else if (mounted) {
        setState(() =>
            _gpsWaitInfo = 'сейчас ±${p.accuracy.toStringAsFixed(0)} м');
      }
    }, onError: (Object e) {
      if (!completer.isCompleted) {
        completer.completeError(
            TraceException('gps_unavailable', 'GPS-стрим недоступен: $e'));
      }
    });
    timeout = Timer(const Duration(seconds: 45), () {
      if (!completer.isCompleted) {
        completer.completeError(TraceException(
            'gps_inaccurate',
            'за 45 с не дождались точного GPS-фикса '
            '(нужно ≤${traceMaxFixAccuracyM.toStringAsFixed(0)} м)'));
      }
    });
    try {
      return await completer.future;
    } finally {
      await sub.cancel();
      timeout.cancel();
    }
  }

  void _fail(String msg, {_Stage stage = _Stage.failed}) {
    if (!mounted) return;
    setState(() { _stage = stage; _result = msg; });
  }

  Future<void> _run() async {
    if (_expired) {
      _fail('Осколок истёк — возьмите новый на радаре');
      return;
    }

    // Этап 1: гейты честности (ТЗ п.3/п.10): mock, датчики.
    setState(() => _stage = _Stage.checking);
    try {
      final mock = await IntegrityChannel.checkMockLocation();
      if (mock.mock) {
        _fail('Обнаружена подмена геолокации — подписание запрещено');
        return;
      }
      final sensors = await IntegrityChannel.sensorsAvailable();
      if (!sensors) {
        _fail('Датчики недоступны — подписание запрещено');
        return;
      }
    } on IntegrityException catch (e) {
      _fail('Устройство не проходит проверку: ${e.message}');
      return;
    } catch (e) {
      _fail('Проверка устройства не удалась: $e');
      return;
    }

    if (_expired) {
      _fail('Осколок истёк — возьмите новый на радаре');
      return;
    }

    // Этап 2 (полевой случай 29.12): ждём ТОЧНЫЙ GPS ДО запроса challenge.
    // Трассе нужны фиксы ≤20 м, серверу — финальная точка ≤30 м. Раньше
    // challenge запрашивался сразу: при «холодном»/шумном GPS сбор умирал
    // (gps_stale/too_far) и попытка сгорала — приходилось выходить с экрана
    // и заходить заново. Теперь до challenge дожидаемся качественного
    // фикса (лимит 45 с) — попытки не сгорают на плохом GPS.
    setState(() => _stage = _Stage.gpsWait);
    Position goodFix;
    try {
      goodFix = await _waitForAccurateFix();
    } on TraceException catch (e) {
      _fail(_traceErrorText(e.code, e.message));
      return;
    } catch (e) {
      _fail('Ожидание GPS не удалось: $e');
      return;
    }

    // Этап 3: attestations/challenge (привязан user+spawn) — сбор трассы
    // стартует ПОСЛЕ его получения (ТЗ п.5.1).
    setState(() => _stage = _Stage.challenge);
    final api = ApiClientHolder.instance!;
    AttestationChallenge challenge;
    try {
      challenge = await api.attestationChallenge(widget.spawn.id);
    } on ApiException catch (e) {
      if (e.message.toLowerCase().contains('ttl')) {
        _fail('Осколок истёк — возьмите новый на радаре');
      } else {
        _fail(e.message);
      }
      return;
    } catch (e) {
      _fail('Нет связи с сервером: $e');
      return;
    }
    if (challenge.ttlSeconds <= 0) {
      _fail('Challenge истёк — вернитесь на радар и попробуйте снова');
      return;
    }

    // Этап 4: сбор трассы 12–20 точек (250 мс, окно 2.5–5 с). Старт — свежий
    // точный фикс из gpsWait (не старый радарный): у трассы и сервера
    // «честная» стартовая опора.
    setState(() => _stage = _Stage.recording);
    final collector = SensorTraceCollector(
      startLat: goodFix.latitude,
      startLng: goodFix.longitude,
      startAccuracyM: goodFix.accuracy,
    );
    _collector = collector;
    TraceResult trace;
    try {
      trace = await collector.collect(onProgress: (n) {
        if (mounted) setState(() => _recordedPoints = n);
      });
    } on TraceException catch (e) {
      _fail(_traceErrorText(e.code, e.message));
      return;
    } catch (e) {
      _fail('Сбор трассы не удался: $e');
      return;
    }
    _recordedPoints = trace.points.length;

    // TTL мог догореть за время сбора — проверяем ещё раз.
    if (_expired) {
      _fail('Осколок истёк — возьмите новый на радаре');
      return;
    }

    // Этап 5: TEE-аттестация + отправка (challenge_id + trace_hash +
    // device_attestation, ТЗ п.5/п.9).
    setState(() => _stage = _Stage.attesting);
    try {
      // Свежая TEE-аттестация: новый ключ под challenge, подпись
      // SHA256(challenge_hex | spawn_id | trace_hash) — ровно тот payload,
      // что сервер строит сам и проверяет листовым сертификатом цепочки.
      final proof = await IntegrityChannel.generateKeyAttestation(
        challenge: challenge,
        payloadHashHex: '${widget.spawn.id}|${trace.traceHash}',
      );
      await api.attest(
        spawnId: widget.spawn.id,
        challenge: challenge,
        deviceAttestation: proof,
        sensorTrace: trace.points,
        traceHash: trace.traceHash,
      );
      if (!mounted) return;
      setState(() { _stage = _Stage.done; _result = 'Аттестация принята'; });
    } on IntegrityException catch (e) {
      _fail('Аппаратная аттестация не удалась: ${e.message}');
    } on ApiException catch (e) {
      if (e.message.toLowerCase().contains('ttl')) {
        _fail('Осколок истёк — возьмите новый на радаре');
      } else {
        _fail(_serverErrorText(e.code, e.message));
      }
    } catch (e) {
      _fail('Нет связи с сервером: $e');
    }
  }

  /// Человеческие причины отказа сбора трассы (ТЗ п.10).
  String _traceErrorText(String code, String message) {
    switch (code) {
      case 'gps_stale':
      case 'gps_unavailable':
        return 'Нет сигнала GPS — выйдите на открытое место и попробуйте снова';
      case 'gps_inaccurate':
        return 'GPS слишком неточен — выйдите на открытое место и попробуйте '
            'ещё раз (с радара)';
      case 'sensors_unavailable':
        return 'Датчики недоступны — подписание невозможно';
      case 'trace_too_short':
        return 'Трасса не собрана — двигайтесь к осколку во время записи';
    }
    return message;
  }

  /// Человеческие причины отказа сервера (ТЗ п.10: too_far, no_movement,
  /// mock_location, trace_too_short и т.д.).
  String _serverErrorText(String code, String message) {
    switch (code) {
      case 'too_far':
        return 'Вы слишком далеко от осколка — подойдите ближе 30 м';
      case 'no_approach':
        return 'Нет приближения к осколку — пройдите 5–10 м к точке';
      case 'no_movement':
      case 'sensors_static':
        return 'Движение не зафиксировано — идите во время записи';
      case 'impossible_speed':
      case 'teleport':
        return 'Скорость невозможна для пешехода';
      case 'mock_location':
        return 'Обнаружена подмена геолокации';
      case 'trace_too_short':
      case 'trace_timing':
        return 'Трасса не собрана полностью — попробуйте ещё раз с радара';
      case 'foreign_spawn':
        return 'Этот осколок выдан другому игроку';
      case 'trace_hash_mismatch':
        return 'Трасса повреждена при передаче — попробуйте с радара';
      case 'spawn_expired':
      case 'spawn_not_active':
        return 'Осколок истёк — возьмите новый на радаре';
      case 'shadowbanned':
        return 'Подписания недоступны (проверка аккаунта)';
      case 'replay':
        return 'Повтор подачи — нужна новая попытка с радара';
    }
    return message;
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
            if (_stage == _Stage.gpsWait) ...[
              Text(
                _gpsWaitInfo.isEmpty
                    ? 'Нужен точный GPS-фикс (≤20 м) — выйди на открытое место'
                    : 'Сейчас $_gpsWaitInfo — нужно ≤20 м. Выйди на открытое место',
                textAlign: TextAlign.center,
                style: const TextStyle(color: Colors.amberAccent),
              ),
              const SizedBox(height: 8),
            ],
            if (_stage == _Stage.recording)
              Text(
                'Идёт запись трассы ($_recordedPoints/$traceTargetPoints точек): '
                'пройдите 5–10 м к осколку, не останавливайтесь',
                textAlign: TextAlign.center,
                style: const TextStyle(color: Colors.amberAccent),
              ),
            const SizedBox(height: 8),
            Text(_result, textAlign: TextAlign.center),
            const SizedBox(height: 32),
            // ТЗ 4.3: на «Готово» кнопки отмены нет (отменять нечего).
            if (_stage == _Stage.done)
              FilledButton(
                onPressed: () => Navigator.of(context).pop(),
                child: const Text('К радару'),
              ),
            // При отказе — БЕЗ кнопки повторной отправки: повтор только
            // через новый challenge/сбор (заход с радара). Кнопка «Закрыть».
            if (_stage == _Stage.failed)
              TextButton(
                onPressed: () => Navigator.of(context).pop(),
                child: const Text('Закрыть'),
              ),
          ],
        ),
      ),
    );
  }

  String get _label {
    switch (_stage) {
      case _Stage.checking:  return 'Проверка устройства…';
      case _Stage.gpsWait:   return 'Ждём точный GPS-фикс…';
      case _Stage.challenge: return 'Запрос challenge…';
      case _Stage.recording: return 'Запись трассы движения…';
      case _Stage.attesting: return 'Аттестация устройства и отправка…';
      case _Stage.done:      return 'Готово';
      case _Stage.failed:    return 'Не прошло проверку';
    }
  }
}

// Общий GPS-стрим приложения (ТЗ п.5.1; полевой баг 31.12, 12:24 MSK).
//
// Проблема: в geolocator Android все подписки getPositionStream живут на
// ОДНОМ нативном EventChannel, а geolocator_platform_interface кэширует
// стрим только пока есть хотя бы один слушатель — когда последний слушатель
// уходит, onCancel сбрасывает кэш и снимает нативную подписку
// (removeLocationUpdates). Следующий getPositionStream создаёт канал заново,
// но перезапуск локационного сервиса на устройстве занимает 2–5 с: первый
// фикс не успевает за окно сбора трассы 2.5 с → gps_stale → «Нет сигнала
// GPS» на КАЖДОЙ повторной попытке (лог VPS 31.12: challenges 12:24:45, 51,
// 56, 12:25:01 — и ни одного POST /attestations; радар под экраном при этом
// показывает старый фикс ±6 м).
//
// Решение: GpsService держит ЕДИНСТВЕННУЮ нативную подписку, которую никто
// никогда не отменяет, и раздаёт фиксы всем потребителям (радар, карта,
// подписание, сборщик трассы) через broadcast-поток. Отписка потребителя
// больше не касается нативного сервиса — навигация «радар → подписание →
// повторный заход» не глушит GPS. Настройки канала фиксируются первым
// (и единственным) вызовом: high + distanceFilter 0 — то, что раньше
// «подгоняли» под кэш первого вызова на каждом экране.
import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:geolocator/geolocator.dart';

class GpsService {
  GpsService._();

  static final GpsService instance = GpsService._();

  static const LocationSettings _settings = LocationSettings(
    accuracy: LocationAccuracy.high,
    distanceFilter: 0,
  );

  StreamController<Position>? _controller;
  StreamSubscription<Position>? _sub;
  // Вечний no-op слушатель собственного broadcast-контроллера: счётчик
  // слушателей никогда не доходит до нуля, поэтому отписки потребителей
  // не триггерят переходы «последний ушёл/вернулся». Это и смысл сервиса
  // (нативная подписка переживает любые экраны), и защита от quirk
  // fake-async в тестах (pump после cancel-to-zero при живом источнике).
  StreamSubscription<Position>? _keepAlive;
  Timer? _retry;
  Position? lastPosition;
  DateTime? lastAt;

  /// Поток фиксов для потребителей. Broadcast: подписки/отписки экранов
  /// не затрагивают нативный сервис и друг друга.
  Stream<Position> get stream {
    _ensure();
    return _controller!.stream;
  }

  void _ensure() {
    if (_controller != null && !_controller!.isClosed) return;
    _controller = StreamController<Position>.broadcast(
      // Нативная подписка стартует с первым потребителем и больше не
      // останавливается: onCancel пуст — последняя отписка НЕ снимает
      // нативный сервис (в этом и был полевой баг).
      onListen: _startFeed,
      onCancel: () {},
    );
    _keepAlive = _controller!.stream.listen(
      (_) {},
      onError: (Object e) => debugPrint('[gps] keep-alive: $e'),
    );
  }

  void _startFeed() {
    if (_sub != null) return;
    _connect();
  }

  void _connect() {
    _retry?.cancel();
    _retry = null;
    try {
      _sub = Geolocator.getPositionStream(locationSettings: _settings).listen(
        (p) {
          lastPosition = p;
          lastAt = DateTime.now();
          _controller?.add(p);
        },
        onError: (Object e) {
          // Ошибка одного фикса не завершает подписку (cancelOnError false):
          // сервис остаётся подключённым, следующий фикс дойдёт. Гейт
          // свежести (stale 3 с) у потребителей — вот их защита.
          debugPrint('[gps] фикс с ошибкой: $e');
        },
        cancelOnError: false,
        onDone: () {
          // Нативный канал закрылся (крайний случай платформы, например
          // рестарт движка) — переподключаемся с паузой, потребители не
          // остаются без GPS навсегда.
          debugPrint('[gps] стрим закрылся — переподключение');
          _sub = null;
          _retry = Timer(const Duration(seconds: 1), _connect);
        },
      );
    } catch (e) {
      debugPrint('[gps] стрим не стартовал: $e');
      _retry = Timer(const Duration(seconds: 1), _connect);
    }
  }

  /// Свежесть последнего фикса (сек). null — фиксов ещё не было.
  double? get lastAgeSec {
    final at = lastAt;
    if (at == null) return null;
    return DateTime.now().difference(at).inMilliseconds / 1000.0;
  }

  /// Сброс для тестов: закрывает контроллер и отменяет нативную подписку
  /// (тесты подменяют GeolocatorPlatform перед каждым случаем). В widget-
  /// тестах вызывается В ТЕЛЕ теста до инвариантных проверок binding-а:
  /// pending-таймеры нативного потока должны быть отменены до postTest
  /// (tearDown выполняется позже проверок).
  Future<void> resetForTests() async {
    _retry?.cancel();
    _retry = null;
    await _keepAlive?.cancel();
    _keepAlive = null;
    await _sub?.cancel();
    _sub = null;
    await _controller?.close();
    _controller = null;
    lastPosition = null;
    lastAt = null;
  }
}

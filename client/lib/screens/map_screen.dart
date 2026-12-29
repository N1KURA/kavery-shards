// Экран «Карта» (запрос владельца 29.12: радар показывает направление, но
// не препятствия — «точка в депо, надо обходить» по радару не видно).
// Встроенная мини-карта на растровых тайлах OpenStreetMap (Web Mercator,
// north-up всегда — карта не вращается, надёжнее в поле): маркер игрока,
// маркер осколка, прямая между ними, расстояние по прямой. Здания/заборы/
// депо видны на самих тайлах — обходной путь выбираешь глазами.
//
// Без новых пакетов: тайлы — Image.network с tile.openstreetmap.org
// (заголовок User-Agent — правило OSM), зум автоподбором «игрок+осколок
// в кадре» либо кнопками +/−. Ошибки сети — серый тайл, карта не падает.
import 'dart:async';
import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:geolocator/geolocator.dart';

import '../models.dart';

const double _tile = 256.0;
const int _minZoom = 3;
const int _maxZoom = 19;

// Web Mercator: мировые пиксели уровня зума z (0..2^z·256).
double _worldX(double lng, int z) => ((lng + 180.0) / 360.0) * (1 << z) * _tile;

double _worldY(double lat, int z) {
  final la = lat.clamp(-85.05112878, 85.05112878).toDouble();
  final rad = la * math.pi / 180.0;
  return (1 - math.log(math.tan(rad) + 1 / math.cos(rad)) / math.pi) *
      (1 << z) *
      _tile;
}

class MapScreen extends StatefulWidget {
  final Spawn? spawn; // активный осколок; null — просто карта вокруг игрока
  // Позиция от радара (радар держит свой GPS-поток — берём её СРАЗУ,
  // без ожидания первого фикса собственного потока карты; полевой баг
  // 29.12: «Ждём GPS-фикс…» на морозе, пока радар при этом показывает
  // дистанцию).
  final Position? initialPosition;
  const MapScreen({super.key, this.spawn, this.initialPosition});

  @override
  State<MapScreen> createState() => _MapScreenState();
}

class _MapScreenState extends State<MapScreen> {
  Position? _me;
  StreamSubscription<Position>? _geo;
  int _zoom = 17; // ручной зум (кнопки +/−)
  bool _fit = true; // режим «вместить игрока и осколок в кадр»
  bool _slow = false; // фикса нет 15 с — показать подсказку и «Обновить»

  @override
  void initState() {
    super.initState();
    // СРАЗУ берём позицию радара (если была) — карта открывается мгновенно.
    _me = widget.initialPosition;
    if (_me == null) {
      // Подсказка при долгом ожидании ТОЛЬКО если стартовали без фикса.
      Timer(const Duration(seconds: 15), () {
        if (mounted && _me == null) setState(() => _slow = true);
      });
    }
    _startGeo();
  }

  @override
  void dispose() {
    _geo?.cancel();
    super.dispose();
  }

  /// Точечный запрос свежего фикса (не поток): форсирует обновление
  /// позиции, лимит 20 с — морозный холодный GPS не вешает карту навсегда.
  void _requestFresh() {
    Geolocator.getCurrentPosition(
      locationSettings: const LocationSettings(
        accuracy: LocationAccuracy.high,
        timeLimit: Duration(seconds: 20),
      ),
    )
        .then((p) {
          if (mounted) setState(() => _me = p);
        })
        .catchError((_) {/* нет фикса — остаёмся на текущем/подсказке */});
  }

  void _startGeo() {
    // Последний известный фикс — мгновенный первый кадр (поток уточнит).
    Geolocator.getLastKnownPosition().then((p) {
      if (mounted && p != null && _me == null) {
        setState(() => _me = p);
      }
    }).catchError((_) {/* нет последней позиции — ждём поток/точечный */});
    // Точечный запрос СРАЗУ: не полагаемся на первое срабатывание потока
    // (второй параллельный поток может молчать, пока радар держит свой).
    _requestFresh();
    _geo = Geolocator.getPositionStream(
      locationSettings: const LocationSettings(
          accuracy: LocationAccuracy.high, distanceFilter: 5),
    ).listen(
      (p) {
        if (mounted) setState(() => _me = p);
      },
      onError: (_) {/* карта живёт без потока: показываем последний фикс */},
    );
  }

  @override
  Widget build(BuildContext context) {
    final me = _me;
    final sp = widget.spawn;
    return Scaffold(
      appBar: AppBar(title: const Text('Карта')),
      body: SafeArea(
        child: Column(
          children: [
            Expanded(
              child: LayoutBuilder(builder: (context, box) {
                if (me == null) {
                  return Center(
                    child: Column(
                      mainAxisSize: MainAxisSize.min,
                      children: [
                        const CircularProgressIndicator(),
                        const SizedBox(height: 12),
                        Text(_slow
                            ? 'GPS-фикса нет уже 15 с — выйдите на открытое '
                                'место или нажмите «Обновить»'
                            : 'Ждём GPS-фикс…'),
                        if (_slow)
                          Padding(
                            padding: const EdgeInsets.only(top: 12),
                            child: OutlinedButton.icon(
                              onPressed: () => _requestFresh(),
                              icon: const Icon(Icons.refresh),
                              label: const Text('Обновить'),
                            ),
                          ),
                      ],
                    ),
                  );
                }
                // Зум: автоподбор «оба маркера в кадре» либо ручной.
                int zoom = _fit && sp != null
                    ? _fitZoom(box, me.latitude, me.longitude, sp.point.lat,
                        sp.point.lng)
                    : _zoom;
                if (zoom < _minZoom) zoom = _minZoom;
                if (zoom > _maxZoom) zoom = _maxZoom;
                // Центр — середина между игроком и осколком (или игрок).
                final cx = sp == null
                    ? _worldX(me.longitude, zoom)
                    : (_worldX(me.longitude, zoom) +
                            _worldX(sp.point.lng, zoom)) /
                        2;
                final cy = sp == null
                    ? _worldY(me.latitude, zoom)
                    : (_worldY(me.latitude, zoom) +
                            _worldY(sp.point.lat, zoom)) /
                        2;
                final topLeft = Offset(
                  cx - box.maxWidth / 2,
                  cy - box.maxHeight / 2,
                );
                Offset viewport(Offset world) => world - topLeft;

                final playerPx = viewport(Offset(
                    _worldX(me.longitude, zoom), _worldY(me.latitude, zoom)));
                final shardPx = sp == null
                    ? null
                    : viewport(Offset(_worldX(sp.point.lng, zoom),
                        _worldY(sp.point.lat, zoom)));

                final tilesAtZoom = 1 << zoom;
                final firstTileX = (topLeft.dx / _tile).floor();
                final firstTileY = (topLeft.dy / _tile).floor();
                final lastTileX = ((topLeft.dx + box.maxWidth) / _tile).floor();
                final lastTileY =
                    ((topLeft.dy + box.maxHeight) / _tile).floor();

                final tiles = <Widget>[];
                for (int tx = firstTileX; tx <= lastTileX; tx++) {
                  for (int ty = firstTileY; ty <= lastTileY; ty++) {
                    if (ty < 0 || ty >= tilesAtZoom) continue;
                    final wrappedX =
                        ((tx % tilesAtZoom) + tilesAtZoom) % tilesAtZoom;
                    tiles.add(Positioned(
                      left: tx * _tile - topLeft.dx,
                      top: ty * _tile - topLeft.dy,
                      width: _tile,
                      height: _tile,
                      child: Image.network(
                        'https://tile.openstreetmap.org/$zoom/$wrappedX/$ty.png',
                        fit: BoxFit.cover,
                        headers: const {
                          'User-Agent': 'KaveryShardsPilot/1.0',
                        },
                        errorBuilder: (_, __, ___) => Container(
                          color: const Color(0xFF2A2A2A),
                          alignment: Alignment.center,
                          child: const Text('нет тайла',
                              style: TextStyle(
                                  color: Colors.white24, fontSize: 10)),
                        ),
                      ),
                    ));
                  }
                }

                return ClipRect(
                  child: Stack(
                    children: [
                      ...tiles,
                      if (shardPx != null)
                        Positioned.fill(
                          child: CustomPaint(
                            painter: _RoutePainter(playerPx, shardPx),
                          ),
                        ),
                      if (shardPx != null)
                        Positioned(
                          left: shardPx.dx - 14,
                          top: shardPx.dy - 14,
                          child: const _ShardMarker(),
                        ),
                      Positioned(
                        left: playerPx.dx - 12,
                        top: playerPx.dy - 12,
                        child: const _PlayerMarker(),
                      ),
                    ],
                  ),
                );
              }),
            ),
            Padding(
              padding: const EdgeInsets.symmetric(vertical: 6),
              child: Text(
                _statusText(me, sp),
                textAlign: TextAlign.center,
                style: const TextStyle(fontSize: 14),
              ),
            ),
            Padding(
              padding: const EdgeInsets.only(bottom: 12),
              child: Row(
                mainAxisAlignment: MainAxisAlignment.center,
                children: [
                  IconButton.filledTonal(
                    tooltip: 'Вместить игрока и осколок',
                    icon: const Icon(Icons.fit_screen),
                    onPressed: () => setState(() => _fit = true),
                  ),
                  const SizedBox(width: 16),
                  IconButton.filledTonal(
                    tooltip: 'Приблизить',
                    icon: const Icon(Icons.add),
                    onPressed: () => setState(() {
                      _fit = false;
                      _zoom = _zoom + 1 > _maxZoom ? _maxZoom : _zoom + 1;
                    }),
                  ),
                  const SizedBox(width: 8),
                  IconButton.filledTonal(
                    tooltip: 'Отдалить',
                    icon: const Icon(Icons.remove),
                    onPressed: () => setState(() {
                      _fit = false;
                      _zoom = _zoom - 1 < _minZoom ? _minZoom : _zoom - 1;
                    }),
                  ),
                ],
              ),
            ),
          ],
        ),
      ),
    );
  }

  String _statusText(Position? me, Spawn? sp) {
    if (me == null) return 'Ждём GPS-фикс…';
    if (sp == null) {
      return 'Осколка нет — вы в центре карты (±${me.accuracy.toStringAsFixed(0)} м)';
    }
    final d = Geolocator.distanceBetween(
        me.latitude, me.longitude, sp.point.lat, sp.point.lng);
    return 'Осколок в ${d.toStringAsFixed(0)} м по прямой '
        '(±${me.accuracy.toStringAsFixed(0)} м). Здания видны на карте — '
        'выбирай обход';
  }

  /// Максимальный зум, при котором игрок и осколок помещаются в кадр
  /// с запасом под маркеры, статус-строку и кнопки.
  int _fitZoom(BoxConstraints box, double meLat, double meLng, double spLat,
      double spLng) {
    for (int z = _maxZoom - 1; z >= _minZoom; z--) {
      final dx = (_worldX(meLng, z) - _worldX(spLng, z)).abs();
      final dy = (_worldY(meLat, z) - _worldY(spLat, z)).abs();
      if (dx <= box.maxWidth - 120 && dy <= box.maxHeight - 160) return z;
    }
    return _minZoom;
  }
}

/// Прямая игрок → осколок. Маршрут с обходом строит картовое приложение
/// телефона (карта Shards показывает геометрию «куда идти» и препятствия
/// на самих тайлах OSM).
class _RoutePainter extends CustomPainter {
  final Offset from;
  final Offset to;
  _RoutePainter(this.from, this.to);

  @override
  void paint(Canvas canvas, Size size) {
    final p = Paint()
      ..color = Colors.cyanAccent.withOpacity(0.7)
      ..strokeWidth = 3
      ..style = PaintingStyle.stroke;
    canvas.drawLine(from, to, p);
  }

  @override
  bool shouldRepaint(covariant _RoutePainter old) =>
      old.from != from || old.to != to;
}

class _PlayerMarker extends StatelessWidget {
  const _PlayerMarker();
  @override
  Widget build(BuildContext context) => Container(
        width: 24,
        height: 24,
        decoration: BoxDecoration(
          shape: BoxShape.circle,
          color: Colors.white.withOpacity(0.9),
          border: Border.all(color: Colors.blueAccent, width: 3),
        ),
      );
}

class _ShardMarker extends StatelessWidget {
  const _ShardMarker();
  @override
  Widget build(BuildContext context) => Container(
        width: 28,
        height: 28,
        decoration: const BoxDecoration(
          shape: BoxShape.circle,
          color: Colors.cyanAccent,
        ),
        child: const Icon(Icons.auto_awesome, size: 18, color: Colors.black87),
      );
}

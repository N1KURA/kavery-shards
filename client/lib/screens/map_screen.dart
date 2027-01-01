// Экран «Карта» v2 (запрос владельца 29.12: «карта не работает — чисто
// голубой фон; прикрутите настоящую карту, чтоб радар был сверху, и маршрут»).
//
// ПЕРЕСМОТР ПОДХОДА: раньше был самописный тайл-вьюер (Image.network по
// tile.openstreetmap.org без жестов/кэша/поворота) — в поле он часто
// показывал пустой фон, из-за чего выглядел сломанным. Теперь НАСТОЯЩАЯ
// интерактивная карта на flutter_map (чистый Dart, без NDK/jni — ограничение
// сборки ТЗ сохраняется):
//
//   • база — тайлы FOSSGIS-зеркала OpenStreetMap (tile.openstreetmap.de,
//     без API-ключей, дома/дороги/подписи до z19). Полевой случай 30.12:
//     CARTO basemaps закрыли без-ключевой доступ — вместо карты тайл с
//     водяным знаком «API KEY REQUIRED» (проверять нужно СОДЕРЖИМОЕ тайла,
//     не только HTTP 200!). ESRI Street — «Map data not yet available»,
//     ESRI Dark Gray — нет покрытия z17+; OSM-зеркало проверено тайлами
//     и сеткой 2×2 у точки пилота. Тёмная тема — штатный darkModeTileBuilder
//     flutter_map (инверсия+hue) поверх тех же тайлов + кнопка-переключатель
//     «тёмная/светлая» (светлая — максимальная читаемость домов/дорог);
//   • ВРАЩЕНИЕ ПО КОМПАСУ как на радаре (запрос владельца 30.12): компас
//     достоверен → head-up («куда смотрю — туда вверх»), карта плавно
//     доворачивается за курсом; компас недоступен → north-up + подсказка
//     (та же логика RadarGeometry.modeFor, что у радара);
//   • БЕЛАЯ СТРЕЛКА «ВПЕРЁД» обязательна (запрос владельца): в head-up
//     всегда вверх экрана; в north-up повёрнута по курсу телефона;
//   • слои радара сверху: ты (точка + круг точности), осколок (пульсирующий
//     маркер + кольцо зоны подписания 30 м), дистанция по прямой;
//   • МАРШРУТ: пешеходный маршрут через публичный OSM-роутер FOSSGIS
//     (routed-foot, OSRM) — полилиния «как дойти», время и расстояние;
//     нет ответа — пунктирная прямая как раньше (карта не падает);
//   • кнопки: вместить игрока+осколок, центрировать на себе, зум ±,
//     вкл/выкл вращение по компасу, тёмные/светлые тайлы, обновить маршрут;
//   • карта открывается МГНОВЕННО — позиция берётся от радара
//     (initialPosition, фикс 09514cf), дополнительно точечный
//     getCurrentPosition с таймаутом форсирует свежий фикс.
import 'dart:async';
import 'dart:convert';
import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:flutter_map/flutter_map.dart';
import 'package:geolocator/geolocator.dart';
import 'package:http/http.dart' as http;
import 'package:latlong2/latlong.dart'; // LatLng — flutter_map его не реэкспортирует

import '../models.dart';
import '../services/compass_service.dart';
import '../services/gps_service.dart';
import '../services/radar_geometry.dart';

const double _tile = 256.0;
const int _minZoom = 3;
const int _maxZoom = 19;

// Порог доворота карты: меньше 1.5° за тик не доворачиваем (не дрожим).
const double _rotateDeadZoneDeg = 1.5;
// Радиус зоны подписания вокруг осколка (ТЗ 4.1: <30 м).
const double _signZoneM = 30.0;
// Маршрут перестраиваем, если игрок ушёл от точки старта маршрута дальше:
const double _routeRefreshDistM = 40.0;

// Пешеходный роутер FOSSGIS (OSRM, routed-foot) — публичный, без ключей,
// покрытие вся планета (проверено на координатах пилота 29.12).
const String _routeUrlBase =
    'https://routing.openstreetmap.de/routed-foot/route/v1/foot';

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

class _MapScreenState extends State<MapScreen>
    with WidgetsBindingObserver, SingleTickerProviderStateMixin {
  Position? _me;
  StreamSubscription<Position>? _geo;
  final MapController _map = MapController();
  int _zoom = 17; // ручной зум (кнопки +/−)
  bool _fit = true; // режим «вместить игрока и осколок в кадр»
  bool _slow = false; // фикса нет 15 с — показать подсказку и «Обновить»

  // ── Вращение по компасу (как на радаре) ──
  CompassReading? _compass;
  int _rotation = 0; // Surface rotation 0..3 (portrait/landscape)
  bool _rotateFollow = true; // карта доворачивается за курсом (head-up)
  // Тёмные тайлы (darkModeTileBuilder — инверсия+hue поверх OSM). По
  // умолчанию ВКЛ: полевые сессии вечерние, OLED-экран. Кнопка-слои
  // переключает на светлую OSM — максимальная читаемость домов/дорог.
  bool _darkTiles = true;
  double _appliedRotation = 0; // что сейчас применено к карте
  StreamSubscription<CompassReading>? _compassSub;

  // ── Пешеходный маршрут (OSRM routed-foot) ──
  final http.Client _routeHttp = http.Client();
  List<LatLng>? _route; // геометрия маршрута (пешеходная полилиния)
  double? _routeDistM;
  double? _routeDurS;
  bool _routeLoading = false;
  bool _routeFailed = false;
  LatLng? _routeOrigin; // от какой точки игрока строился маршрут
  Spawn? _routeSpawn; // для какого осколка строился

  // ── Пульс осколка ──
  late final AnimationController _pulse = AnimationController(
    vsync: this,
    duration: const Duration(milliseconds: 1400),
  )..repeat();

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addObserver(this);
    _me = widget.initialPosition;
    if (_me == null) {
      // Подсказка при долгом ожидании ТОЛЬКО если стартовали без фикса.
      Timer(const Duration(seconds: 15), () {
        if (mounted && _me == null) setState(() => _slow = true);
      });
    }
    _updateRotation();
    _startGeo();
    _startCompass();
    // Маршрут строим сразу при открытии (если есть позиция и осколок),
    // не дожидаясь следующего GPS-фикса.
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (mounted) _maybeReloadRoute();
    });
  }

  @override
  void dispose() {
    WidgetsBinding.instance.removeObserver(this);
    _geo?.cancel();
    _compassSub?.cancel();
    _pulse.dispose();
    _routeHttp.close();
    super.dispose();
  }

  @override
  void didChangeMetrics() {
    _updateRotation();
  }

  Future<void> _updateRotation() async {
    final r = await CompassService.instance.displayRotation();
    if (mounted && r != _rotation) {
      setState(() => _rotation = r);
    }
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
    // Точечный запрос СРАЗУ: не полагаемся на первое срабатывание потока.
    _requestFresh();
    // Общий стрим приложения (services/gps_service.dart, полевой баг 31.12):
    // карта больше не заводит собственную подписку geolocator — отписка при
    // dispose не снимает нативный сервис, подписание под картой продолжает
    // получать фиксы.
    _geo = GpsService.instance.stream.listen(
      (p) {
        if (mounted) {
          setState(() => _me = p);
          _maybeReloadRoute();
        }
      },
      onError: (_) {/* карта живёт без потока: показываем последний фикс */},
    );
  }

  void _startCompass() {
    // Компас ведёт РАДАР (синглтон живёт всё приложение) — карта только
    // слушает общий broadcast-поток.
    _compassSub = CompassService.instance.azimuthStream.listen((r) {
      if (!mounted) return;
      _compass = r;
      _followHeading();
      setState(() {}); // стрелка/режим могли измениться
    });
    final last = CompassService.instance.lastReading;
    if (last != null) {
      _compass = last;
      _followHeading();
    }
  }

  /// Доворот карты за курсом (head-up, как радар): экран «вперёд» =
  /// RadarGeometry.forwardDeg (учёт поворота дисплея).
  /// Знак: flutter_map рисует контент Transform.rotate(+rotationRad),
  /// положительный угол = ПО ЧАСОВОЙ на экране (MobileLayerTransformer).
  /// Направление bearing B при повороте R появляется на экранном угле
  /// B + R → чтобы курс H был «вверх» (0°), нужно R = −H.
  void _followHeading() {
    if (!_rotateFollow) return;
    final r = _compass;
    if (r == null || !r.ok) {
      // Компас недостоверен — fallback north-up (как на радаре): вернуть
      // север наверх, если карта была повёрнута.
      if (_appliedRotation != 0) {
        _appliedRotation = 0;
        try {
          _map.rotate(0);
        } catch (_) {/* карта ещё не смонтирована */}
      }
      return;
    }
    final heading = RadarGeometry.forwardDeg(r, _rotation);
    final delta = CompassService.angularDelta(_appliedRotation, heading).abs();
    if (delta < _rotateDeadZoneDeg) return;
    _appliedRotation = heading;
    try {
      _map.rotate((-heading) % 360.0);
    } catch (_) {/* карта ещё не смонтирована — применится при следующем тике */}
  }

  // ── Маршрут ──

  void _maybeReloadRoute() {
    final sp = widget.spawn;
    final me = _me;
    if (sp == null || me == null) return;
    // Уже есть маршрут для этого осколка и близкого старта — не перезапрашиваем.
    if (_routeSpawn?.id == sp.id &&
        _routeOrigin != null &&
        Geolocator.distanceBetween(me.latitude, me.longitude,
                _routeOrigin!.latitude, _routeOrigin!.longitude) <
            _routeRefreshDistM) {
      return;
    }
    _loadRoute();
  }

  Future<void> _loadRoute() async {
    final sp = widget.spawn;
    final me = _me;
    if (sp == null || me == null || _routeLoading) return;
    setState(() {
      _routeLoading = true;
      _routeFailed = false;
      _routeSpawn = sp;
      _routeOrigin = LatLng(me.latitude, me.longitude);
    });
    try {
      final url = Uri.parse(
        '$_routeUrlBase/${me.longitude},${me.latitude};'
        '${sp.point.lng},${sp.point.lat}'
        '?overview=full&geometries=geojson',
      );
      final resp =
          await _routeHttp.get(url).timeout(const Duration(seconds: 10));
      if (resp.statusCode != 200) {
        throw http.ClientException('HTTP ${resp.statusCode}');
      }
      final data = jsonDecode(resp.body) as Map<String, dynamic>;
      final routes = data['routes'] as List?;
      if (routes == null || routes.isEmpty) {
        throw StateError('нет маршрута');
      }
      final route0 = routes.first as Map<String, dynamic>;
      final geo = route0['geometry'] as Map<String, dynamic>;
      final coords = (geo['coordinates'] as List)
          .map((c) => LatLng((c as List)[1] as double, c[0] as double))
          .toList();
      if (!mounted) return;
      setState(() {
        _route = coords;
        _routeDistM = (route0['distance'] as num).toDouble();
        _routeDurS = (route0['duration'] as num).toDouble();
        _routeLoading = false;
        _routeFailed = false;
      });
    } catch (_) {
      if (!mounted) return;
      // Нет ответа роутера — показываем пунктирную прямую (карта не падает).
      setState(() {
        _route = null;
        _routeLoading = false;
        _routeFailed = true;
      });
    }
  }

  @override
  Widget build(BuildContext context) {
    final me = _me;
    final sp = widget.spawn;
    final compassOk = _compass != null && _compass!.ok;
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
                final meLL = LatLng(me.latitude, me.longitude);
                final spLL =
                    sp == null ? null : LatLng(sp.point.lat, sp.point.lng);
                // Автоподбор зума «оба маркера в кадре» при первом открытии.
                final fitZoom = _fit && spLL != null
                    ? _fitZoom(box, me.latitude, me.longitude, spLL.latitude,
                            spLL.longitude)
                        .toDouble()
                    : _zoom.toDouble();
                // Промоушен в замыкания не переносится — локальная копия.
                final meFix = me;
                _fitOnce(box, meLL, spLL, fitZoom);

                return Stack(
                  children: [
                    FlutterMap(
                      mapController: _map,
                      options: MapOptions(
                        initialCenter: _fit && spLL != null
                            ? _mid(meLL, spLL)
                            : meLL,
                        initialZoom: fitZoom.clamp(_minZoom, _maxZoom).toDouble(),
                        minZoom: _minZoom.toDouble(),
                        maxZoom: _maxZoom.toDouble(),
                        interactionOptions: const InteractionOptions(
                          flags: InteractiveFlag.all,
                        ),
                        onMapEvent: (e) {
                          // Собственные move/rotate контроллера не считаем
                          // жестом пользователя (не сбрасываем fit).
                          if (e.source == MapEventSource.mapController) return;
                          if (mounted) {
                            _zoom = e.camera.zoom.round().clamp(_minZoom, _maxZoom);
                            if (_fit) setState(() => _fit = false);
                          }
                        },
                      ),
                      children: [
                        TileLayer(
                          // FOSSGIS-зеркало OSM: без ключей, дома/дороги до
                          // z19 (CARTO с 2026 требует API-ключ — полевой
                          // скрин 30.12 «API KEY REQUIRED» вместо тайлов).
                          urlTemplate:
                              'https://tile.openstreetmap.de/{z}/{x}/{y}.png',
                          userAgentPackageName: 'app.kavery.shards.kavery_shards',
                          tileBuilder: _darkTiles ? darkModeTileBuilder : null,
                        ),
                        // Слои радара: точность игрока + зона подписания 30 м.
                        CircleLayer(circles: [
                          CircleMarker(
                            point: meLL,
                            radius: math.max<double>(me.accuracy, 5.0),
                            useRadiusInMeter: true, // радиус в МЕТРАХ, не пикселях
                            color: Colors.cyanAccent.withOpacity(0.10),
                            borderStrokeWidth: 1.5,
                            borderColor: Colors.cyanAccent.withOpacity(0.35),
                          ),
                          if (spLL != null)
                            CircleMarker(
                              point: spLL,
                              radius: _signZoneM,
                              useRadiusInMeter: true,
                              color: Colors.amberAccent.withOpacity(0.10),
                              borderStrokeWidth: 1.5,
                              borderColor: Colors.amberAccent.withOpacity(0.6),
                            ),
                        ]),
                        // Маршрут: обводка + линия (или пунктирная прямая).
                        PolylineLayer(polylines: [
                          if (spLL != null && _route != null) ...[
                            Polyline(
                              points: _route!,
                              strokeWidth: 6,
                              color: Colors.black.withOpacity(0.55),
                            ),
                            Polyline(
                              points: _route!,
                              strokeWidth: 3.5,
                              color: Colors.cyanAccent.withOpacity(0.9),
                            ),
                          ],
                          if (spLL != null && _route == null && _routeFailed)
                            Polyline(
                              points: [meLL, spLL],
                              strokeWidth: 3,
                              color: Colors.cyanAccent.withOpacity(0.6),
                              pattern: StrokePattern.dashed(
                                segments: const [6.0, 6.0],
                              ),
                            ),
                        ]),
                        MarkerLayer(markers: [
                          if (spLL != null)
                            Marker(
                              point: spLL,
                              width: 40,
                              height: 44,
                              alignment: Alignment.topCenter,
                              child: AnimatedBuilder(
                                animation: _pulse,
                                builder: (context, _) => Transform.scale(
                                  scale:
                                      1.0 + 0.22 * (1.0 - _pulse.value),
                                  child: Container(
                                    width: 34,
                                    height: 34,
                                    decoration: BoxDecoration(
                                      shape: BoxShape.circle,
                                      color: Colors.cyanAccent,
                                      boxShadow: [
                                        BoxShadow(
                                          color: Colors.cyanAccent
                                              .withOpacity(0.45),
                                          blurRadius: 14,
                                          spreadRadius: 2,
                                        ),
                                      ],
                                    ),
                                    child: const Icon(Icons.auto_awesome,
                                        size: 20, color: Colors.black87),
                                  ),
                                ),
                              ),
                            ),
                          Marker(
                            point: meLL,
                            width: 26,
                            height: 40,
                            alignment: Alignment.center,
                            child: _PlayerMarker(
                              headingDeg: RadarGeometry.forwardDeg(
                                  _compass ?? _lastCompassSafe(), _rotation),
                            ),
                          ),
                        ]),
                      ],
                    ),
                    // Атрибуция источников (правило OSM/FOSSGIS).
                    Positioned(
                      right: 8,
                      bottom: 6,
                      child: Container(
                        padding: const EdgeInsets.symmetric(
                            horizontal: 6, vertical: 2),
                        color: Colors.black.withOpacity(0.45),
                        child: const Text(
                          '© OpenStreetMap contributors (FOSSGIS) · маршрут OSRM',
                          style: TextStyle(
                              color: Colors.white54, fontSize: 9),
                        ),
                      ),
                    ),
                    if (!compassOk)
                      Positioned(
                        left: 8,
                        top: 8,
                        child: Container(
                          padding: const EdgeInsets.symmetric(
                              horizontal: 8, vertical: 4),
                          decoration: BoxDecoration(
                            color: Colors.black.withOpacity(0.5),
                            borderRadius: BorderRadius.circular(8),
                          ),
                          child: const Text(
                            'Компас недоступен — карта north-up (север сверху)',
                            style: TextStyle(
                                color: Colors.amberAccent, fontSize: 11),
                          ),
                        ),
                      ),
                  ],
                );
              }),
            ),
            Padding(
              padding: const EdgeInsets.symmetric(vertical: 4),
              child: Text(
                _statusText(me, sp),
                textAlign: TextAlign.center,
                style: const TextStyle(fontSize: 14),
              ),
            ),
            if (sp != null)
              Padding(
                padding: const EdgeInsets.only(bottom: 2),
                child: Text(
                  _routeChip(),
                  textAlign: TextAlign.center,
                  style: const TextStyle(
                      color: Colors.cyanAccent, fontSize: 13),
                ),
              ),
            Padding(
              padding: const EdgeInsets.only(bottom: 10),
              child: Wrap(
                alignment: WrapAlignment.center,
                spacing: 10,
                children: [
                  IconButton.filledTonal(
                    tooltip: 'Вместить игрока и осколок',
                    icon: const Icon(Icons.fit_screen),
                    onPressed: sp != null ? () => setState(() => _fit = true) : null,
                  ),
                  IconButton.filledTonal(
                    tooltip: 'Центрировать на мне',
                    icon: const Icon(Icons.my_location),
                    onPressed: me != null ? () => _centerOnMe(me) : null,
                  ),
                  IconButton.filledTonal(
                    tooltip: 'Приблизить',
                    icon: const Icon(Icons.add),
                    onPressed: () => setState(() {
                      _fit = false;
                      _zoom = math.min(_zoom + 1, _maxZoom);
                      _map.move(_map.camera.center, _zoom.toDouble());
                    }),
                  ),
                  IconButton.filledTonal(
                    tooltip: 'Отдалить',
                    icon: const Icon(Icons.remove),
                    onPressed: () => setState(() {
                      _fit = false;
                      _zoom = math.max(_zoom - 1, _minZoom);
                      _map.move(_map.camera.center, _zoom.toDouble());
                    }),
                  ),
                  IconButton.filledTonal(
                    tooltip: _rotateFollow
                        ? 'Вращение по компасу: ВКЛ'
                        : 'Вращение по компасу: ВЫКЛ (north-up)',
                    icon: Icon(_rotateFollow
                        ? Icons.explore
                        : Icons.explore_off),
                    onPressed: () => setState(() {
                      _rotateFollow = !_rotateFollow;
                      if (!_rotateFollow) {
                        _appliedRotation = 0;
                        _map.rotate(0);
                      } else {
                        _followHeading();
                      }
                    }),
                  ),
                  // Тёмные/светлые тайлы (запрос владельца 30.12: «чтоб дома
                  // и дороги видно было» — на светлой OSM читаемость
                  // максимальная, тёмная по умолчанию для вечера/OLED).
                  IconButton.filledTonal(
                    tooltip: _darkTiles
                        ? 'Тайлы: тёмные — переключить на светлые'
                        : 'Тайлы: светлые — переключить на тёмные',
                    icon: Icon(_darkTiles
                        ? Icons.dark_mode
                        : Icons.light_mode),
                    onPressed: () =>
                        setState(() => _darkTiles = !_darkTiles),
                  ),
                  if (sp != null)
                    IconButton.filledTonal(
                      tooltip: 'Обновить маршрут',
                      icon: _routeLoading
                          ? const SizedBox(
                              width: 18,
                              height: 18,
                              child: CircularProgressIndicator(strokeWidth: 2))
                          : const Icon(Icons.alt_route),
                      onPressed:
                          _routeLoading ? null : () => _loadRoute(),
                    ),
                ],
              ),
            ),
          ],
        ),
      ),
    );
  }

  /// Компас мог ещё не прийти — безопасная «пустая» точка отсчёта.
  CompassReading _lastCompassSafe() =>
      _compass ?? const CompassReading(azimuthTopDeg: 0, azimuthRightDeg: 90, ok: false);

  void _fitOnce(BoxConstraints box, LatLng meLL, LatLng? spLL, double fitZoom) {
    // Один доворот «оба в кадре» при появлении/смене осколка.
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted) return;
      try {
        if (_fit && spLL != null) {
          _map.move(
              _mid(meLL, spLL), fitZoom.clamp(_minZoom, _maxZoom).toDouble());
        } else if (_fit && spLL == null) {
          _map.move(meLL, _zoom.toDouble());
        }
      } catch (_) {/* карта не готова — следующий кадр */}
    });
  }

  void _centerOnMe(Position me) {
    setState(() => _fit = false);
    try {
      _map.move(LatLng(me.latitude, me.longitude), _zoom.toDouble());
    } catch (_) {/* не смонтирована — игнор */}
  }

  LatLng _mid(LatLng a, LatLng b) =>
      LatLng((a.latitude + b.latitude) / 2, (a.longitude + b.longitude) / 2);

  String _statusText(Position? me, Spawn? sp) {
    if (me == null) return 'Ждём GPS-фикс…';
    if (sp == null) {
      return 'Осколка нет — вы в центре карты (±${me.accuracy.toStringAsFixed(0)} м)';
    }
    final d = Geolocator.distanceBetween(
        me.latitude, me.longitude, sp.point.lat, sp.point.lng);
    return 'Осколок в ${d.toStringAsFixed(0)} м по прямой '
        '(±${me.accuracy.toStringAsFixed(0)} м). Зона подписания — 30 м';
  }

  String _routeChip() {
    if (_routeLoading) return 'Строим пешеходный маршрут…';
    if (_route != null && _routeDistM != null && _routeDurS != null) {
      final mins = (_routeDurS! / 60).round();
      return 'Пешком: ${_routeDistM!.toStringAsFixed(0)} м · ~$mins мин '
          '(по прямой ${_directM()?.toStringAsFixed(0) ?? "—"} м)';
    }
    if (_routeFailed) return 'Маршрут недоступен — показываю прямую (пунктир)';
    return '';
  }

  double? _directM() {
    final me = _me;
    final sp = widget.spawn;
    if (me == null || sp == null) return null;
    return Geolocator.distanceBetween(
        me.latitude, me.longitude, sp.point.lat, sp.point.lng);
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

/// Игрок: точка + БЕЛАЯ СТРЕЛКА «вперёд» (запрос владельца 30.12).
/// Стрелка докручивается на +heading В КОНТЕНТ-ПРОСТРАНСТВЕ (маркеры
/// вращаются вместе с картой — MobileLayerTransformer):
///   head-up (карта повёрнута на −heading): курс H оказывается на
///     экранном угле H − H = 0 — стрелка ВСЕГДА вверх экрана;
///   north-up (карта не повёрнута): стрелка показывает курс телефона.
class _PlayerMarker extends StatelessWidget {
  final double headingDeg; // курс телефона (forwardDeg, учёт поворота экрана)
  const _PlayerMarker({required this.headingDeg});

  @override
  Widget build(BuildContext context) {
    return Transform.rotate(
      angle: headingDeg * math.pi / 180.0,
      child: Column(
        mainAxisSize: MainAxisSize.min,
        children: [
          CustomPaint(
            size: const Size(18, 20),
            painter: _ArrowPainter(),
          ),
          Container(
            width: 16,
            height: 16,
            decoration: BoxDecoration(
              shape: BoxShape.circle,
              color: Colors.white.withOpacity(0.95),
              border: Border.all(color: Colors.blueAccent, width: 2.5),
            ),
          ),
        ],
      ),
    );
  }
}

/// Белая стрелка «вперёд» (та же, что на радаре).
class _ArrowPainter extends CustomPainter {
  @override
  void paint(Canvas canvas, Size size) {
    final paint = Paint()
      ..color = Colors.white
      ..strokeWidth = 3
      ..strokeCap = StrokeCap.round
      ..style = PaintingStyle.stroke;
    final tip = Offset(size.width / 2, 1);
    final base = Offset(size.width / 2, size.height - 2);
    canvas.drawLine(base, tip, paint);
    canvas.drawLine(tip, tip + const Offset(-6, 8), paint);
    canvas.drawLine(tip, tip + const Offset(6, 8), paint);
  }

  @override
  bool shouldRepaint(covariant _ArrowPainter oldDelegate) => false;
}

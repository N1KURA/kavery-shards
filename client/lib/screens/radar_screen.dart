// Радар MVP-1 (ТЗ 4.1 + ТЗ «Радар — один режим»): круг, точки-осколки,
// стрелка компаса, дистанция, «тепло/холодно», TTL, кнопка «Подписать» (<30 м).
// Сам радар без карты (ТЗ 4.3); карта — ОТДЕЛЬНЫЙ экран MapScreen (кнопка
// «Карта» в AppBar; запрос владельца 29.12: обходить депо/заборы по радару
// не видно — на карте OSM здания видны, путь выбирается глазами).
//
// РЕЖИМ ОДИН (без смешивания — иначе двойной поворот):
//   head-up  — компас достоверен: верх экрана = куда смотрит телефон;
//              белая стрелка «вперёд» ВСЕГДА вверх; точка осколка
//              = bearing − heading; линия на цель коллинеарна точке;
//   north-up — компас недоступен/неточен (fallback, ТЗ): север сверху,
//              точка неподвижна по bearing, белая линия = курс телефона;
//              без компаса линия курса не рисуется — только точка.
// Bearing — геодезический от текущих GPS до осколка, 0..360
// (RadarGeometry.bearingDeg). Размеры/углы считаются от актуальных
// MediaQuery/ориентации (LayoutBuilder + Surface rotation через
// WidgetsBindingObserver и MethodChannel kavery/display).
//
// Финальный список п.1, п.5: радар открывается сразу (онбординг не
// блокирует); запросы НЕ отправляются, пока не получена сессия (register);
// статус сессии/ошибки показывается текстом, при ошибке — кнопка «Повторить».
//
// Правка «онбординг не блокирует скан»: разрешение на геолокацию
// запрашивается СРАЗУ при старте приложения (радар — первый экран),
// не дожидаясь онбординга; как только разрешение выдано — стартует
// геопоток и обычный цикл сканирования (nearby → scan).
import 'dart:async';
import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:geolocator/geolocator.dart';
import 'package:provider/provider.dart';

import '../main.dart';
import '../services/api_client.dart';
import '../services/compass_service.dart';
import '../services/device_attestation.dart';
import '../services/radar_geometry.dart';
import '../models.dart';
import 'map_screen.dart';
import 'onboarding_screen.dart';
import 'profile_screen.dart';
import 'signing_screen.dart';

enum SessionPhase { waiting, ok, error }

class RadarScreen extends StatefulWidget {
  const RadarScreen({super.key});

  @override
  State<RadarScreen> createState() => _RadarScreenState();
}

class _RadarScreenState extends State<RadarScreen> with WidgetsBindingObserver {
  Position? _me;
  Spawn? _spawn; // активный осколок от /spawns/scan + /nearby
  double? _distance; // МЕДИАНА последних дистанций (анти-дребезг GPS)
  double? _bearing; // геодезический азимут на осколок, 0..360
  final List<double> _distHist = <double>[]; // сырые дистанции (окно 5 фиксов)
  CompassReading? _compass;
  int _rotation = 0; // Surface rotation 0..3 (portrait/landscape)
  Timer? _tick;
  StreamSubscription<Position>? _geo;
  SessionPhase _phase = SessionPhase.waiting;
  String _error = '';
  LocationPermission? _permission;
  // Single-flight _refresh: геопоток дёргает обновление на каждом фиксе —
  // без защиты параллельные refresh давали дубли «challenge+scan» и 409
  // spawn_already_active (полевой лог 29.12).
  bool _refreshing = false;
  // Пауза до нового скана (429 spawn_cooldown/scan_rate_limit с
  // retry_after_sec): честный обратный отсчёт вместо красной ошибки.
  DateTime? _cooldownUntil;
  // Информационный статус-гейт («ждём точный GPS…», «cooldown…») — не ошибка:
  // красным показываем только реальный сбой (полевой скрин 29.12: TTL 0 +
  // сырая ошибка 422 gps_inaccurate рядом с живым осколком сбивали с толку).
  String? _gate;

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addObserver(this);
    CompassService.instance.start();
    _updateRotation();
    _ensurePermissionsAndGeo(); // разрешение сразу — онбординг не блокирует скан
    _connectSession();
    // Тик TTL запускается только при появлении осколка (_ensureTick) —
    // без осколка таймер не нужен (и не висит в тестах).
  }

  @override
  void didChangeAppLifecycleState(AppLifecycleState state) {
    // Возврат в приложение (например, после диалога разрешения из
    // онбординга или из настроек ОС): если геопоток ещё не запущен —
    // проверяем разрешение снова и стартуем скан.
    if (state == AppLifecycleState.resumed && _geo == null) {
      _ensurePermissionsAndGeo();
    }
  }

  @override
  void didChangeMetrics() {
    // Поворот экрана (portrait/landscape): пересчитать «вперёд экрана».
    _updateRotation();
  }

  @override
  void dispose() {
    WidgetsBinding.instance.removeObserver(this);
    CompassService.instance.stop();
    _geo?.cancel();
    _tick?.cancel();
    super.dispose();
  }

  Future<void> _updateRotation() async {
    final r = await CompassService.instance.displayRotation();
    if (mounted && r != _rotation) {
      setState(() => _rotation = r);
    }
  }

  /// Периодический тик: обратный отсчёт TTL осколка и cooldown скана.
  void _ensureTick() {
    final need = _spawn != null || _cooldownUntil != null;
    if (need && _tick == null) {
      _tick = Timer.periodic(const Duration(seconds: 1), (_) => _onTick());
    } else if (!need && _tick != null) {
      _tick?.cancel();
      _tick = null;
    }
  }

  /// Секундный тик. Полевой баг 29.12 («TTL: 0 с» зомби): при истечении
  /// осколка раньше сбрасывали только по ответу nearby — теперь сброс
  /// мгновенный, тут же ищем новый (cooldown покажет честный отсчёт).
  void _onTick() {
    if (!mounted) return;
    final sp = _spawn;
    if (sp != null && sp.ttlSeconds <= 0) {
      _spawn = null;
      _distance = null;
      _bearing = null;
      _distHist.clear();
      _recalcTarget();
      setState(() {});
      _refresh();
      _ensureTick();
      return;
    }
    // Cooldown истёк — скан сразу, не ждём следующий GPS-фикс.
    if (_spawn == null &&
        _cooldownUntil != null &&
        !DateTime.now().isBefore(_cooldownUntil!)) {
      _cooldownUntil = null;
      setState(() {});
      _refresh();
      _ensureTick();
      return;
    }
    setState(() {});
  }

  /// Геопоток: ошибки (нет разрешения/плагина) не роняют радар.
  ///
  /// distanceFilter 0 — не «лишние» фиксы, а РАЗБЛОКИРОВКА всего приложения:
  /// geolocator_platform_interface кэширует позиционный стрим и на ЛЮБОЙ
  /// последующий getPositionStream отдаёт тот же broadcast-стрим с
  /// настройками ПЕРВОГО вызова (радар стартует первым — этот вызов и
  /// закрепляет фильтр нативно). С filter 5 события приходили только при
  /// перемещении ≥5 м: стоящий/крадущийся у осколка игрок не получал ни
  /// одного фикса за окно сбора → gps_stale → «Нет сигнала GPS» на
  /// «Подписании» (полевой лог 30.12, 17:38–17:39), и карта молчала на
  /// месте (её старый комментарий «второй параллельный поток может
  /// молчать» — то же следствие). С 0 все экраны получают ~1 Гц.
  void _startGeo() {
    _geo?.cancel();
    _geo = Geolocator.getPositionStream(
      locationSettings: const LocationSettings(
          accuracy: LocationAccuracy.high, distanceFilter: 0),
    ).listen(
      (p) {
        _me = p;
        _recalcTarget();
        _refresh();
        setState(() {});
      },
      onError: (_) {/* радар живёт без GPS: ждём следующий фикс */},
    );
  }

  /// Разрешение на геолокацию запрашивается СРАЗУ при старте приложения,
  /// даже если слайды онбординга ещё не пролистаны (онбординг не блокирует
  /// скан): только после выдачи разрешения стартует геопоток и скан.
  Future<void> _ensurePermissionsAndGeo() async {
    var perm = await Geolocator.checkPermission();
    if (perm == LocationPermission.denied ||
        perm == LocationPermission.unableToDetermine) {
      perm = await Geolocator.requestPermission();
    }
    if (!mounted) return;
    setState(() => _permission = perm);
    if (perm == LocationPermission.whileInUse ||
        perm == LocationPermission.always) {
      _startGeo();
    }
  }

  /// Сессия: повторная регистрация device_id безопасна (сервер вернёт
  /// того же игрока). До получения токена радар запросов не шлёт.
  Future<void> _connectSession() async {
    setState(() => _phase = SessionPhase.waiting);
    final session = context.read<Session>();
    try {
      await session.attachIfNeeded();
      if (!mounted) return;
      setState(() {
        _phase = SessionPhase.ok;
        _error = '';
      });
      _refresh();
    } catch (e) {
      if (!mounted) return;
      setState(() {
        _phase = SessionPhase.error;
        _error = friendlyError(e);
      });
    }
  }

  Future<void> _refresh() async {
    // Single-flight: не даём двум refresh выполняться параллельно
    // (дубли scan/challenge и 409 в полевом логе 29.12).
    if (_refreshing) return;
    _refreshing = true;
    try {
      await _refreshNow();
    } finally {
      _refreshing = false;
    }
  }

  Future<void> _refreshNow() async {
    final me = _me;
    if (me == null) return;
    final session = context.read<Session>();
    // Гейт: радар не шлёт запросов без токена. Если сессии нет — пробуем
    // авторегистрацию/восстановление (single-flight; сервер мог вернуться).
    if (!session.hasToken) {
      try {
        await session.attachIfNeeded();
      } catch (_) {
        if (mounted && _phase != SessionPhase.error) {
          setState(() => _phase = SessionPhase.waiting);
        }
        return;
      }
      if (mounted && _phase != SessionPhase.ok) {
        setState(() {
          _phase = SessionPhase.ok;
          _error = '';
        });
      }
    }
    try {
      // 1) поблизости (радар радиусом из настроек; ТОЛЬКО свои спавны —
      // сервер фильтрует по user_id, ТЗ п.4.2);
      final list = await session.api.nearby(
          at: GeoPoint(lat: me.latitude, lng: me.longitude), radius: 500);
      // 2) если пусто — триггер персонального спавна (ТЗ п.4): скан требует
      // mock-гейта + device/challenge + TEE-подписи.
      Spawn? spawn;
      for (final s in list) {
        final d = Geolocator.distanceBetween(
            me.latitude, me.longitude, s.point.lat, s.point.lng);
        if (d <= 500) {
          spawn = s;
          break;
        }
      }
      if (spawn == null) {
        // Гейт точности СКАНА: сервер отклоняет 422 gps_inaccurate при
        // accuracy > 30 м (античит, ТЗ п.4.3). Не тратим challenge и
        // TEE-ключ впустую и не пугаем красной ошибкой — просто ждём
        // следующий точный фикс (стрим сам дёрнет _refresh), объясняя
        // игроку причину (полевой скрин 29.12: ±287 м → 422).
        if (me.accuracy > 30) {
          if (!mounted) return;
          setState(() {
            _gate = 'Ждём точный GPS-фикс: сейчас ±${me.accuracy.toStringAsFixed(0)} м '
                '(нужно ≤30 м) — выйди на открытое место';
            _error = '';
          });
          return;
        }
        // Cooldown после предыдущего осколка: скан не долбим — отсчёт.
        final now = DateTime.now();
        if (_cooldownUntil != null && now.isBefore(_cooldownUntil!)) {
          if (!mounted) return;
          setState(() {
            _gate =
                'Cooldown: новый осколок через ${_cooldownUntil!.difference(now).inSeconds} с';
            _error = '';
          });
          return;
        }
        spawn = await _scanWithIntegrity(session.api, me);
      }
      if (!mounted) return;
      setState(() {
        _spawn = spawn;
        _error = '';
        _gate = null;
        _cooldownUntil = null;
        _phase = SessionPhase.ok;
        _distHist.clear(); // новый осколок — история дистанций заново
      });
      _recalcTarget();
      _ensureTick();
    } catch (e) {
      // Ошибка запроса (в т.ч. 401 после авто-повтора): показываем статус
      // и кнопку «Повторить», радар продолжает работать.
      if (!mounted) return;
      // 429 с retry_after_sec — информационная пауза, не ошибка: показываем
      // обратный отсчёт (полевой случай 29.12: после TTL 0 радар долбил
      // сканы в cooldown и показывал сырую «ApiException(429)»).
      if (e is ApiException &&
          (e.code == 'spawn_cooldown' || e.code == 'scan_rate_limit')) {
        final sec = e.retryAfterSec > 0
            ? e.retryAfterSec
            : (e.code == 'spawn_cooldown' ? 120 : 15);
        setState(() {
          _cooldownUntil = DateTime.now().add(Duration(seconds: sec));
          _gate = e.code == 'spawn_cooldown'
              ? 'Cooldown: новый осколок через $sec с'
              : 'Пауза: не чаще 1 скана в 15 с — жди $sec с';
          _error = '';
        });
        _ensureTick();
        return;
      }
      setState(() {
        _error = friendlyError(e);
        if (e is ApiException && e.statusCode == 401) {
          _phase = SessionPhase.error;
        }
      });
    }
  }

  /// Скан с античит-гейтами (ТЗ п.3/п.10): mock-локация или отсутствие TEE —
  /// ошибка и НЕ сканируем; иначе device/challenge (kind=device_proof) →
  /// TEE-ключ → POST /spawns/scan с location + device_proof.
  Future<Spawn?> _scanWithIntegrity(ApiClient api, Position me) async {
    // 1) mock-локация — не сканируем (ТЗ п.3.1).
    final mock = await IntegrityChannel.checkMockLocation();
    if (mock.mock) {
      throw ApiException(
          403,
          'Обнаружена подмена геолокации — скан запрещён '
          '(${mock.sources.join(", ")})',
          code: 'mock_location');
    }
    // 2) одноразовый challenge (kind=device_proof, привязан к пользователю).
    final challenge = await api.deviceChallenge(kind: 'device_proof');
    if (challenge.ttlSeconds <= 0) {
      throw ApiException(403, 'Challenge истёк — попробуйте снова',
          code: 'challenge_expired');
    }
    // 3) TEE-ключ под challenge (без TEE — ошибка, скан не отправляется).
    final proof =
        await IntegrityChannel.generateKeyAttestation(challenge: challenge);
    // 4) скан с точной локацией и device_proof (сервер сам выбирает точку
    // спавна в кольце 150–500 м — клиент координаты спавна не задаёт).
    return api.scan(
      lat: me.latitude,
      lng: me.longitude,
      accuracyM: me.accuracy,
      deviceProof: proof,
    );
  }

  /// Пересчёт дистанции и геодезического bearing до осколка (0..360).
  /// Дистанция — МЕДИАНА последних 5 сырых значений: GPS у телефона шумит
  /// с амплитудой ±10–30 м, на её фоне шаг пешехода 5–10 м — «иду к точке,
  /// а расстояние растёт». Медиана давит одиночные выбросы, но живо
  /// реагирует на реальное движение. Азимут — от сырого фикса (направление
  /// важно показывать сразу).
  void _recalcTarget() {
    final me = _me;
    final sp = _spawn;
    if (me == null || sp == null) {
      _distance = null;
      _bearing = null;
      _distHist.clear();
      return;
    }
    final raw = Geolocator.distanceBetween(
        me.latitude, me.longitude, sp.point.lat, sp.point.lng);
    _distHist.add(raw);
    if (_distHist.length > 5) {
      _distHist.removeRange(0, _distHist.length - 5);
    }
    final sorted = List<double>.of(_distHist)..sort();
    _distance = sorted[sorted.length ~/ 2];
    _bearing = RadarGeometry.bearingDeg(
        me.latitude, me.longitude, sp.point.lat, sp.point.lng);
  }

  /// Кнопка «Повторить»: пересоздать сессию (register) и обновить радар.
  Future<void> _retry() async {
    await _connectSession();
  }

  String get _statusText {
    switch (_phase) {
      case SessionPhase.waiting:
        return 'Сессия: получаем токен (register)…';
      case SessionPhase.error:
        return 'Ошибка сессии: $_error';
      case SessionPhase.ok:
        return _error.isEmpty ? '' : 'Ошибка: $_error';
    }
  }

  @override
  Widget build(BuildContext context) {
    final sp = _spawn;
    final distance = _distance;
    final bearing = _bearing;
    final canSign = distance != null && distance <= 30; // ТЗ 4.1: <30 м
    final warm = distance != null && distance <= 100;
    final status = _statusText;
    final hasProblem = _phase == SessionPhase.error || _error.isNotEmpty;

    return Scaffold(
      appBar: AppBar(
        title: const Text('Kavery Shards'),
        actions: [
          IconButton(
            tooltip: 'Карта',
            icon: const Icon(Icons.map_outlined),
            onPressed: () => Navigator.of(context).push(MaterialPageRoute(
                builder: (_) => MapScreen(spawn: sp, initialPosition: _me))),
          ),
          IconButton(
            tooltip: 'Инструкция',
            icon: const Icon(Icons.info_outline),
            onPressed: () => Navigator.of(context).push(
                MaterialPageRoute(builder: (_) => const OnboardingScreen())),
          ),
          IconButton(
            icon: const Icon(Icons.person),
            onPressed: () => Navigator.of(context)
                .push(MaterialPageRoute(builder: (_) => const ProfileScreen())),
          ),
        ],
      ),
      // SafeArea: на Android 15+ (targetSdk 35, edge-to-edge) жестовая
      // панель рисуется ПОВЕРХ контента — без неё нижняя кнопка «Подписать/
      // Подойти ближе» уходит под системную панель (полевой скрин).
      body: SafeArea(
        top: false,
        child: Column(
          children: [
            Expanded(
              child: Center(
                // Размер радара — от актуального пространства экрана
                // (portrait/landscape, ТЗ «учёт поворота экрана»).
                child: LayoutBuilder(builder: (context, box) {
                  final d = ((math.min(box.maxWidth, box.maxHeight) - 24)
                          .clamp(220.0, 380.0))
                      .toDouble();
                  return StreamBuilder<CompassReading?>(
                    stream: CompassService.instance.azimuthStream,
                    initialData: _compass,
                    builder: (context, snap) {
                      _compass = snap.data;
                      final mode = RadarGeometry.modeFor(_compass);
                      // «Вперёд» экрана: только при достоверном компасе.
                      final heading = (_compass != null && _compass!.ok)
                          ? RadarGeometry.forwardDeg(_compass!, _rotation)
                          : null;
                      return CustomPaint(
                        size: Size(d, d),
                        painter: _RadarPainter(
                          mode: mode,
                          heading: heading,
                          bearing: bearing,
                          distance: distance,
                        ),
                        child: SizedBox(width: d, height: d),
                      );
                    },
                  );
                }),
              ),
            ),
            if (sp != null) ...[
              // Точность фикса рядом с дистанцией: «490 м (±17 м)» — видно,
              // почему счётчик дрожит и почему «иду — растёт» при шуме GPS.
              Text(distance == null
                  ? 'Определяем позицию…'
                  : '${distance! > 500 ? "500+" : distance.toStringAsFixed(0)} м'
                      '${_me == null ? "" : " (±${_me!.accuracy.toStringAsFixed(0)} м)"}'
                      ' · ${warm ? "тепло" : "холодно"}'),
              Text(
                  'TTL: ${sp.ttlSeconds} с · награда: ${(sp.reward / 1e6).toStringAsFixed(1)} монет'),
              // Предупреждение при приближении к дороге (ТЗ 4.3) — упрощённый
              // MVP-модификатор: дистанция до спавна <20 м и спавн у дороги.
              if (distance != null && distance < 20)
                const Text('Подойди к точке и подпиши аттестацию места',
                    style: TextStyle(color: Colors.amberAccent)),
            ] else
              const Text('Осколков рядом нет — сканируем зону…'),
            // Fallback north-up: предупреждение (ТЗ), без хаотичного вращения.
            if (_compass == null || !_compass!.ok)
              Padding(
                padding: const EdgeInsets.symmetric(horizontal: 16),
                child: Text(
                  _compassProblemText,
                  textAlign: TextAlign.center,
                  style:
                      const TextStyle(color: Colors.amberAccent, fontSize: 12),
                ),
              ),
            // Гейт скана (ждём точный GPS / cooldown) — информационный
            // статус, НЕ ошибка: янтарным, без кнопки «Повторить».
            if (_gate != null)
              Padding(
                padding: const EdgeInsets.symmetric(horizontal: 16),
                child: Text(
                  _gate!,
                  textAlign: TextAlign.center,
                  style: const TextStyle(
                      color: Colors.amberAccent, fontSize: 12),
                ),
              ),
            // Нет разрешения на геолокацию — скан не запустится: подсказка
            // прямо на радаре (онбординг для этого не обязателен).
            if (_permission != null &&
                _permission != LocationPermission.whileInUse &&
                _permission != LocationPermission.always)
              const Padding(
                padding: EdgeInsets.symmetric(horizontal: 16),
                child: Text(
                  'Геолокация не разрешена — скан не запустится. '
                  'Дайте доступ или откройте «Инструкция».',
                  textAlign: TextAlign.center,
                  style: TextStyle(color: Colors.amberAccent, fontSize: 12),
                ),
              ),
            if (status.isNotEmpty)
              Padding(
                padding: const EdgeInsets.symmetric(horizontal: 16),
                child: Text(status,
                    textAlign: TextAlign.center,
                    style: TextStyle(
                        color: hasProblem ? Colors.redAccent : Colors.white54,
                        fontSize: 12)),
              ),
            if (hasProblem)
              Padding(
                padding: const EdgeInsets.only(top: 8),
                child: OutlinedButton.icon(
                  onPressed: _retry,
                  icon: const Icon(Icons.refresh),
                  label: const Text('Повторить'),
                ),
              ),
            Padding(
              padding: const EdgeInsets.all(24),
              child: SizedBox(
                width: double.infinity,
                child: FilledButton.icon(
                  onPressed: (canSign && sp != null)
                      ? () => Navigator.of(context).push(MaterialPageRoute(
                          builder: (_) =>
                              SigningScreen(spawn: sp, myPosition: _me)))
                      : null,
                  icon: const Icon(Icons.approval),
                  label: Text(canSign ? 'Подписать' : 'Подойти ближе (<30 м)'),
                ),
              ),
            ),
          ],
        ),
      ),
    );
  }

  String get _compassProblemText {
    final r = _compass;
    if (r == null) {
      return 'Компас: данных нет — режим north-up (север сверху)';
    }
    final cause = (r.problem != null && r.problem!.isNotEmpty)
        ? r.problem!
        : 'компас неточен';
    return 'Компас недоступен ($cause) — режим north-up (север сверху)';
  }
}

class _RadarPainter extends CustomPainter {
  final RadarMode mode; // один режим: headUp ИЛИ northUp
  final double? heading; // «вперёд» экрана (достоверный компас), null — нет
  final double? bearing; // геодезический азимут на осколок
  final double? distance;

  _RadarPainter({
    required this.mode,
    required this.heading,
    required this.bearing,
    required this.distance,
  });

  // Экранное направление угла: 0° = вверх экрана, по часовой стрелке.
  static Offset _dir(double screenAngleDeg) {
    final rad = screenAngleDeg * math.pi / 180;
    return Offset(math.sin(rad), -math.cos(rad));
  }

  @override
  void paint(Canvas canvas, Size size) {
    final c = Offset(size.width / 2, size.height / 2);
    final r = size.width / 2 - 8;
    // Круг радара (ТЗ 4.1).
    final ring = Paint()
      ..style = PaintingStyle.stroke
      ..strokeWidth = 2
      ..color = Colors.white24;
    canvas.drawCircle(c, r, ring);
    canvas.drawCircle(c, r * 0.5, ring);
    // Игрок в центре.
    canvas.drawCircle(c, 5, Paint()..color = Colors.white70);

    final headPaint = Paint()
      ..color = Colors.white
      ..strokeWidth = 3
      ..strokeCap = StrokeCap.round;

    if (mode == RadarMode.headUp) {
      // head-up: белая стрелка «вперёд» ВСЕГДА вверх (экран = взгляд).
      final up = _dir(0);
      final tip = c + up * (r - 14);
      canvas.drawLine(c + up * 6, tip, headPaint);
      // Наконечник стрелки.
      final perp = Offset(-up.dy, up.dx);
      canvas.drawLine(tip, tip - up * 12 + perp * 7, headPaint);
      canvas.drawLine(tip, tip - up * 12 - perp * 7, headPaint);
    } else if (heading != null) {
      // north-up: белая линия = курс телефона (heading от севера).
      final dir = _dir(RadarGeometry.norm360(heading!));
      canvas.drawLine(c, c + dir * (r - 14), headPaint);
    }

    // Точка осколка: экранный угол ТОЛЬКО по режиму (без двойного поворота).
    // Линия на цель коллинеарна точке — тот же bearing (ТЗ).
    if (bearing != null && distance != null) {
      final angle = RadarGeometry.pointScreenAngleDeg(
        mode: mode,
        heading: heading,
        bearing: bearing!,
      );
      final dirB = _dir(angle);
      final norm = ((distance! / 500).clamp(0.05, 1.0))
          .toDouble(); // радиус радара 500 м
      final pos = c + dirB * (r * norm);
      final linePaint = Paint()
        ..color = Colors.cyanAccent.withOpacity(0.55)
        ..strokeWidth = 2;
      canvas.drawLine(c, pos, linePaint);
      canvas.drawCircle(pos, 8, Paint()..color = Colors.cyanAccent);
    }
  }

  @override
  bool shouldRepaint(covariant _RadarPainter old) =>
      old.mode != mode ||
      old.heading != heading ||
      old.bearing != bearing ||
      old.distance != distance;
}

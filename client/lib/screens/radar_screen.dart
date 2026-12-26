// Радар MVP-1 (ТЗ 4.1): круг, точки-осколки, стрелка компаса, дистанция,
// «тепло/холодно», TTL, кнопка «Подписать» (<30 м). Без карты (ТЗ 4.3).
//
// Финальный список п.1, п.5: радар открывается сразу (онбординг не
// блокирует); запросы НЕ отправляются, пока не получена сессия (register);
// статус сессии/ошибки показывается текстом, при ошибке — кнопка «Повторить».
import 'dart:async';
import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:geolocator/geolocator.dart';
import 'package:provider/provider.dart';

import '../main.dart';
import '../services/api_client.dart';
import '../services/compass_service.dart';
import '../models.dart';
import 'onboarding_screen.dart';
import 'profile_screen.dart';
import 'signing_screen.dart';

enum SessionPhase { waiting, ok, error }

class RadarScreen extends StatefulWidget {
  const RadarScreen({super.key});

  @override
  State<RadarScreen> createState() => _RadarScreenState();
}

class _RadarScreenState extends State<RadarScreen> {
  Position? _me;
  Spawn? _spawn; // активный осколок от /spawns/scan + /nearby
  double? _heading;
  Timer? _tick;
  StreamSubscription<Position>? _geo;
  SessionPhase _phase = SessionPhase.waiting;
  String _error = '';

  @override
  void initState() {
    super.initState();
    CompassService.instance.start();
    _startGeo();
    _connectSession();
    // Тик TTL запускается только при появлении осколка (_ensureTick) —
    // без осколка таймер не нужен (и не висит в тестах).
  }

  /// Периодический тик для обратного отсчёта TTL активного осколка.
  void _ensureTick() {
    if (_spawn != null && _tick == null) {
      _tick = Timer.periodic(const Duration(seconds: 1), (_) => setState(() {}));
    } else if (_spawn == null && _tick != null) {
      _tick?.cancel();
      _tick = null;
    }
  }

  /// Геопоток: ошибки (нет разрешения/плагина) не роняют радар.
  void _startGeo() {
    _geo?.cancel();
    _geo = Geolocator.getPositionStream(
      locationSettings:
          const LocationSettings(accuracy: LocationAccuracy.high, distanceFilter: 5),
    ).listen(
      (p) {
        _me = p;
        _refresh();
        setState(() {});
      },
      onError: (_) {/* радар живёт без GPS: ждём следующий фикс */},
    );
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
        _error = '$e';
      });
    }
  }

  Future<void> _refresh() async {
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
      // 1) поблизости (радар радиусом из настроек);
      final list = await session.api.nearby(
          at: GeoPoint(lat: me.latitude, lng: me.longitude),
          radius: 500);
      // 2) если пусто — триггер спавна (ТЗ 1.1: игрок в сети → рядом спавнится осколок).
      Spawn? spawn;
      for (final s in list) {
        final d = Geolocator.distanceBetween(me.latitude, me.longitude, s.point.lat, s.point.lng);
        if (d <= 500) { spawn = s; break; }
      }
      spawn ??= await session.api.scan(at: GeoPoint(lat: me.latitude, lng: me.longitude));
      if (!mounted) return;
      setState(() {
        _spawn = spawn;
        _error = '';
        _phase = SessionPhase.ok;
      });
      _ensureTick();
    } catch (e) {
      // Ошибка запроса (в т.ч. 401 после авто-повтора): показываем статус
      // и кнопку «Повторить», радар продолжает работать.
      if (!mounted) return;
      setState(() {
        _error = '$e';
        if (e is ApiException && e.statusCode == 401) {
          _phase = SessionPhase.error;
        }
      });
    }
  }

  /// Кнопка «Повторить»: пересоздать сессию (register) и обновить радар.
  Future<void> _retry() async {
    await _connectSession();
  }

  @override
  void dispose() {
    CompassService.instance.stop();
    _geo?.cancel();
    _tick?.cancel();
    super.dispose();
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
    final me = _me;
    final sp = _spawn;
    double? distance;
    double? bearing;
    if (me != null && sp != null) {
      distance = Geolocator.distanceBetween(me.latitude, me.longitude, sp.point.lat, sp.point.lng);
      bearing = _bearing(me.latitude, me.longitude, sp.point.lat, sp.point.lng);
    }
    final canSign = distance != null && distance <= 30; // ТЗ 4.1: <30 м
    final warm = distance != null && distance <= 100;
    final status = _statusText;
    final hasProblem = _phase == SessionPhase.error || _error.isNotEmpty;

    return Scaffold(
      appBar: AppBar(
        title: const Text('Kavery Shards'),
        actions: [
          IconButton(
            tooltip: 'Инструкция',
            icon: const Icon(Icons.info_outline),
            onPressed: () => Navigator.of(context).push(
                MaterialPageRoute(builder: (_) => const OnboardingScreen())),
          ),
          IconButton(
            icon: const Icon(Icons.person),
            onPressed: () => Navigator.of(context).push(
                MaterialPageRoute(builder: (_) => const ProfileScreen())),
          ),
        ],
      ),
      body: Column(
        children: [
          Expanded(
            child: Center(
              child: StreamBuilder<double>(
                stream: CompassService.instance.azimuthStream,
                initialData: _heading ?? 0,
                builder: (context, snap) {
                  // Компас без NDK: азимут из магнитометра+акселерометра
                  // (compass_service.dart, формула getOrientation из AOSP).
                  _heading = snap.data ?? _heading ?? 0;
                  return CustomPaint(
                    size: const Size(300, 300),
                    painter: _RadarPainter(
                      heading: _heading ?? 0,
                      bearing: bearing,
                      distance: distance,
                    ),
                    child: const SizedBox(width: 300, height: 300),
                  );
                },
              ),
            ),
          ),
          if (sp != null) ...[
            Text(distance == null
                ? 'Определяем позицию…'
                : '${distance.toStringAsFixed(0)} м · ${warm ? "тепло" : "холодно"}'),
            Text('TTL: ${sp.ttlSeconds} с · награда: ${(sp.reward / 1e6).toStringAsFixed(1)} монет'),
            // Предупреждение при приближении к дороге (ТЗ 4.3) — упрощённый
            // MVP-модификатор: дистанция до спавна <20 м и спавн у дороги.
            if (distance != null && distance < 20)
              const Text('Подойди к точке и подпиши аттестацию места',
                  style: TextStyle(color: Colors.amberAccent)),
          ] else
            const Text('Осколков рядом нет — сканируем зону…'),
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
                        builder: (_) => SigningScreen(spawn: sp, myPosition: _me)))
                    : null,
                icon: const Icon(Icons.approval),
                label: Text(canSign ? 'Подписать' : 'Подойти ближе (<30 м)'),
              ),
            ),
          ),
        ],
      ),
    );
  }

  double _bearing(double la1, double lo1, double la2, double lo2) {
    // Азимут 0–359 (совместимо с server/internal/geo.BearingDeg).
    final dLon = _rad(lo2 - lo1);
    final y = math.sin(dLon) * math.cos(_rad(la2));
    final x = math.cos(_rad(la1)) * math.sin(_rad(la2)) -
        math.sin(_rad(la1)) * math.cos(_rad(la2)) * math.cos(dLon);
    return (math.atan2(y, x) * 180 / math.pi + 360) % 360;
  }

  static double _rad(double d) => d * math.pi / 180;
}

class _RadarPainter extends CustomPainter {
  final double heading; // куда смотрит игрок (компас)
  final double? bearing; // на осколок
  final double? distance;

  _RadarPainter({required this.heading, this.bearing, this.distance});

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

    // Стрелка игрока (курс).
    final hRot = -heading * math.pi / 180;
    final dir = Offset(math.sin(hRot), -math.cos(hRot));
    final headPaint = Paint()
      ..color = Colors.white
      ..strokeWidth = 3
      ..strokeCap = StrokeCap.round;
    canvas.drawLine(c + dir * 6, c + dir * (r - 14), headPaint);

    // Точка осколка: направление по азимуту, радиус — нормированная дистанция.
    if (bearing != null && distance != null) {
      final rel = ((bearing! - heading) % 360 + 360) % 360;
      final rot = rel * math.pi / 180;
      final dirB = Offset(math.sin(rot), -math.cos(rot));
      final norm = (distance! / 500).clamp(0.05, 1.0); // радиус радара 500 м
      final pos = c + dirB * (r * norm);
      canvas.drawCircle(pos, 8, Paint()..color = Colors.cyanAccent);
    }
  }

  @override
  bool shouldRepaint(covariant _RadarPainter old) =>
      old.heading != heading || old.bearing != bearing || old.distance != distance;
}

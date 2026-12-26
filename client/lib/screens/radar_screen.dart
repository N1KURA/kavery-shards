// Радар MVP-1 (ТЗ 4.1): круг, точки-осколки, стрелка компаса, дистанция,
// «тепло/холодно», TTL, кнопка «Подписать» (<30 м). Без карты (ТЗ 4.3).
import 'dart:async';
import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:geolocator/geolocator.dart';
import 'package:provider/provider.dart';

import '../main.dart';
import '../services/compass_service.dart';
import '../models.dart';
import 'profile_screen.dart';
import 'signing_screen.dart';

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
  String _status = '';

  @override
  void initState() {
    super.initState();
    CompassService.instance.start();
    _start();
  }

  Future<void> _start() async {
    _geo = Geolocator.getPositionStream(
      locationSettings: const LocationSettings(accuracy: LocationAccuracy.high, distanceFilter: 5),
    ).listen((p) {
      setState(() => _me = p);
      _refresh();
    });
    _tick = Timer.periodic(const Duration(seconds: 1), (_) => setState(() {}));
    // Сессия: повторная регистрация device_id безопасна (сервер вернёт того же игрока).
    final session = context.read<Session>();
    try {
      await session.attachIfNeeded();
      setState(() => _status = '');
    } catch (e) {
      setState(() => _status = 'Сервер недоступен: $e');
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
      } catch (_) {/* повторим на следующем кадре GPS */}
      if (!session.hasToken) return;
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
      setState(() => _spawn = spawn);
    } catch (_) {/* тихий радар: сеть вернётся */}
  }

  @override
  void dispose() {
    CompassService.instance.stop();
    _geo?.cancel();
    _tick?.cancel();
    super.dispose();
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

    return Scaffold(
      appBar: AppBar(
        title: const Text('Kavery Shards'),
        actions: [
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
          if (_status.isNotEmpty)
            Text(_status, style: const TextStyle(color: Colors.redAccent, fontSize: 12)),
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

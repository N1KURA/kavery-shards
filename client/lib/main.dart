// Kavery Shards MVP-1 — точка входа (ТЗ v1.1, раздел 4):
// онбординг → радар → подписание → профиль. Без карт, лидербордов, лута (ТЗ 4.3).
//
// Адрес сервера Shards: вводится в онбординге/настройках (secure storage),
// dart-define SHARDS_URL — только fallback (см. services/server_config.dart).
import 'package:flutter/material.dart';
import 'package:flutter_secure_storage/flutter_secure_storage.dart';
import 'package:provider/provider.dart';

import 'screens/onboarding_screen.dart';
import 'screens/radar_screen.dart';
import 'services/api_client.dart';
import 'services/device_attestation.dart';
import 'services/sensor_trace.dart';
import 'services/server_config.dart';
import 'services/ws_client.dart';

void main() {
  WidgetsFlutterBinding.ensureInitialized();
  runApp(const RestartWidget(child: ShardsApp()));
}

/// Перезапуск приложения без «переустановки»: после смены адреса сервера
/// (онбординг/настройки) сессия пересоздаётся с новым URL из secure storage.
class RestartWidget extends StatefulWidget {
  const RestartWidget({super.key, required this.child});

  final Widget child;

  static void restartApp(BuildContext context) {
    context
        .findAncestorStateOfType<_RestartWidgetState>()
        ?.restart();
  }

  @override
  State<RestartWidget> createState() => _RestartWidgetState();
}

class _RestartWidgetState extends State<RestartWidget> {
  Key _key = UniqueKey();

  void restart() => setState(() => _key = UniqueKey());

  @override
  Widget build(BuildContext context) =>
      KeyedSubtree(key: _key, child: widget.child);
}

/// Глобальная сессия MVP-1: API-клиент + WS + профиль.
class Session extends ChangeNotifier {
  final ApiClient api;
  final ServerConfig server;
  WsClient? ws;
  bool onboarded = false;
  String? errorMessage;

  Session._(this.api, this.server);

  static Future<Session> create() async {
    // Адрес сервера: secure storage → dart-define SHARDS_URL → дефолт пилота.
    final server = await ServerConfig.load();
    final api = ApiClient(baseUrl: server.httpUrl);
    // Есть ли сохранённая сессия: refresh token в secure storage (ТЗ 3.3).
    const storage = FlutterSecureStorage();
    final hasRefresh = await storage.read(key: 'shards.refresh') != null;
    final onboardedFlag = await storage.read(key: 'shards.onboarded') == '1';
    final session = Session._(api, server);
    session.onboarded = hasRefresh || onboardedFlag;
    return session;
  }

  /// Подключить WS-клиент сессии.
  void attachWs(WsClient client) {
    ws = client;
  }

  /// Регистрация/перевход device_id (ТЗ 3.3): сервер возвращает того же игрока
  /// при повторной регистрации. Вызывается при первом входе в радар.
  Future<void> attachIfNeeded() async {
    if (ApiClientHolder.instance != null) return;
    final id = await DeviceIdentity().deviceId;
    await api.register(id, await getDeviceAttestation());
    ApiClientHolder.instance = api;
    // WS-адрес вычислен в ServerConfig: http→ws, https→wss, суффикс /ws.
    final ws = WsClient(
        wsUrl: server.wsUrl, tokenProvider: () => api.accessToken ?? '');
    attachWs(ws);
    ws.connect();
    notifyListeners();
  }
}

class ShardsApp extends StatelessWidget {
  const ShardsApp({super.key});

  @override
  Widget build(BuildContext context) {
    return MaterialApp(
      title: 'Kavery Shards',
      theme: ThemeData(
        colorScheme: ColorScheme.fromSeed(
          seedColor: const Color(0xFF162235),
          brightness: Brightness.dark,
        ),
        useMaterial3: true,
      ),
      home: FutureBuilder<Session>(
        future: Session.create(),
        builder: (context, snap) {
          if (!snap.hasData) {
            return const Scaffold(body: Center(child: CircularProgressIndicator()));
          }
          return ChangeNotifierProvider.value(
            value: snap.data!,
            child: snap.data!.onboarded
                ? const RadarScreen()
                : const OnboardingScreen(),
          );
        },
      ),
    );
  }
}

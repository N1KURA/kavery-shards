// Kavery Shards MVP-1 — точка входа (ТЗ v1.1, раздел 4):
// радар → подписание → профиль. Без карт, лидербордов, лута (ТЗ 4.3).
//
// Финальный список п.1: онбординг запуск НЕ блокирует — приложение сразу
// открывает радар, сессия (register) добирается в фоне до любых запросов.
// Адрес сервера: по умолчанию http://92.242.61.243:8080 (SharedPreferences,
// TokenStore), меняется в профиле; онбординг доступен из радара как
// справка/инструкция. Приватный ключ Kavery в приложение НЕ вводится.
import 'package:flutter/material.dart';
import 'package:provider/provider.dart';

import 'screens/radar_screen.dart';
import 'services/api_client.dart';
import 'services/server_config.dart';
import 'services/ws_client.dart';

void main() {
  WidgetsFlutterBinding.ensureInitialized();
  runApp(const RestartWidget(child: ShardsApp()));
}

/// Перезапуск приложения без «переустановки»: после смены адреса сервера
/// (настройки/онбординг) сессия пересоздаётся с новым URL.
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

/// Глобальная сессия MVP-1: API-клиент + WS.
class Session extends ChangeNotifier {
  final ApiClient api;
  final ServerConfig server;
  WsClient? ws;
  String? errorMessage;

  Session._(this.api, this.server);

  /// Сессия создаётся мгновенно: без сетевых вызовов и без гейтов.
  /// Регистрация device_id (ensureSession) происходит в радаре ДО любых
  /// запросов (services/api_client.dart); онбординг запуск не блокирует.
  static Future<Session> create() async {
    final server = await ServerConfig.load();
    final session = Session._(ApiClient(baseUrl: server.httpUrl), server);
    return session;
  }

  /// Подключить WS-клиент сессии.
  void attachWs(WsClient client) {
    ws = client;
  }

  /// Сессия готова (токен получен) — радар может слать запросы.
  bool get hasToken => api.hasSession;

  /// Регистрация/перевод device_id (ТЗ 3.3): сервер возвращает того же
  /// игрока при повторной регистрации. Вызывается при входе в радар ДО
  /// любых запросов (гейт: без токена запросы не отправляются).
  Future<void>? _attachFuture;

  Future<void> attachIfNeeded() {
    return _attachFuture ??= _attachNow().catchError((Object e) {
      _attachFuture = null; // разрешить повторную попытку (сервер мог вернуться)
      throw e;
    });
  }

  Future<void> _attachNow() async {
    // Авторегистрация/восстановление сессии (TokenStore: память + prefs).
    await api.ensureSession();
    ApiClientHolder.instance = api;
    // Привязка кошелька Kavery: адрес, сохранённый в настройках, отправляем
    // на сервер, если он отличается от уже привязанного (только публичный
    // адрес). Пустой адрес — норма (можно привязать позже в профиле).
    final addr = await api.kaveryAddress;
    if (addr != null && addr.isNotEmpty) {
      try {
        final p = await api.me();
        if (p.kaveryAddress != addr) await api.setWallet(addr);
      } catch (_) {/* профиль догонит при следующем открытии */}
    }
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
      // Радар сразу: онбординг не блокирует запуск (финальный список п.1).
      home: FutureBuilder<Session>(
        future: Session.create(),
        builder: (context, snap) {
          if (!snap.hasData) {
            return const Scaffold(body: Center(child: CircularProgressIndicator()));
          }
          return ChangeNotifierProvider.value(
            value: snap.data!,
            child: const RadarScreen(),
          );
        },
      ),
    );
  }
}

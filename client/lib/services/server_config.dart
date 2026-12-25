// Адрес сервера Shards (ТЗ 6, раздел «API»): где телефон ищет бэкенд.
//
// Приоритет источника:
//   1. flutter_secure_storage  — адрес, введённый в онбординге/настройках;
//   2. --dart-define=SHARDS_URL — адрес, вшитый при сборке APK (fallback);
//   3. дефолт пилота           — http://92.242.61.243:8080.
//
// WS-адрес отдельно НЕ вводится: вычисляется из HTTP-адреса
// (http→ws, https→wss, суффикс /ws добавляется автоматически).
import 'package:flutter_secure_storage/flutter_secure_storage.dart';

class ServerConfig {
  static const storageKey = 'shards.server_url';

  /// Сервер пилота: VPS 92.242.61.243, Shards слушает 0.0.0.0:8080.
  static const defaultUrl = 'http://92.242.61.243:8080';

  final String httpUrl;
  final String wsUrl;

  /// Откуда взят адрес: «настройки», «сборка» (dart-define) или «по умолчанию».
  final String source;

  const ServerConfig(this.httpUrl, this.wsUrl, this.source);

  /// Нормализация ввода пользователя:
  /// «92.242.61.243:8080» → «http://92.242.61.243:8080»,
  /// хвостовые «/» срезаются; ws://-адреса и мусор → null.
  static String? normalizeHttp(String raw) {
    var u = raw.trim();
    if (u.isEmpty) return null;
    if (u.startsWith('ws://') || u.startsWith('wss://')) return null;
    while (u.endsWith('/')) {
      u = u.substring(0, u.length - 1);
    }
    if (!u.startsWith('http://') && !u.startsWith('https://')) {
      u = 'http://$u';
    }
    // грубая проверка: хост[:порт] без пробелов и слэшей внутри
    final re = RegExp(r'^https?://[A-Za-z0-9._~-]+(:\d{1,5})?$');
    if (!re.hasMatch(u)) return null;
    return u;
  }

  /// WS-адрес из HTTP: http→ws, https→wss, «+ /ws».
  /// Уже введённый ws://… понимается и нормализуется до /ws.
  static String deriveWs(String httpUrl) {
    var u = httpUrl.trim();
    if (u.startsWith('ws://') || u.startsWith('wss://')) {
      while (u.endsWith('/')) {
        u = u.substring(0, u.length - 1);
      }
      return u.endsWith('/ws') ? u : '$u/ws';
    }
    u = normalizeHttp(u) ?? defaultUrl;
    return '${u.replaceFirst(RegExp('^http'), 'ws')}/ws';
  }

  /// Загрузить действующий адрес: secure storage → dart-define → дефолт.
  static Future<ServerConfig> load() async {
    String? saved;
    try {
      saved = await const FlutterSecureStorage().read(key: storageKey);
    } catch (_) {
      // Keystore недоступен (widget-тесты/десктоп) — берём следующий источник.
    }
    final savedUrl = normalizeHttp(saved ?? '');
    if (savedUrl != null) {
      return ServerConfig(savedUrl, deriveWs(savedUrl), 'настройки');
    }
    const builtIn = String.fromEnvironment('SHARDS_URL');
    final builtUrl = normalizeHttp(builtIn);
    if (builtUrl != null) {
      return ServerConfig(builtUrl, deriveWs(builtUrl), 'сборка');
    }
    return ServerConfig(defaultUrl, deriveWs(defaultUrl), 'по умолчанию');
  }

  /// Сохранить введённый адрес (онбординг/настройки). Применится при
  /// следующем пересоздании сессии (RestartWidget в main.dart).
  Future<void> save(String url) async {
    const storage = FlutterSecureStorage();
    await storage.write(key: storageKey, value: url.trim());
  }

  /// Сброс к dart-define/дефолту (удалить сохранённый адрес).
  Future<void> reset() async {
    const storage = FlutterSecureStorage();
    await storage.delete(key: storageKey);
  }
}

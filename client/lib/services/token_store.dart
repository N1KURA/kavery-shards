// Хранилище сессии: SharedPreferences + память (в порядке приоритета).
//
// Финальный список п.2: flutter_secure_storage полностью убран с Android —
// на части устройств Keystore недоступен, из-за чего токен терялся и сессия
// падала. Теперь устройство хранения одно: SharedPreferences (плагин без
// Keystore/NDK), поверх него — кэш в памяти процесса, поэтому значения
// читаются даже если плагин недоступен (widget-тесты, desktop).
//
// Здесь живут только токены сессии, device_id и публичный адрес кошелька.
// Приватный ключ Kavery в приложение НЕ вводится и не хранится.
import 'package:shared_preferences/shared_preferences.dart';

class TokenStore {
  static SharedPreferences? _prefs;
  static bool _prefsFailed = false; // плагин недоступен — только память
  static final Map<String, String> _memory = <String, String>{};

  /// Тестам/новой сессии: очистить состояние между кейсами.
  static void resetForTests() {
    _prefs = null;
    _prefsFailed = false;
    _memory.clear();
  }

  static Future<SharedPreferences?> _pref() async {
    if (_prefs != null) return _prefs;
    if (_prefsFailed) return null;
    try {
      _prefs = await SharedPreferences.getInstance();
    } catch (_) {
      // widget-тесты/среда без плагинов: работает слой памяти.
      _prefsFailed = true;
      return null;
    }
    return _prefs;
  }

  /// Прочитать значение: память → SharedPreferences.
  static Future<String?> read(String key) async {
    final cached = _memory[key];
    if (cached != null) return cached;
    try {
      final p = await _pref();
      final v = p?.getString(key);
      if (v != null) _memory[key] = v;
      return v;
    } catch (_) {
      return null;
    }
  }

  /// Записать значение: память сразу, SharedPreferences — как получится.
  /// Возвращает true, если значение сохранено и на диск.
  static Future<bool> write(String key, String value) async {
    _memory[key] = value;
    try {
      final p = await _pref();
      if (p == null) return false;
      return await p.setString(key, value);
    } catch (_) {
      return false;
    }
  }

  /// Удалить значение из памяти и SharedPreferences.
  static Future<void> delete(String key) async {
    _memory.remove(key);
    try {
      final p = await _pref();
      await p?.remove(key);
    } catch (_) {}
  }
}

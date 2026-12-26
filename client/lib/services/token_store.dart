// Хранилище сессии: secure_storage с фоллбеком в SharedPreferences.
//
// Финальный список п.3: если Keystore телефона недоступен
// (flutter_secure_storage падает на части устройств/эмуляторов),
// токены и device_id сохраняются в SharedPreferences. Приоритет чтения:
// secure_storage → SharedPreferences, поэтому миграция в обе стороны
// безопасна. Приватный ключ Kavery в приложение НЕ вводится и не хранится —
// здесь живут только токены сессии, device_id и публичный адрес кошелька.
import 'package:flutter_secure_storage/flutter_secure_storage.dart';
import 'package:shared_preferences/shared_preferences.dart';

class TokenStore {
  static const _secure = FlutterSecureStorage();
  static SharedPreferences? _prefs;
  static bool? _secureOk; // null — ещё неизвестно

  static Future<SharedPreferences> _pref() async {
    return _prefs ??= await SharedPreferences.getInstance();
  }

  /// Прочитать значение: secure_storage → SharedPreferences (fallback).
  static Future<String?> read(String key) async {
    if (_secureOk != false) {
      try {
        final v = await _secure.read(key: key);
        _secureOk = true;
        if (v != null && v.isNotEmpty) return v;
      } catch (_) {
        _secureOk = false; // Keystore недоступен — дальше только prefs
      }
    }
    try {
      return (await _pref()).getString(key);
    } catch (_) {
      return null;
    }
  }

  /// Записать значение: secure_storage, при ошибке — SharedPreferences.
  static Future<void> write(String key, String value) async {
    if (_secureOk != false) {
      try {
        await _secure.write(key: key, value: value);
        _secureOk = true;
        return;
      } catch (_) {
        _secureOk = false;
      }
    }
    try {
      await (await _pref()).setString(key, value);
    } catch (_) {/* тестовое окружение без плагинов */}
  }

  /// Удалить значение из обоих хранилищ.
  static Future<void> delete(String key) async {
    if (_secureOk != false) {
      try {
        await _secure.delete(key: key);
        _secureOk = true;
      } catch (_) {
        _secureOk = false;
      }
    }
    try {
      await (await _pref()).remove(key);
    } catch (_) {}
  }
}

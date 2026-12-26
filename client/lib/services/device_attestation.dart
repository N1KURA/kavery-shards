// Device attestation MVP-1 (ТЗ 3.2 п.4, 4.2).
// Фоллбек MEETS_BASIC_INTEGRITY для APK вне Play (ТЗ 8.1): анонимный
// nonce-токен устройства. Реальная проверка Play Integrity требует
// google-services.json и серверную верификацию Integrity Verdict (Этап 2).
import 'dart:math';

import 'api_client.dart' show fallbackDeviceAttestation;
import 'token_store.dart';
import 'sensor_trace.dart';

/// Токен-заглушка формата "basic.<uuid устройства>-<nonce>".
/// Сервер MVP-1 (auth.BasicVerifier) принимает любой токен длиной ≥16.
/// Nonce хранится в SharedPreferences (TokenStore: память + диск).
///
/// Финальный список п.3: если аттестацию получить не удалось (сбой
/// хранилища/устройства) — возвращаем константу, регистрация не ломается.
Future<String> getDeviceAttestation() async {
  try {
    const key = 'shards.attestation.nonce';
    var nonce = await TokenStore.read(key);
    if (nonce == null || nonce.isEmpty) {
      nonce = DateTime.now().millisecondsSinceEpoch.toRadixString(36) +
          Random().nextInt(1 << 32).toRadixString(36);
      await TokenStore.write(key, nonce);
    }
    final deviceId = await DeviceIdentity().deviceId;
    final att = 'basic.$deviceId-$nonce';
    if (att.length < 16) return fallbackDeviceAttestation;
    return att;
  } catch (_) {
    return fallbackDeviceAttestation;
  }
}

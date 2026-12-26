// Device attestation MVP-1 (ТЗ 3.2 п.4, 4.2).
// Фоллбек MEETS_BASIC_INTEGRITY для APK вне Play (ТЗ 8.1): анонимный
//nonce-токен устройства. Реальная проверка Play Integrity требует
// google-services.json и серверную верификацию Integrity Verdict (Этап 2).
import 'dart:math';

import 'token_store.dart';
import 'sensor_trace.dart';

/// Токен-заглушка формата "basic.<uuid устройства>-<nonce>".
/// Сервер MVP-1 (auth.BasicVerifier) принимает любой токен длиной ≥16.
/// Nonce хранится в secure storage (фоллбек — SharedPreferences, TokenStore).
Future<String> getDeviceAttestation() async {
  const key = 'shards.attestation.nonce';
  var nonce = await TokenStore.read(key);
  if (nonce == null || nonce.isEmpty) {
    nonce = DateTime.now().millisecondsSinceEpoch.toRadixString(36) +
        Random().nextInt(1 << 32).toRadixString(36);
    await TokenStore.write(key, nonce);
  }
  final deviceId = await DeviceIdentity().deviceId;
  return 'basic.$deviceId-$nonce';
}

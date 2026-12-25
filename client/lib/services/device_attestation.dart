// Device attestation MVP-1 (ТЗ 3.2 п.4, 4.2).
// Фоллбек MEETS_BASIC_INTEGRITY для APK вне Play (ТЗ 8.1): анонимный
//nonce-токен устройства. Реальная проверка Play Integrity требует
// google-services.json и серверную верификацию Integrity Verdict (Этап 2).
import 'dart:math';

import 'package:flutter_secure_storage/flutter_secure_storage.dart';

import 'sensor_trace.dart';

/// Токен-заглушка формата "basic.<uuid устройства>-<nonce>".
/// Сервер MVP-1 (auth.BasicVerifier) принимает любой токен длиной ≥16.
Future<String> getDeviceAttestation() async {
  const storage = FlutterSecureStorage();
  const key = 'shards.attestation.nonce';
  var nonce = await storage.read(key: key);
  if (nonce == null) {
    nonce = DateTime.now().millisecondsSinceEpoch.toRadixString(36) +
        Random().nextInt(1 << 32).toRadixString(36);
    await storage.write(key: key, value: nonce);
  }
  final deviceId = await DeviceIdentity().deviceId;
  return 'basic.$deviceId-$nonce';
}

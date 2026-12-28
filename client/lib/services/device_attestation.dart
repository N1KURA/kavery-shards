// Device attestation — TEE-контур (ТЗ «закрыть читерство» п.2/п.10).
//
// Никаких фоллбеков: без валидной аппаратной аттестации (цепочка Android
// Key Attestation до корня Google + подпись challenge приватным EC-ключом
// из TEE/StrongBox) клиент НЕ отправляет register/scan/attestation — сервер
// всё равно отклонит (403 device_attestation_required, fail-closed).
//
// Каждый challenge требует НОВОГО ключа (setAttestationChallenge) — Method
// Channel «kavery/integrity» генерирует одноразовый EC P-256 ключ в
// AndroidKeyStore и подписывает SHA256(challenge_hex|payload_hash_hex).
import 'package:flutter/services.dart';

import '../models.dart';
import 'token_store.dart';

/// Ошибка контура честности устройства (Keystore/TEE/mock/датчики).
class IntegrityException implements Exception {
  final String code;
  final String message;
  IntegrityException(this.code, this.message);

  @override
  String toString() => '$code: $message';
}

/// Метод-канал честности устройства.
class IntegrityChannel {
  static const MethodChannel _channel = MethodChannel('kavery/integrity');

  /// Признаки подмены геолокации: {mock: bool, sources: [...]}.
  static Future<MockLocationStatus> checkMockLocation() async {
    try {
      final out = await _channel
          .invokeMethod<Map<dynamic, dynamic>>('checkMockLocation');
      return MockLocationStatus(
        mock: out?['mock'] == true,
        sources: (out?['sources'] as List?)?.cast<String>() ?? const [],
      );
    } on PlatformException catch (e) {
      // Канал недоступен (не Android/тест) — честный отказ: подавать нельзя.
      throw IntegrityException('integrity_unavailable', 'канал kavery/integrity: ${e.message}');
    }
  }

  /// Есть ли accelerometer + gyroscope + magnetometer.
  static Future<bool> sensorsAvailable() async {
    try {
      return await _channel.invokeMethod<bool>('sensorsAvailable') ?? false;
    } on PlatformException {
      return false;
    }
  }

  /// TEE-аттестация: новый EC P-256 ключ в AndroidKeyStore с challenge,
  /// подпись SHA256(challenge_hex|payloadHashHex), цепочка сертификатов.
  static Future<DeviceProof> generateKeyAttestation({
    required DeviceChallenge challenge,
    String payloadHashHex = '',
  }) async {
    try {
      final out = await _channel.invokeMethod<Map<dynamic, dynamic>>(
        'generateKeyAttestation',
        {
          'challengeHex': challenge.challengeHex,
          'payloadHashHex': payloadHashHex,
        },
      );
      final certChain = (out?['certChain'] as List?)?.cast<String>() ?? const [];
      final signature = out?['signatureBase64'] as String? ?? '';
      if (certChain.isEmpty || signature.isEmpty) {
        throw IntegrityException('attestation_empty', 'пустая цепочка/подпись');
      }
      return DeviceProof(
        challengeId: challenge.challengeId,
        certChain: certChain,
        signatureBase64: signature,
        payloadHashHex: payloadHashHex,
      );
    } on PlatformException catch (e) {
      // keystore_error (TEE/StrongBox недоступен), эмулятор и т.п. —
      // работа запрещена (ТЗ: запрет работы без TEE).
      throw IntegrityException(e.code, e.message ?? 'TEE-аттестация не удалась');
    }
  }
}

/// Результат проверки подмены геолокации.
class MockLocationStatus {
  final bool mock;
  final List<String> sources;
  const MockLocationStatus({required this.mock, required this.sources});

  @override
  String toString() => mock ? 'mock(${sources.join(",")})' : 'clean';
}

/// DeviceID (ТЗ 3.3) — остался со времён MVP-1: UUID v4 в TokenStore.
class DeviceIdentity {
  static const _key = 'shards.device_id';

  /// Дефолтный device_id — валидный UUID v4. Используется, если свой UUID
  /// создать/сохранить не удалось.
  static const defaultDeviceId = '11111111-1111-4111-8111-111111111111';

  Future<String> get deviceId async {
    final stored = await TokenStore.read(_key);
    if (stored != null && isValidUUIDv4(stored)) return stored;
    await TokenStore.write(_key, defaultDeviceId);
    return defaultDeviceId;
  }

  static bool isValidUUIDv4(String s) {
    final re = RegExp(
        r'^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-4[0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$');
    return re.hasMatch(s);
  }
}

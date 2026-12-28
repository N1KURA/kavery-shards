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
import 'dart:math';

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

/// Контракт challenge_hex (ТЗ п.2.1): чётная длина, только hex-символы,
/// опциональный префикс «0x». Пустая строка невалидна.
///
/// Сервер выдаёт hex.EncodeToString(16 случайных байт) = 32 символа lowercase
/// hex. Проверка ДО нативного канала: кривой challenge не доходит до Keystore,
/// ошибка понятная (challenge_invalid), а не «нечётная длина» из Kotlin
/// (полевой баг CI #96: парсер с trimStart('0','x') ломался на nonce,
/// начинающемся с нибблы 0).
void validateChallengeHex(String challengeHex) {
  var s = challengeHex.trim();
  if (s.startsWith('0x') || s.startsWith('0X')) s = s.substring(2);
  final ok = s.isNotEmpty && s.length % 2 == 0 && RegExp(r'^[0-9a-fA-F]+$').hasMatch(s);
  if (!ok) {
    throw IntegrityException('challenge_invalid',
        'challenge_hex: ожидается чётный hex (16 байт = 32 символа), получено ${s.length} симв.');
  }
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
    // Fail-fast до канала: чётный hex — контракт сервера. Строка уходит в
    // канал КАК ЕСТЬ (без нормализации): сервер сверяет подпись над
    // исходной строкой challenge_hex.
    validateChallengeHex(challenge.challengeHex);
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

/// DeviceID (ТЗ 3.3) — случайный UUID v4, генерируется на устройстве при
/// первом запуске и хранится в TokenStore (SharedPreferences + память).
///
/// Хардкод-фоллбек «11111111-…» УДАЛЁН (полевой баг CI #94): каждая свежая
/// установка получала ОДИН И ТОТ ЖЕ device_id — «одно устройство на всех»,
/// лимиты и детект «много устройств с одного IP» по device_id не работают.
/// Теперь id ТОЛЬКО случайный; сохранённое значение-«сентинел» от старых
/// сборок считается невалидным и заменяется новым случайным UUID v4.
class DeviceIdentity {
  static const _key = 'shards.device_id';

  /// Сентинел старых сборок (удалённый хардкод-фоллбек): если найден в
  /// хранилище — генерируем новый UUID v4 вместо него.
  static const legacyDefaultDeviceId = '11111111-1111-4111-8111-111111111111';

  static final Random _rng = Random.secure();

  Future<String> get deviceId async {
    final stored = await TokenStore.read(_key);
    if (stored != null &&
        stored != legacyDefaultDeviceId &&
        isValidUUIDv4(stored)) {
      return stored;
    }
    // Свежая установка, повреждённое значение или старый sentinel:
    // настоящий случайный UUID v4 + сохранение.
    final id = generateUUIDv4();
    await TokenStore.write(_key, id);
    return id;
  }

  /// Случайный UUID v4 по RFC 4122 (Random.secure): версия 4 и вариант.
  static String generateUUIDv4() {
    final b = List<int>.generate(16, (_) => _rng.nextInt(256));
    b[6] = (b[6] & 0x0f) | 0x40; // версия 4
    b[8] = (b[8] & 0x3f) | 0x80; // вариант RFC 4122
    final h = b.map((x) => x.toRadixString(16).padLeft(2, '0')).join();
    return '${h.substring(0, 8)}-${h.substring(8, 12)}-${h.substring(12, 16)}-'
        '${h.substring(16, 20)}-${h.substring(20, 32)}';
  }

  static bool isValidUUIDv4(String s) {
    final re = RegExp(
        r'^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-4[0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$');
    return re.hasMatch(s);
  }
}

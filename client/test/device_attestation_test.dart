// Тесты TEE-контура честности (ТЗ п.2/п.3/п.10):
//   • checkMockLocation: mock=true → статус с источниками, mock=false → clean;
//   • sensorsAvailable: true/false;
//   • generateKeyAttestation: certChain + signature → DeviceProof с challenge_id;
//   • недоступный Keystore/TEE → IntegrityException (без фоллбеков);
//   • challenge_hex: чётный hex уходит в канал как есть; кривой —
//     challenge_invalid ДО канала (полевой баг CI #96: «нечётная длина»);
//   • DeviceChallenge TTL;
//   • DeviceIdentity: случайный UUID v4 вместо удалённого хардкод-фоллбека
//     «11111111-…» (полевой баг: все установки с одним device_id).
import 'package:flutter/services.dart';

import 'package:flutter_test/flutter_test.dart';
import 'package:kavery_shards/models.dart';
import 'package:kavery_shards/services/device_attestation.dart';
import 'package:kavery_shards/services/token_store.dart';
import 'package:shared_preferences/shared_preferences.dart';

import 'fake_integrity.dart';

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  setUp(() {
    mockIntegrityChannel();
  });
  tearDown(resetIntegrityChannel);

  test('checkMockLocation: чистое устройство', () async {
    final s = await IntegrityChannel.checkMockLocation();
    expect(s.mock, isFalse);
    expect(s.sources, isEmpty);
  });

  test('checkMockLocation: подмена геолокации — mock=true с источниками',
      () async {
    resetIntegrityChannel();
    mockIntegrityChannel(mockLocation: true);
    final s = await IntegrityChannel.checkMockLocation();
    expect(s.mock, isTrue);
    expect(s.sources, contains('appops'));
  });

  test('sensorsAvailable: true на устройстве с датчиками', () async {
    expect(await IntegrityChannel.sensorsAvailable(), isTrue);
  });

  test('generateKeyAttestation: цепочка + подпись → DeviceProof', () async {
    final ch = DeviceChallenge(
      challengeId: 'ch-1',
      challengeHex: testChallengeHex,
      expiresAt: DateTime.now().add(const Duration(seconds: 60)),
    );
    final proof = await IntegrityChannel.generateKeyAttestation(
        challenge: ch, payloadHashHex: 'spawn-1|abc');
    expect(proof.challengeId, 'ch-1');
    expect(proof.certChain.length, 3, reason: 'лист → промежуточный → корень');
    expect(proof.signatureBase64, 'c2лн'.length > 0 ? 'c2лн' : 'c2лн');
    expect(proof.payloadHashHex, 'spawn-1|abc');
    final j = proof.toJson();
    expect(j['challenge_id'], 'ch-1');
    expect((j['cert_chain'] as List).isNotEmpty, isTrue);
  });

  test('generateKeyAttestation: Keystore недоступен → IntegrityException, БЕЗ фоллбека',
      () async {
    resetIntegrityChannel();
    mockIntegrityChannel(keystoreError: 'TEE недоступен');
    final ch = DeviceChallenge(
      challengeId: 'ch-1',
      challengeHex: testChallengeHex,
      expiresAt: DateTime.now().add(const Duration(seconds: 60)),
    );
    await expectLater(
      IntegrityChannel.generateKeyAttestation(challenge: ch),
      throwsA(isA<IntegrityException>()
          .having((e) => e.code, 'code', 'keystore_error')),
    );
  });

  test('challenge_hex: чётный hex с ведущим «0» проходит и уходит в канал КАК ЕСТЬ',
      () async {
    // Регрессия полевого бага CI #96: trimStart('0','x') на Android-стороне
    // срезал ведущие нули → «challenge_hex: нечётная длина» у каждого
    // 16-го challenge. Контракт: клиент передаёт строку БЕЗ изменений
    // (сервер сверяет подпись над исходной строкой), валидна чётная длина.
    final received = <String?>[];
    TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
        .setMockMethodCallHandler(const MethodChannel('kavery/integrity'),
            (call) async {
      if (call.method == 'generateKeyAttestation') {
        received.add(call.arguments['challengeHex'] as String?);
        return {
          'certChain': ['ZGVmLUxlYWY='],
          'signatureBase64': 'c2ln',
        };
      }
      return null;
    });
    const hexLeadingZero =
        '0a1b2c3d4e5f0123456789abcdef0123'; // 32 символа, начинается с «0»
    final ch = DeviceChallenge(
      challengeId: 'ch-0',
      challengeHex: hexLeadingZero,
      expiresAt: DateTime.now().add(const Duration(seconds: 60)),
    );
    final proof = await IntegrityChannel.generateKeyAttestation(challenge: ch);
    expect(received.single, hexLeadingZero,
        reason: 'строка не нормализуется — сервер проверяет подпись над исходной');
    expect(proof.challengeId, 'ch-0');
  });

  test('challenge_hex: нечётная длина / не-hex / пустой → challenge_invalid ДО канала',
      () async {
    var channelCalled = false;
    TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
        .setMockMethodCallHandler(const MethodChannel('kavery/integrity'),
            (call) async {
      if (call.method == 'generateKeyAttestation') {
        channelCalled = true;
        return {
          'certChain': ['ZGVmLUxlYWY='],
          'signatureBase64': 'c2ln',
        };
      }
      return null;
    });
    DeviceChallenge bad(String hexStr) => DeviceChallenge(
          challengeId: 'ch-bad',
          challengeHex: hexStr,
          expiresAt: DateTime.now().add(const Duration(seconds: 60)),
        );
    // Нечётная длина — то, что раньше ломало нативный парсер.
    await expectLater(
      IntegrityChannel.generateKeyAttestation(challenge: bad('abc')),
      throwsA(isA<IntegrityException>()
          .having((e) => e.code, 'code', 'challenge_invalid')),
    );
    // Не-hex символы.
    await expectLater(
      IntegrityChannel.generateKeyAttestation(challenge: bad('zz')),
      throwsA(isA<IntegrityException>()
          .having((e) => e.code, 'code', 'challenge_invalid')),
    );
    // Пустой.
    await expectLater(
      IntegrityChannel.generateKeyAttestation(challenge: bad('')),
      throwsA(isA<IntegrityException>()
          .having((e) => e.code, 'code', 'challenge_invalid')),
    );
    expect(channelCalled, isFalse,
        reason: 'кривой challenge_hex не должен доходить до Keystore');
  });

  test('DeviceChallenge TTL: 60 с, expires_at_ms парсится', () {
    final exp = DateTime.now().add(const Duration(seconds: 60));
    final ch = DeviceChallenge.fromJson({
      'challenge_id': 'ch-2',
      'challenge_hex': testChallengeHex,
      'expires_at_ms': exp.millisecondsSinceEpoch,
    });
    expect(ch.challengeId, 'ch-2');
    expect(ch.challengeHex, testChallengeHex);
    expect(ch.ttlSeconds, inInclusiveRange(55, 60));
  });

  group('DeviceIdentity (device_id)', () {
    setUp(() {
      TokenStore.resetForTests();
      SharedPreferences.setMockInitialValues({});
    });

    test('deviceId: валидный случайный UUID v4, не старый sentinel', () async {
      final id = await DeviceIdentity().deviceId;
      expect(DeviceIdentity.isValidUUIDv4(id), isTrue);
      expect(id, isNot(DeviceIdentity.legacyDefaultDeviceId));
    });

    test('deviceId: сохраняется — повторный вызов вернёт тот же id', () async {
      final di = DeviceIdentity();
      final a = await di.deviceId;
      final b = await di.deviceId;
      expect(a, b);
      expect(await TokenStore.read('shards.device_id'), a);
    });

    test('deviceId: разные «инсталляции» получают разные id', () async {
      final a = await DeviceIdentity().deviceId;
      TokenStore.resetForTests();
      SharedPreferences.setMockInitialValues({});
      final b = await DeviceIdentity().deviceId;
      expect(a, isNot(b));
      expect(DeviceIdentity.isValidUUIDv4(b), isTrue);
    });

    test('deviceId: сохранённый старый sentinel заменяется новым', () async {
      await TokenStore.write(
          'shards.device_id', DeviceIdentity.legacyDefaultDeviceId);
      final id = await DeviceIdentity().deviceId;
      expect(id, isNot(DeviceIdentity.legacyDefaultDeviceId));
      expect(DeviceIdentity.isValidUUIDv4(id), isTrue);
    });
  });
}

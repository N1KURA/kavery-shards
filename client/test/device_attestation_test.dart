// Тесты TEE-контура честности (ТЗ п.2/п.3/п.10):
//   • checkMockLocation: mock=true → статус с источниками, mock=false → clean;
//   • sensorsAvailable: true/false;
//   • generateKeyAttestation: certChain + signature → DeviceProof с challenge_id;
//   • недоступный Keystore/TEE → IntegrityException (без фоллбеков);
//   • DeviceChallenge TTL.
import 'package:flutter_test/flutter_test.dart';
import 'package:kavery_shards/models.dart';
import 'package:kavery_shards/services/device_attestation.dart';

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
    expect(proof.signatureBase64, 'c2ln');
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
}

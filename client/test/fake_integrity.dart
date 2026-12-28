// Общие моки для античит-тестов: MethodChannel «kavery/integrity» (TEE) и
// HTTP-эндпоинты challenge/регистрации.
import 'dart:convert';

import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;

http.Response json(Map<String, dynamic> body, [int code = 200]) =>
    http.Response(jsonEncode(body), code,
        headers: {'content-type': 'application/json'});

/// Мок канала честности: TEE «работает», датчики есть, mock выключен.
/// [mockLocation] — переключатель признака подмены (для негативных тестов);
/// [keystoreError] — Keystore возвращает ошибку (без TEE).
void mockIntegrityChannel({bool mockLocation = false, String? keystoreError}) {
  TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
      .setMockMethodCallHandler(const MethodChannel('kavery/integrity'),
          (call) async {
    switch (call.method) {
      case 'checkMockLocation':
        return {'mock': mockLocation, 'sources': mockLocation ? ['appops'] : []};
      case 'sensorsAvailable':
        return true;
      case 'generateKeyAttestation':
        if (keystoreError != null) {
          throw PlatformException(code: 'keystore_error', message: keystoreError);
        }
        return {
          'certChain': ['ZGVmLUxlYWY=', 'ZGVmLUludGVybWVk=', 'ZGVmLVJvb3Q='],
          'signatureBase64': 'c2ln',
        };
    }
    return null;
  });
}

void resetIntegrityChannel() {
  TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
      .setMockMethodCallHandler(const MethodChannel('kavery/integrity'), null);
}

/// Стандартные HTTP-ответы античит-контракта: device/challenge + register.
http.Response deviceChallengeResponse(String id, String hexStr) => json({
      'challenge_id': id,
      'challenge_hex': hexStr,
      'expires_at_ms': DateTime.now().add(const Duration(seconds: 60))
          .millisecondsSinceEpoch,
    });

http.Response registerResponse(String token) => json({
      'access_token': token,
      'refresh_token': 'refresh-$token',
      'expires_in': 900,
    });

const testChallengeId = 'ch-test-1';
const testChallengeHex =
    'aabbccdd00112233445566778899aabbccdd00112233445566778899aabbccdd';

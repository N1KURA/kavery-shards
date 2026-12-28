// Kavery Shards MVP-1 — модель данных клиента (ТЗ v1.1, раздел 6 +
// античит-модели: DeviceChallenge/AttestationChallenge/TracePoint).
library models;

import 'dart:convert';

/// Точка WGS84.
class GeoPoint {
  final double lat;
  final double lng;
  const GeoPoint({required this.lat, required this.lng});

  factory GeoPoint.fromJson(Map<String, dynamic> j) =>
      GeoPoint(lat: (j['lat'] as num).toDouble(), lng: (j['lng'] as num).toDouble());

  Map<String, dynamic> toJson() => {'lat': lat, 'lng': lng};
}

/// Осколок (GET /api/v1/spawns/*, ТЗ 3.1). Персональный: user_id = владельцу.
class Spawn {
  final String id;
  final GeoPoint point;
  final String seedServerHash;
  final String status;
  final int reward;
  final bool partner;
  final DateTime expiresAt;
  final String userId;

  const Spawn({
    required this.id,
    required this.point,
    required this.seedServerHash,
    required this.status,
    required this.reward,
    required this.partner,
    required this.expiresAt,
    this.userId = '',
  });

  /// TTL в секундах (радар показывает обратный отсчёт).
  int get ttlSeconds => expiresAt.difference(DateTime.now().toUtc()).inSeconds
      .clamp(0, 15 * 60);

  factory Spawn.fromJson(Map<String, dynamic> j) => Spawn(
        id: j['id'] as String,
        point: GeoPoint.fromJson(j['point']),
        seedServerHash: j['seed_server_hash'] as String? ?? '',
        status: j['status'] as String,
        reward: (j['reward'] as num?)?.toInt() ?? 0,
        partner: j['partner'] as bool? ?? false,
        expiresAt: DateTime.parse(j['expires_at'] as String),
        userId: j['user_id'] as String? ?? '',
      );
}

/// Одноразовый challenge для TEE-подписи (POST /api/v1/device/challenge,
/// ТЗ п.2.1/п.9): TTL 60 с, challenge_hex вшивается в AndroidKeyStore.
class DeviceChallenge {
  final String challengeId;
  final String challengeHex;
  final DateTime expiresAt;

  const DeviceChallenge({
    required this.challengeId,
    required this.challengeHex,
    required this.expiresAt,
  });

  int get ttlSeconds => expiresAt.difference(DateTime.now()).inSeconds.clamp(0, 60);

  factory DeviceChallenge.fromJson(Map<String, dynamic> j) => DeviceChallenge(
        challengeId: j['challenge_id'] as String,
        challengeHex: j['challenge_hex'] as String,
        expiresAt:
            DateTime.fromMillisecondsSinceEpoch((j['expires_at_ms'] as num).toInt()),
      );
}

/// Одноразовый challenge аттестации (POST /api/v1/attestations/challenge,
/// ТЗ п.5.1): привязан к user+spawn, сбор трассы стартует ПОСЛЕ его получения.
typedef AttestationChallenge = DeviceChallenge;

/// TEE-доказательство устройства (Android Key Attestation, ТЗ п.2):
/// цепочка X.509 (лист → корень, base64 DER) + подпись challenge.
class DeviceProof {
  final String challengeId;
  final List<String> certChain;
  final String signatureBase64;
  final String payloadHashHex;
  final bool mockDetected;

  const DeviceProof({
    required this.challengeId,
    required this.certChain,
    required this.signatureBase64,
    this.payloadHashHex = '',
    this.mockDetected = false,
  });

  Map<String, dynamic> toJson() => {
        'challenge_id': challengeId,
        'cert_chain': certChain,
        'signature_base64': signatureBase64,
        if (payloadHashHex.isNotEmpty) 'payload_hash_hex': payloadHashHex,
        if (mockDetected) 'mock_detected': true,
      };
}

/// Точка трассы движения (ТЗ п.5): t_ms — монотонное время от старта
/// сбора (0, 250, 500…); серверная модель model.SensorSample.
class TracePoint {
  final int tMs;
  final double lat, lng, accuracyM, accM, gyroM, magM, headingDeg;

  const TracePoint({
    required this.tMs,
    required this.lat,
    required this.lng,
    required this.accuracyM,
    required this.accM,
    required this.gyroM,
    required this.magM,
    required this.headingDeg,
  });

  /// Число в каноническом формате Go encoding/json (кратчайшее представление;
  /// целые — без «.0»). Нужен для trace_hash = SHA256(canonical_json(trace)).
  static String _num(double v) {
    if (v == v.truncateToDouble() && v.abs() < 1e15) {
      return v.toInt().toString();
    }
    return v.toString();
  }

  /// Канонический JSON точки — порядок и имена полей РОВНО как у
  /// json.Marshal(model.SensorSample) на сервере.
  String canonicalJson() =>
      '{"t_ms":$tMs,"lat":${_num(lat)},"lng":${_num(lng)},"accuracy_m":${_num(accuracyM)},"acc_m":${_num(accM)},"gyro_m":${_num(gyroM)},"mag_m":${_num(magM)},"heading_deg":${_num(headingDeg)}}';

  Map<String, dynamic> toJson() => {
        't_ms': tMs,
        'lat': lat,
        'lng': lng,
        'accuracy_m': accuracyM,
        'acc_m': accM,
        'gyro_m': gyroM,
        'mag_m': magM,
        'heading_deg': headingDeg,
      };
}

/// SHA256(canonical_json(sensor_trace)) — та же функция, что на сервере
/// (attestation.TraceHash). Канонический JSON собирается вручную, чтобы
/// формат чисел совпадал байт-в-байт.
String traceHashOf(List<TracePoint> trace) {
  final buf = StringBuffer('[');
  for (var i = 0; i < trace.length; i++) {
    if (i > 0) buf.write(',');
    buf.write(trace[i].canonicalJson());
  }
  buf.write(']');
  final bytes = utf8.encode(buf.toString());
  return sha256Hex(bytes);
}

/// Чистая Dart-реализация SHA-256 (без внешних пакетов — pubspec не тянет
/// платформенных зависимостей).
String sha256Hex(List<int> data) {
  const k = [
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1,
    0x923f82a4, 0xab1c5ed5, 0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3,
    0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174, 0xe49b69c1, 0xefbe4786,
    0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147,
    0x06ca6351, 0x14292967, 0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13,
    0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85, 0xa2bfe8a1, 0xa81a664b,
    0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a,
    0x5b9cca4f, 0x682e6ff3, 0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208,
    0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
  ];
  final h = <int>[
    0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
    0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
  ];
  // Предобработка: padding.
  final bitLen = data.length * 8;
  final padded = List<int>.from(data)..add(0x80);
  while (padded.length % 64 != 56) {
    padded.add(0);
  }
  for (var i = 7; i >= 0; i--) {
    padded.add((bitLen >> (i * 8)) & 0xFF);
  }
  int rotr(int x, int n) => ((x >> n) | (x << (32 - n))) & 0xFFFFFFFF;
  for (var block = 0; block < padded.length; block += 64) {
    final w = List<int>.filled(64, 0);
    for (var t = 0; t < 16; t++) {
      w[t] = (padded[block + t * 4] << 24) |
          (padded[block + t * 4 + 1] << 16) |
          (padded[block + t * 4 + 2] << 8) |
          padded[block + t * 4 + 3];
    }
    for (var t = 16; t < 64; t++) {
      final s0 = rotr(w[t - 15], 7) ^ rotr(w[t - 15], 18) ^ (w[t - 15] >> 3);
      final s1 = rotr(w[t - 2], 17) ^ rotr(w[t - 2], 19) ^ (w[t - 2] >> 10);
      w[t] = (w[t - 16] + s0 + w[t - 7] + s1) & 0xFFFFFFFF;
    }
    var a = h[0], b = h[1], c = h[2], d = h[3];
    var e = h[4], f = h[5], g = h[6], hh = h[7];
    for (var t = 0; t < 64; t++) {
      final s1 = rotr(e, 6) ^ rotr(e, 11) ^ rotr(e, 25);
      final ch = (e & f) ^ ((~e & 0xFFFFFFFF) & g);
      final temp1 = (hh + s1 + ch + k[t] + w[t]) & 0xFFFFFFFF;
      final s0 = rotr(a, 2) ^ rotr(a, 13) ^ rotr(a, 22);
      final maj = (a & b) ^ (a & c) ^ (b & c);
      final temp2 = (s0 + maj) & 0xFFFFFFFF;
      hh = g;
      g = f;
      f = e;
      e = (d + temp1) & 0xFFFFFFFF;
      d = c;
      c = b;
      b = a;
      a = (temp1 + temp2) & 0xFFFFFFFF;
    }
    h[0] = (h[0] + a) & 0xFFFFFFFF;
    h[1] = (h[1] + b) & 0xFFFFFFFF;
    h[2] = (h[2] + c) & 0xFFFFFFFF;
    h[3] = (h[3] + d) & 0xFFFFFFFF;
    h[4] = (h[4] + e) & 0xFFFFFFFF;
    h[5] = (h[5] + f) & 0xFFFFFFFF;
    h[6] = (h[6] + g) & 0xFFFFFFFF;
    h[7] = (h[7] + hh) & 0xFFFFFFFF;
  }
  return h.map((x) => x.toRadixString(16).padLeft(8, '0')).join();
}

/// Игрок (GET /api/v1/me).
class Profile {
  final String id;
  final int balance; // нит (1 монета = 1e6)
  final int reputation;
  final int radarRadiusM;
  final String kaveryAddress; // «0x» + 40 hex — для будущих выплат
  final bool shadowBan;

  const Profile({
    required this.id,
    required this.balance,
    required this.reputation,
    required this.radarRadiusM,
    this.kaveryAddress = '',
    this.shadowBan = false,
  });

  String get balanceCoins => (balance / 1e6).toStringAsFixed(2);

  factory Profile.fromJson(Map<String, dynamic> j) => Profile(
        id: j['id'] as String,
        balance: (j['balance'] as num?)?.toInt() ?? 0,
        reputation: (j['reputation'] as num?)?.toInt() ?? 100,
        radarRadiusM: ((j['settings'] as Map<String, dynamic>?)?['radar_radius_m'] as num?)?.toInt() ?? 300,
        kaveryAddress: j['kavery_address'] as String? ?? '',
        shadowBan: j['shadow_ban'] as bool? ?? false,
      );
}

/// Формат адреса Kavery: «0x» + ровно 40 hex-символов.
/// Приватный ключ в приложение не вводится — только публичный адрес.
bool isValidKaveryAddress(String s) {
  if (s.length != 42 || !s.startsWith('0x')) return false;
  final hex = s.substring(2);
  for (final c in hex.split('')) {
    final ok =
        (c.compareTo('0') >= 0 && c.compareTo('9') <= 0) ||
            (c.compareTo('a') >= 0 && c.compareTo('f') <= 0) ||
            (c.compareTo('A') >= 0 && c.compareTo('F') <= 0);
    if (!ok) return false;
  }
  return hex.isNotEmpty;
}

/// Батч фиксации (GET /api/v1/chain/batches, ТЗ 3.7).
class Batch {
  final int id;
  final String merkleRoot;
  final String txId;
  final int? blockHeight;
  final int count;

  const Batch({
    required this.id,
    required this.merkleRoot,
    required this.txId,
    required this.blockHeight,
    required this.count,
  });

  factory Batch.fromJson(Map<String, dynamic> j) => Batch(
        id: (j['id'] as num).toInt(),
        merkleRoot: j['merkle_root'] as String,
        txId: j['tx_id'] as String? ?? '',
        blockHeight: (j['block_height'] as num?)?.toInt(),
        count: (j['attestations_count'] as num?)?.toInt() ?? 0,
      );
}

/// Кооп-цель сезона (GET /api/v1/season/goal, ТЗ 4.1 п.5).
/// Контракт ответа: {"goal", "collected", "me"}.
class SeasonGoal {
  final int goal;
  final int collected;
  final int me;

  const SeasonGoal({
    required this.goal,
    required this.collected,
    required this.me,
  });

  factory SeasonGoal.fromJson(Map<String, dynamic> j) => SeasonGoal(
        goal: (j['goal'] as num?)?.toInt() ?? 1000,
        collected: (j['collected'] as num?)?.toInt() ?? 0,
        me: (j['me'] as num?)?.toInt() ?? 0,
      );
}

/// События WebSocket (ТЗ 3.6).
enum WsEventType { spawnNew, spawnExpired, spawnClaimed, balanceUpdate, batchIncluded, unknown }

class WsEvent {
  final WsEventType type;
  final Map<String, dynamic> payload;

  WsEvent(this.type, this.payload);

  factory WsEvent.fromJson(Map<String, dynamic> j) {
    final t = j['type'] as String? ?? '';
    final p = (j['payload'] as Map<String, dynamic>?) ?? {};
    switch (t) {
      case 'spawn:new':
        return WsEvent(WsEventType.spawnNew, p);
      case 'spawn:expired':
        return WsEvent(WsEventType.spawnExpired, p);
      case 'spawn:claimed':
        return WsEvent(WsEventType.spawnClaimed, p);
      case 'balance:update':
        return WsEvent(WsEventType.balanceUpdate, p);
      case 'batch:included':
        return WsEvent(WsEventType.batchIncluded, p);
      default:
        return WsEvent(WsEventType.unknown, p);
    }
  }
}

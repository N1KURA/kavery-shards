// Kavery Shards MVP-1 — модель данных клиента (ТЗ v1.1, раздел 6).
library models;

/// Точка WGS84.
class GeoPoint {
  final double lat;
  final double lng;
  const GeoPoint({required this.lat, required this.lng});

  factory GeoPoint.fromJson(Map<String, dynamic> j) =>
      GeoPoint(lat: (j['lat'] as num).toDouble(), lng: (j['lng'] as num).toDouble());

  Map<String, dynamic> toJson() => {'lat': lat, 'lng': lng};
}

/// Осколок (GET /api/v1/spawns/*, ТЗ 3.1).
class Spawn {
  final String id;
  final GeoPoint point;
  final String seedServerHash;
  final String status;
  final int reward;
  final bool partner;
  final DateTime expiresAt;

  const Spawn({
    required this.id,
    required this.point,
    required this.seedServerHash,
    required this.status,
    required this.reward,
    required this.partner,
    required this.expiresAt,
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
      );
}

/// Точка сенсорной трассы (ТЗ 3.2 п.5, model.SensorSample сервера).
class SensorSample {
  final double t; // сек от начала трассы
  final double lat, lng;
  final double accM, gyroM, magM, heading;

  SensorSample({
    required this.t,
    required this.lat,
    required this.lng,
    required this.accM,
    required this.gyroM,
    required this.magM,
    required this.heading,
  });

  Map<String, dynamic> toJson() => {
        't': t, 'lat': lat, 'lng': lng,
        'acc_m': accM, 'gyro_m': gyroM, 'mag_m': magM, 'heading': heading,
      };
}

/// Игрок (GET /api/v1/me).
class Profile {
  final String id;
  final int balance; // нит (1 монета = 1e6)
  final int reputation;
  final int radarRadiusM;
  final String kaveryAddress; // «0x» + 40 hex — для будущих выплат

  const Profile({
    required this.id,
    required this.balance,
    required this.reputation,
    required this.radarRadiusM,
    this.kaveryAddress = '',
  });

  String get balanceCoins => (balance / 1e6).toStringAsFixed(2);

  factory Profile.fromJson(Map<String, dynamic> j) => Profile(
        id: j['id'] as String,
        balance: (j['balance'] as num?)?.toInt() ?? 0,
        reputation: (j['reputation'] as num?)?.toInt() ?? 100,
        radarRadiusM: ((j['settings'] as Map<String, dynamic>?)?['radar_radius_m'] as num?)?.toInt() ?? 300,
        kaveryAddress: j['kavery_address'] as String? ?? '',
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
/// collected — сколько аттестаций город собрал всего (все принятые,
/// кроме rejected); goal — цель сезона (SEASON_GOAL, по умолчанию 1000);
/// me — сколько из них у этого игрока («всего аттестаций в батчах»
/// в профиле — без пагинации /chain/batches). Контракт ответа сервера:
/// {"goal", "collected", "me"}.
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

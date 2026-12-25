// API-клиент MVP-1 (ТЗ v1.1, раздел 6). Все вызовы /api/v1/*.
import 'dart:async';
import 'dart:convert';

import 'package:http/http.dart' as http;

import '../models.dart';

class ApiException implements Exception {
  final int statusCode;
  final String message;
  ApiException(this.statusCode, this.message);

  @override
  String toString() => 'ApiException($statusCode): $message';
}

/// Доступ к API из глубины экранов без контекста.
class ApiClientHolder {
  static ApiClient? instance;
}

class ApiClient {
  final String baseUrl; // например https://shards.example.com
  final http.Client _http = http.Client();

  String? _access;
  String? _refresh;
  DateTime _accessExp = DateTime.fromMillisecondsSinceEpoch(0);
  final _refreshController = StreamController<String>.broadcast();

  ApiClient({required this.baseUrl});

  String? get accessToken => _access;

  /// Поток событий «нужен новый access» (для WS-переподключения).
  Stream<String> get onAccessRefreshed => _refreshController.stream;

  // ── Auth (ТЗ 3.3) ──

  Future<void> register(String deviceId, String deviceAttestation) async {
    final out = await _call('POST', '/api/v1/auth/register', body: {
      'device_id': deviceId,
      'device_attestation': deviceAttestation,
    });
    _applyTokens(out);
  }

  Future<void> refresh() async {
    final out = await _call('POST', '/api/v1/auth/refresh',
        body: {'refresh_token': _refresh});
    _applyTokens(out);
  }

  void _applyTokens(Map<String, dynamic> out) {
    _access = out['access_token'] as String?;
    _refresh = out['refresh_token'] as String?;
    final exp = (out['expires_in'] as num?)?.toInt() ?? 900;
    _accessExp = DateTime.now().add(Duration(seconds: exp - 30));
    if (_access != null) _refreshController.add(_access!);
  }

  Future<String> _token() async {
    if (_access == null) throw ApiException(401, 'нет сессии');
    if (DateTime.now().isAfter(_accessExp)) await refresh();
    return _access!;
  }

  // ── User (ТЗ 3.4) ──

  Future<Profile> me() async {
    final out = await _call('GET', '/api/v1/me');
    return Profile.fromJson(out);
  }

  Future<Profile> updateSettings({required int radarRadiusM}) async {
    final out = await _call('PATCH', '/api/v1/me/settings',
        body: {'radar_radius_m': radarRadiusM});
    return Profile.fromJson(out);
  }

  // ── Spawns (ТЗ 3.1, 6) ──

  /// Сканирование: сервер прогоняет алгоритм спавна для игрока в точке.
  Future<Spawn?> scan({required GeoPoint at}) async {
    final out = await _call('POST', '/api/v1/spawns/scan',
        body: {'lat': at.lat, 'lng': at.lng}, allowConflict: true);
    if (out.isEmpty) return null; // 409: лимит/нет кандидатов — норма (ТЗ 13)
    return Spawn.fromJson(out);
  }

  Future<List<Spawn>> nearby({required GeoPoint at, double radius = 500}) async {
    final out = await _call(
        'GET', '/api/v1/spawns/nearby?lat=${at.lat}&lng=${at.lng}&radius=$radius');
    final list = (out['spawns'] as List?) ?? const [];
    return list.map((e) => Spawn.fromJson(e as Map<String, dynamic>)).toList();
  }

  Future<Map<String, dynamic>> verifySpawn(String spawnId) =>
      _call('GET', '/api/v1/spawns/$spawnId/verify');

  // ── Attestations (ТЗ 3.2, 6) ──

  Future<Map<String, dynamic>> attest({
    required String spawnId,
    required GeoPoint point,
    required String deviceAttestation,
    required List<Map<String, dynamic>> sensorTrace,
  }) async {
    return _call('POST', '/api/v1/attestations', body: {
      'spawn_id': spawnId,
      'timestamp': DateTime.now().millisecondsSinceEpoch,
      'point': point.toJson(),
      'device_attestation': deviceAttestation,
      'sensor_trace': sensorTrace,
    });
  }

  // ── Chain (ТЗ 6) ──

  Future<List<Batch>> batches({int limit = 20}) async {
    final out = await _call('GET', '/api/v1/chain/batches?limit=$limit');
    final list = (out['batches'] as List?) ?? const [];
    return list.map((e) => Batch.fromJson(e as Map<String, dynamic>)).toList();
  }

  // ── общий механизм ──

  Future<Map<String, dynamic>> _call(
    String method,
    String path, {
    Map<String, dynamic>? body,
    bool allowConflict = false,
  }) async {
    final token = await _token();
    final uri = Uri.parse('$baseUrl$path');
    final req = http.Request(method, uri)
      ..headers['Authorization'] = 'Bearer $token'
      ..headers['Content-Type'] = 'application/json';
    if (body != null) req.body = jsonEncode(body);
    final resp = await _http.send(req);
    final text = await resp.stream.bytesToString();
    if (resp.statusCode >= 200 && resp.statusCode < 300) {
      return text.isEmpty ? <String, dynamic>{} : jsonDecode(text) as Map<String, dynamic>;
    }
    if (resp.statusCode == 409 && allowConflict) return <String, dynamic>{};
    String msg = 'HTTP ${resp.statusCode}';
    try {
      msg = ((jsonDecode(text) as Map<String, dynamic>)['error'] as String?) ?? msg;
    } catch (_) {}
    throw ApiException(resp.statusCode, msg);
  }
}

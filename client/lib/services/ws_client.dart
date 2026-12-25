// WebSocket-клиент MVP-1 (ТЗ 3.6): WSS /ws, JWT в handshake,
// события spawn:new / spawn:expired / spawn:claimed / balance:update /
// batch:included. Автопереподключение с бэкоффом.
import 'dart:async';
import 'dart:convert';

import 'package:web_socket_channel/web_socket_channel.dart';

import '../models.dart';

class WsClient {
  final String wsUrl; // wss://host/ws
  final String Function() tokenProvider;

  WebSocketChannel? _channel;
  Timer? _reconnect;
  int _backoffSec = 1;
  final _events = StreamController<WsEvent>.broadcast();
  bool _closed = false;

  WsClient({required this.wsUrl, required this.tokenProvider});

  Stream<WsEvent> get events => _events.stream;

  void connect() {
    if (_closed) return;
    final token = tokenProvider();
    final uri = Uri.parse('$wsUrl?token=$token');
    _channel = WebSocketChannel.connect(uri);
    _channel!.stream.listen(
      (data) {
        try {
          _events.add(WsEvent.fromJson(jsonDecode(data as String) as Map<String, dynamic>));
        } catch (_) {/* посторонний кадр — игнор */}
      },
      onDone: _scheduleReconnect,
      onError: (_) => _scheduleReconnect,
    );
    _backoffSec = 1;
  }

  void _scheduleReconnect() {
    if (_closed) return;
    _reconnect?.cancel();
    _reconnect = Timer(Duration(seconds: _backoffSec), () {
      _backoffSec = (_backoffSec * 2).clamp(1, 60);
      connect();
    });
  }

  void dispose() {
    _closed = true;
    _reconnect?.cancel();
    _channel?.sink.close();
    _events.close();
  }
}

// Профиль MVP-1 (ТЗ 4.1): баланс, аттестации, репутация, настройки,
// история + кооп-цель сезона (без лидербордов, ТЗ 1.2) + батчи цепи (ТЗ 6).
// Плюс адрес сервера Shards (secure storage; смена → перезапуск сессии).
import 'package:flutter/material.dart';

import '../main.dart';
import '../models.dart';
import '../services/api_client.dart';
import '../services/server_config.dart';

class ProfileScreen extends StatefulWidget {
  const ProfileScreen({super.key});

  @override
  State<ProfileScreen> createState() => _ProfileScreenState();
}

class _ProfileScreenState extends State<ProfileScreen> {
  Profile? _profile;
  List<Batch> _batches = const [];
  String? _error;
  ServerConfig? _cfg;

  @override
  void initState() {
    super.initState();
    _load();
  }

  Future<void> _load() async {
    _cfg = await ServerConfig.load();
    final api = ApiClientHolder.instance!;
    try {
      final p = await api.me();
      final b = await api.batches(limit: 20);
      if (!mounted) return;
      setState(() { _profile = p; _batches = b; _error = null; });
    } catch (e) {
      if (!mounted) return;
      setState(() => _error = '$e');
    }
  }

  /// Диалог смены адреса сервера. Сохранение/сброс → перезапуск сессии,
  /// чтобы REST и WS сразу пошли на новый адрес.
  Future<void> _editServer(BuildContext context) async {
    final cfg = _cfg;
    if (cfg == null) return;
    final ctl = TextEditingController(text: cfg.httpUrl);
    String? error;
    final changed = await showDialog<bool>(
      context: context,
      builder: (dialogCtx) => StatefulBuilder(
        builder: (dialogCtx, setDialogState) => AlertDialog(
          title: const Text('Сервер Shards'),
          content: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              Text('Действующий: ${cfg.httpUrl} (${cfg.source})\nWS: ${cfg.wsUrl}',
                  style: Theme.of(dialogCtx).textTheme.bodySmall),
              const SizedBox(height: 12),
              TextField(
                controller: ctl,
                keyboardType: TextInputType.url,
                enableSuggestions: false,
                autocorrect: false,
                decoration: InputDecoration(
                  labelText: 'Новый адрес (http://IP:8080)',
                  border: const OutlineInputBorder(),
                  errorText: error,
                ),
              ),
            ],
          ),
          actions: [
            TextButton(
              onPressed: () async {
                await cfg.reset();
                if (dialogCtx.mounted) Navigator.of(dialogCtx).pop(true);
              },
              child: const Text('Сбросить'),
            ),
            TextButton(
              onPressed: () => Navigator.of(dialogCtx).pop(false),
              child: const Text('Отмена'),
            ),
            FilledButton(
              onPressed: () async {
                final url = ServerConfig.normalizeHttp(ctl.text);
                if (url == null) {
                  setDialogState(() => error =
                      'Нужен адрес http://IP:8080 (ws:// не нужен — вычисляется сам)');
                  return;
                }
                await cfg.save(url);
                if (dialogCtx.mounted) Navigator.of(dialogCtx).pop(true);
              },
              child: const Text('Сохранить'),
            ),
          ],
        ),
      ),
    );
    if (changed == true && context.mounted) {
      RestartWidget.restartApp(context);
    }
  }

  @override
  Widget build(BuildContext context) {
    final p = _profile;
    return Scaffold(
      appBar: AppBar(title: const Text('Профиль')),
      body: p == null
          ? Center(child: _error != null ? Text(_error!) : const CircularProgressIndicator())
          : ListView(
              padding: const EdgeInsets.all(16),
              children: [
                Card(
                  child: ListTile(
                    leading: const Icon(Icons.account_balance_wallet),
                    title: Text('${p.balanceCoins} монет'),
                    subtitle: Text('репутация ${p.reputation} · всего аттестаций в батчах: ${_batches.fold<int>(0, (s, b) => s + b.count)}'),
                  ),
                ),
                const SizedBox(height: 12),
                // Кооп-цель сезона (ТЗ 4.1 п.5): «Город собрал X / 1000».
                Card(
                  child: Padding(
                    padding: const EdgeInsets.all(16),
                    child: Column(crossAxisAlignment: CrossAxisAlignment.start, children: [
                      Text('Кооп-цель сезона', style: Theme.of(context).textTheme.titleMedium),
                      const SizedBox(height: 8),
                      const Text('Город собрал 0 / 1000 осколков'),
                      const SizedBox(height: 8),
                      const LinearProgressIndicator(value: 0),
                    ]),
                  ),
                ),
                const SizedBox(height: 12),
                Text('Настройки', style: Theme.of(context).textTheme.titleMedium),
                ListTile(
                  leading: const Icon(Icons.radar),
                  title: Text('Радиус радара: ${p.radarRadiusM} м'),
                  subtitle: Slider(
                    value: p.radarRadiusM.toDouble(),
                    min: 200, max: 500, divisions: 6, // ТЗ 3.4: 200–500 м
                    label: '${p.radarRadiusM} м',
                    onChanged: (v) async {
                      final updated = await ApiClientHolder.instance!.updateSettings(radarRadiusM: v.round());
                      setState(() => _profile = updated);
                    },
                  ),
                ),
                // Адрес сервера Shards: вводится здесь или в онбординге,
                // хранится в secure storage, WS вычисляется автоматически.
                ListTile(
                  leading: const Icon(Icons.dns),
                  title: const Text('Сервер Shards'),
                  subtitle: Text(_cfg == null
                      ? 'загрузка…'
                      : '${_cfg!.httpUrl} (${_cfg!.source})'),
                  onTap: () => _editServer(context),
                ),
                const SizedBox(height: 12),
                Text('Батчи фиксации в Kavery', style: Theme.of(context).textTheme.titleMedium),
                for (final b in _batches)
                  ListTile(
                    leading: const Icon(Icons.link),
                    title: Text('батч #${b.id} · ${b.count} аттестаций'),
                    subtitle: Text('root ${b.merkleRoot.substring(0, 12)}… · блок ${b.blockHeight ?? "—"}'),
                  ),
              ],
            ),
    );
  }
}

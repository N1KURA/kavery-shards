// Профиль MVP-1 (ТЗ 4.1): баланс, аттестации, репутация, настройки,
// история + кооп-цель сезона (без лидербордов, ТЗ 1.2) + батчи цепи (ТЗ 6).
// Плюс ID игрока, адрес кошелька Kavery (привязка через PATCH /me/wallet;
// приватный ключ НЕ вводится) и адрес сервера Shards.
//
// Финальный список п.6: таймаут 5 с, перехват ошибок, текст ошибки и кнопка
// «Повторить» — никакого бесконечного спиннера.
//
// Правки:
//   • кооп-цель «Город собрал X / N» — реальные данные GET /api/v1/season/goal
//     (до этого был захардкожен «0 / 1000» и нулевой прогресс);
//   • «всего аттестаций в батчах» — из поля me того же эндпоинта:
//     полный счёт БЕЗ пагинации /chain/batches, обновляется при каждом
//     открытии профиля и по pull-to-refresh (раньше показывалось устаревшее).
import 'dart:async';

import 'package:flutter/material.dart';

import '../main.dart';
import '../models.dart';
import '../services/api_client.dart';
import '../services/server_config.dart';

const profileTimeout = Duration(seconds: 5);

class ProfileScreen extends StatefulWidget {
  const ProfileScreen({super.key});

  @override
  State<ProfileScreen> createState() => _ProfileScreenState();
}

class _ProfileScreenState extends State<ProfileScreen> {
  Profile? _profile;
  List<Batch> _batches = const [];
  SeasonGoal? _season; // кооп-цель сезона + полный счёт аттестаций игрока
  String? _error;
  bool _loading = false;
  ServerConfig? _cfg;

  @override
  void initState() {
    super.initState();
    _load();
  }

  Future<void> _load() async {
    setState(() {
      _loading = true;
      _error = null;
    });
    try {
      final api = ApiClientHolder.instance;
      if (api == null) {
        throw ApiException(401, 'сессия ещё не готова — вернитесь на радар');
      }
      final cfg = await ServerConfig.load();
      final p = await api.me().timeout(profileTimeout);
      final b = await api.batches(limit: 20).timeout(profileTimeout);
      // Кооп-цель сезона: если сервер старый и /season/goal нет — профиль
      // всё равно откроется (цель считается по батчам как раньше).
      SeasonGoal? season;
      try {
        season = await api.seasonGoal().timeout(profileTimeout);
      } catch (_) {/* /season/goal недоступен — не валим профиль */}
      if (!mounted) return;
      setState(() {
        _profile = p;
        _batches = b;
        _season = season;
        _cfg = cfg;
        _error = null;
        _loading = false;
      });
    } catch (e) {
      if (!mounted) return;
      setState(() {
        _error = e is TimeoutException
            ? 'Сервер не ответил за ${profileTimeout.inSeconds} с'
            : '$e';
        _loading = false;
      });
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

  /// Диалог привязки адреса кошелька Kavery («0x» + 40 hex).
  /// Сохранение: PATCH /api/v1/me/wallet + локальное хранилище (чтобы адрес
  /// уходил при перерегистрации). Приватный ключ в приложение НЕ вводится.
  Future<void> _editWallet(BuildContext context) async {
    final api = ApiClientHolder.instance;
    if (api == null) return;
    final p = _profile;
    final ctl = TextEditingController(text: p?.kaveryAddress ?? '');
    String? error;
    final saved = await showDialog<bool>(
      context: context,
      builder: (dialogCtx) => StatefulBuilder(
        builder: (dialogCtx, setDialogState) => AlertDialog(
          title: const Text('Адрес Kavery'),
          content: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              const Text('Только публичный адрес (0x + 40 hex) для будущих '
                  'выплат монет. Приватный ключ вводить нельзя — он остаётся '
                  'в твоём кошельке.',
                  style: TextStyle(fontSize: 13)),
              const SizedBox(height: 12),
              TextField(
                controller: ctl,
                enableSuggestions: false,
                autocorrect: false,
                decoration: InputDecoration(
                  labelText: 'Адрес Kavery (0x…)',
                  hintText: '0x + 40 hex-символов',
                  border: const OutlineInputBorder(),
                  errorText: error,
                ),
              ),
            ],
          ),
          actions: [
            TextButton(
              onPressed: () => Navigator.of(dialogCtx).pop(false),
              child: const Text('Отмена'),
            ),
            FilledButton(
              onPressed: () async {
                final addr = ctl.text.trim();
                // Пустое поле = отвязать адрес? Нет: пустое значение —
                // «не привязывать», для отвязки адрес не предусмотрен.
                if (!isValidKaveryAddress(addr)) {
                  setDialogState(() =>
                      error = 'Формат: 0x + 40 hex-символов (0-9, a-f, A-F)');
                  return;
                }
                try {
                  final updated = await api.setWallet(addr).timeout(profileTimeout);
                  await api.saveKaveryAddress(addr);
                  if (dialogCtx.mounted) Navigator.of(dialogCtx).pop(true);
                  _profile = updated;
                } catch (e) {
                  setDialogState(() => error = '$e');
                }
              },
              child: const Text('Сохранить'),
            ),
          ],
        ),
      ),
    );
    if (saved == true && mounted) {
      setState(() {}); // обновить карточку профиля
    }
  }

  @override
  Widget build(BuildContext context) {
    final p = _profile;
    Widget body;
    if (_loading && p == null) {
      // Спиннер только пока идёт загрузка — максимум 5 с (таймаут выше).
      body = const Center(child: CircularProgressIndicator());
    } else if (p == null) {
      // Нет данных: текст ошибки + «Повторить». Вечного спиннера не бывает.
      body = Center(
        child: Padding(
          padding: const EdgeInsets.all(24),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              const Icon(Icons.cloud_off, size: 48, color: Colors.redAccent),
              const SizedBox(height: 12),
              Text(_error ?? 'неизвестная ошибка',
                  textAlign: TextAlign.center,
                  style: const TextStyle(color: Colors.redAccent, fontSize: 13)),
              const SizedBox(height: 16),
              OutlinedButton.icon(
                onPressed: _load,
                icon: const Icon(Icons.refresh),
                label: const Text('Повторить'),
              ),
            ],
          ),
        ),
      );
    } else {
      final season = _season;
      // «Всего аттестаций в батчах»: полный счёт из /season/goal (поле me —
      // без пагинации); если эндпоинт недоступен — сумма по загруженным
      // батчам, как раньше. p — уже non-null (проверки выше), не затеняем.
      final totalAttestations =
          season?.me ?? _batches.fold<int>(0, (s, b) => s + b.count);
      body = RefreshIndicator(
        onRefresh: _load, // pull-to-refresh: обновить всё при открытии/встряске
        child: ListView(
        physics: const AlwaysScrollableScrollPhysics(),
        padding: const EdgeInsets.all(16),
        children: [
          if (_error != null)
            Padding(
              padding: const EdgeInsets.only(bottom: 12),
              child: Text('Ошибка обновления: $_error (данные на ${_cfg?.httpUrl ?? '—'})',
                  style: const TextStyle(color: Colors.amberAccent, fontSize: 12)),
            ),
          Card(
            child: Padding(
              padding: const EdgeInsets.all(16),
              child: Column(crossAxisAlignment: CrossAxisAlignment.start, children: [
                Text('${p.balanceCoins} монет',
                    style: Theme.of(context).textTheme.titleLarge),
                const SizedBox(height: 4),
                Text('репутация ${p.reputation} · всего аттестаций в батчах: $totalAttestations'),
                const Divider(height: 20),
                Text('ID игрока: ${p.id}',
                    style: Theme.of(context).textTheme.bodySmall),
                const SizedBox(height: 8),
                // user_id дублируем крупно: его спрашивают при разборе пилота.
                Text('user_id: ${p.id}',
                    style: Theme.of(context).textTheme.bodySmall
                        ?.copyWith(color: Colors.white54)),
                const SizedBox(height: 8),
                ListTile(
                  contentPadding: EdgeInsets.zero,
                  leading: const Icon(Icons.account_balance_wallet_outlined),
                  title: Text(p.kaveryAddress.isEmpty
                      ? 'Адрес Kavery: не привязан'
                      : 'Адрес Kavery: ${p.kaveryAddress}'),
                  subtitle: const Text('нажми, чтобы привязать/изменить (0x + 40 hex)'),
                  onTap: () => _editWallet(context),
                ),
              ]),
            ),
          ),
          const SizedBox(height: 12),
          // Кооп-цель сезона (ТЗ 4.1 п.5): «Город собрал X / N» — реальные
          // данные /season/goal, обновляются при каждом открытии профиля
          // (раньше стоял захардкоженный «0 / 1000» — цель не росла).
          Card(
            child: Padding(
              padding: const EdgeInsets.all(16),
              child: Column(crossAxisAlignment: CrossAxisAlignment.start, children: [
                Text('Кооп-цель сезона', style: Theme.of(context).textTheme.titleMedium),
                const SizedBox(height: 8),
                Text('Город собрал ${season?.collected ?? 0} / ${season?.goal ?? 1000} осколков'),
                const SizedBox(height: 8),
                LinearProgressIndicator(
                  value: (season == null || season.goal <= 0)
                      ? null
                      : ((season.collected / season.goal).clamp(0.0, 1.0)),
                ),
              ]),
            ),
          ),
          const SizedBox(height: 12),
          Text('Настройки', style: Theme.of(context).textTheme.titleMedium),
          ListTile(
            leading: const Icon(Icons.radar),
            title: Text('Радиус радара: ${p.radarRadiusM} м'),
            subtitle: Slider(
              value: p.radarRadiusM.toDouble().clamp(200, 500),
              min: 200, max: 500, divisions: 6, // ТЗ 3.4: 200–500 м
              label: '${p.radarRadiusM} м',
              onChanged: (v) async {
                final messenger = ScaffoldMessenger.of(context);
                try {
                  final updated = await ApiClientHolder.instance
                      ?.updateSettings(radarRadiusM: v.round())
                      .timeout(profileTimeout);
                  if (updated != null) setState(() => _profile = updated);
                } catch (e) {
                  messenger.showSnackBar(
                      SnackBar(content: Text('Радиус не сохранён: $e')));
                }
              },
            ),
          ),
          // Адрес сервера Shards: вводится здесь, хранится в SharedPreferences,
          // WS вычисляется автоматически. Онбординг-поле необязательно.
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
    return Scaffold(
      appBar: AppBar(title: const Text('Профиль'), actions: [
        IconButton(
          tooltip: 'Повторить',
          icon: const Icon(Icons.refresh),
          onPressed: _loading ? null : _load,
        ),
      ]),
      body: body,
    );
  }
}

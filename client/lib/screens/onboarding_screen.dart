// Онбординг MVP-1 (ТЗ 4.1): 4 слайда — что это, безопасность, анонимность,
// адрес сервера Shards. НЕ блокирует запуск (финальный список п.1):
// приложение открывает радар сразу, онбординг доступен из радара
// (кнопка «Инструкция»). Поле адреса сервера можно оставить ПУСТЫМ —
// тогда действует сохранённый адрес или дефолт пилота.
// Поле «Адрес Kavery (0x…)» — необязательное; пустое значение не ломает
// регистрацию и радар, привязать можно позже в профиле.
// Приватный ключ Kavery в приложение НЕ вводится.
//
// Правки:
//   • слайд «Сервер» скроллится (fix BOTTOM OVERFLOWED BY 7.6 PIXELS
//     на низких экранах — контент больше не вылезает за разметку);
//   • поле адреса Kavery защищено фильтром ввода: клавиатура/автокоррекция
//     не могут вставить или подменить символ — сохраняется ПОЛНЫЙ
//     «0x» + 40 hex (42 символа) без обрезки (валидация на 42 не менялась).
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:geolocator/geolocator.dart';

import '../main.dart';
import '../models.dart';
import '../services/api_client.dart';
import '../services/server_config.dart';
import '../services/token_store.dart';

class OnboardingScreen extends StatefulWidget {
  const OnboardingScreen({super.key});

  @override
  State<OnboardingScreen> createState() => _OnboardingScreenState();
}

class _OnboardingScreenState extends State<OnboardingScreen> {
  final _controller = PageController();
  final _serverCtl = TextEditingController();
  final _walletCtl = TextEditingController();
  int _page = 0;
  bool _permissionsOk = false;
  ServerConfig? _cfg;
  String? _serverError;
  String? _walletError;

  static const _slides = <(String, String, IconData)>[
    ('Осколки рядом', 'В пешеходных зонах появляются осколки блоков Kavery. Дойди по радару и подпиши аттестацию места — за неё начисляются монеты.', Icons.blur_on),
    ('Безопасность', 'Осколки спавнятся только в безопасных пешеходных зонах. Смотри под ноги: предупреждение при приближении к дороге. Никаких карт — только радар и стрелка.', Icons.health_and_safety),
    ('Анонимность', 'Мы не собираем личные данные — только анонимный идентификатор устройства. Координаты не хранятся дольше 24 часов.', Icons.shield),
  ];

  @override
  void initState() {
    super.initState();
    // Текущий действующий адрес (prefs → dart-define → дефолт пилота).
    ServerConfig.load().then((c) {
      if (!mounted) return;
      setState(() {
        _cfg = c;
        _serverCtl.text = c.source == 'по умолчанию' ? '' : c.httpUrl;
      });
    }).catchError((_) {
      // хранилище недоступно — поле остаётся пустым, адрес по умолчанию.
    });
    TokenStore.read(ApiClient.kaveryAddressKey).then((v) {
      if (!mounted || v == null || v.isEmpty) return;
      _walletCtl.text = v;
    });
  }

  @override
  void dispose() {
    _controller.dispose();
    _serverCtl.dispose();
    _walletCtl.dispose();
    super.dispose();
  }

  Future<void> _requestPermissions() async {
    final geo = await Geolocator.requestPermission();
    setState(() => _permissionsOk = geo != LocationPermission.denied &&
        geo != LocationPermission.deniedForever &&
        geo != LocationPermission.unableToDetermine);
  }

  /// Сохранить адрес сервера и кошелька Kavery (валидация + TokenStore).
  /// false — ошибка ввода. ПУСТОЕ поле сервера — норма: ничего не сохраняем,
  /// действует сохранённый ранее адрес или дефолт пилота (не блокируем).
  Future<bool> _saveServer() async {
    final raw = _serverCtl.text.trim();
    if (raw.isEmpty) {
      setState(() => _serverError = null); // пустое — ок, берём дефолт
    } else {
      final url = ServerConfig.normalizeHttp(raw);
      if (url == null) {
        setState(() => _serverError =
            'Нужен адрес вида http://IP:8080 (или https://домен). ws:// не нужен — он вычисляется сам.');
        return false;
      }
      await (_cfg ?? const ServerConfig('', '', '')).save(url);
    }
    // Адрес Kavery: необязательное поле, но если заполнено — формат
    // «0x» + ровно 40 hex-символов. Пустое — норма. Приватный ключ НЕ вводится.
    final wallet = _walletCtl.text.trim();
    if (wallet.isEmpty) {
      setState(() => _walletError = null);
    } else if (!isValidKaveryAddress(wallet)) {
      setState(() => _walletError = 'Формат: 0x + 40 hex-символов (0-9, a-f, A-F)');
      return false;
    } else {
      await TokenStore.write(ApiClient.kaveryAddressKey, wallet);
    }
    return true;
  }

  /// Завершить онбординг: пересоздать сессию, чтобы радар подключился
  /// к выбранному адресу (RestartWidget в main.dart).
  Future<void> _finish() async {
    await TokenStore.write('shards.onboarded', '1');
    if (!mounted) return;
    RestartWidget.restartApp(context);
  }

  void _next() {
    if (_page < _slides.length) {
      _controller.nextPage(duration: const Duration(milliseconds: 300), curve: Curves.easeOut);
    }
  }

  /// Кнопка последнего слайда: сохранить сервер (пустое — ок) → разрешения → старт.
  Future<void> _onLastButton() async {
    if (!_permissionsOk) {
      final saved = await _saveServer();
      if (!saved && mounted) return; // ошибка ввода — не даём дальше
      await _requestPermissions();
      return;
    }
    final saved = await _saveServer();
    if (!saved) return;
    await _finish();
  }

  /// «Пропустить»: адреса не трогаем (действуют сохранённые/дефолт).
  Future<void> _skip() async {
    await _finish();
  }

  @override
  Widget build(BuildContext context) {
    final last = _page == _slides.length; // слайд сервера — последний
    return Scaffold(
      appBar: AppBar(title: const Text('Как это работает')),
      body: SafeArea(
        child: Column(
          children: [
            Expanded(
              child: PageView.builder(
                controller: _controller,
                itemCount: _slides.length + 1,
                onPageChanged: (i) => setState(() {
                  _page = i;
                  if (i != _slides.length) {
                    _serverError = null;
                    _walletError = null;
                  }
                }),
                itemBuilder: (_, i) {
                  if (i == _slides.length) {
                    return _serverSlide(context);
                  }
                  final (title, body, icon) = _slides[i];
                  return Padding(
                    padding: const EdgeInsets.all(28),
                    child: Column(
                      mainAxisAlignment: MainAxisAlignment.center,
                      children: [
                        Icon(icon, size: 96, color: Theme.of(context).colorScheme.primary),
                        const SizedBox(height: 24),
                        Text(title, style: Theme.of(context).textTheme.headlineMedium),
                        const SizedBox(height: 16),
                        Text(body, textAlign: TextAlign.center,
                            style: Theme.of(context).textTheme.bodyLarge),
                        const SizedBox(height: 16),
                        // Часть соглашения ТЗ 4.1: предупреждение о безопасности пешехода.
                        if (i == 1)
                          const Text('Никогда не ищи осколки, двигаясь по проезжей части.',
                              style: TextStyle(color: Colors.amberAccent)),
                      ],
                    ),
                  );
                },
              ),
            ),
            Row(
              mainAxisAlignment: MainAxisAlignment.center,
              children: List.generate(_slides.length + 1, (i) =>
                  Container(width: 8, height: 8, margin: const EdgeInsets.all(4),
                      decoration: BoxDecoration(shape: BoxShape.circle,
                          color: i == _page ? Colors.white : Colors.white24))),
            ),
            Padding(
              padding: const EdgeInsets.all(24),
              child: Column(children: [
                SizedBox(
                  width: double.infinity,
                  child: FilledButton(
                    // Разрешение на последнем шаге (ТЗ 4.1: геолокация, уведомления).
                    onPressed: last ? _onLastButton : _next,
                    child: Text(last
                        ? (_permissionsOk ? 'Начать' : 'Дать доступ к геолокации')
                        : 'Далее'),
                  ),
                ),
                TextButton(
                  onPressed: _skip,
                  child: const Text('Пропустить и вернуться на радар'),
                ),
              ]),
            ),
          ],
        ),
      ),
    );
  }

  /// Слайд «Сервер»: адрес REST-сервера Shards, МОЖНО ОСТАВИТЬ ПУСТЫМ
  /// (тогда — сохранённый адрес или дефолт пилота); WS считается сам.
  /// Фикс «BOTTOM OVERFLOWED BY 7.6 PIXELS»: слайд скроллится, когда
  /// контент не влезает (низкие экраны/крупный шрифт), и центрируется,
  /// когда влезает.
  Widget _serverSlide(BuildContext context) {
    final cfg = _cfg;
    return LayoutBuilder(
      builder: (context, box) => SingleChildScrollView(
        child: ConstrainedBox(
          constraints: BoxConstraints(minHeight: box.maxHeight),
          child: Padding(
            padding: const EdgeInsets.symmetric(horizontal: 24, vertical: 16),
            child: Column(
              mainAxisAlignment: MainAxisAlignment.center,
              crossAxisAlignment: CrossAxisAlignment.stretch,
              mainAxisSize: MainAxisSize.min,
              children: [
                Icon(Icons.dns,
                    size: 96, color: Theme.of(context).colorScheme.primary),
                const SizedBox(height: 24),
                Text('Сервер',
                    textAlign: TextAlign.center,
                    style: Theme.of(context).textTheme.headlineMedium),
                const SizedBox(height: 12),
                Text('Можно пропустить: если не вводить, используется адрес по '
                    'умолчанию. WebSocket вычисляется сам (http→ws, https→wss, + /ws).',
                    textAlign: TextAlign.center,
                    style: Theme.of(context).textTheme.bodyLarge),
                const SizedBox(height: 24),
                TextField(
                  controller: _serverCtl,
                  keyboardType: TextInputType.url,
                  enableSuggestions: false,
                  autocorrect: false,
                  decoration: InputDecoration(
                    labelText: 'Адрес сервера Shards — можно пропустить',
                    hintText: 'по умолчанию: http://92.242.61.243:8080',
                    border: const OutlineInputBorder(),
                    errorText: _serverError,
                  ),
                ),
                const SizedBox(height: 12),
                // Адрес кошелька Kavery: только публичный адрес для будущих выплат;
                // приватный ключ в приложение НЕ вводится. Пустое — норма.
                // Фильтр ввода: разрешены только символы адреса (0x + hex) —
                // клавиатура не может вставить пробел/тире и «обрезать» адрес;
                // сохраняется ПОЛНЫЙ 42-символьный адрес (валидация ниже не менялась).
                TextField(
                  controller: _walletCtl,
                  keyboardType: TextInputType.text,
                  enableSuggestions: false,
                  autocorrect: false,
                  inputFormatters: [
                    FilteringTextInputFormatter.allow(RegExp(r'[0-9a-fA-FxX]')),
                  ],
                  onChanged: (_) => setState(() {}), // живой счётчик символов
                  decoration: InputDecoration(
                    labelText: 'Адрес Kavery (0x…) — необязательно',
                    hintText: 'можно оставить пустым, ввести в профиле',
                    border: const OutlineInputBorder(),
                    errorText: _walletError,
                    helperText: 'Для будущих выплат монет; приватный ключ вводить нельзя',
                    helperMaxLines: 2,
                    counterText: _walletCtl.text.isEmpty
                        ? null
                        : '${_walletCtl.text.length} символов (полный адрес — 42: 0x + 40 hex)',
                  ),
                ),
                const SizedBox(height: 12),
                if (cfg != null)
                  Text('Сейчас используется: ${cfg.httpUrl} (${cfg.source})\n'
                      'WS: ${cfg.wsUrl}',
                      textAlign: TextAlign.center,
                      style: Theme.of(context)
                          .textTheme
                          .bodySmall
                          ?.copyWith(color: Colors.white54)),
              ],
            ),
          ),
        ),
      ),
    );
  }
}

import 'dart:async';
import 'dart:io';

import 'package:material_ui/material_ui.dart';
import 'package:flutter/services.dart';
import 'package:url_launcher/url_launcher.dart';
import 'package:xterm3/xterm.dart';

import 'console_composer.dart';
import 'console_connection.dart';
import 'registry.dart';

void main() => runApp(TentaicleApp(registry: Registry()));

const _background = Color(0xff101419);
const _panel = Color(0xff1a222b);
const _accent = Color(0xff8ae7cb);

class TentaicleApp extends StatelessWidget {
  const TentaicleApp({super.key, required this.registry});

  final Registry registry;

  @override
  Widget build(BuildContext context) => MaterialApp(
    title: 'Tentaicle',
    theme: ThemeData(
      brightness: Brightness.dark,
      colorScheme: ColorScheme.fromSeed(
        seedColor: _accent,
        brightness: Brightness.dark,
        surface: _background,
        primary: _accent,
        onPrimary: _background,
      ),
      scaffoldBackgroundColor: _background,
      appBarTheme: const AppBarTheme(backgroundColor: _background),
      inputDecorationTheme: const InputDecorationTheme(
        border: OutlineInputBorder(),
        filled: true,
        fillColor: _panel,
      ),
    ),
    home: AccountScreen(registry: registry),
  );
}

class AccountScreen extends StatefulWidget {
  const AccountScreen({super.key, required this.registry});

  final Registry registry;

  @override
  State<AccountScreen> createState() => _AccountScreenState();
}

class _AccountScreenState extends State<AccountScreen>
    with WidgetsBindingObserver {
  final _address = TextEditingController(
    text: const String.fromEnvironment('TENTAICLE_REGISTRY'),
  );
  bool _restoring = true;
  bool _working = false;
  bool _signedIn = false;
  Approval? _approval;
  String? _error;
  Timer? _pollTimer;
  bool _polling = false;
  bool _foreground = true;

  Registry get _registry => widget.registry;

  @override
  void initState() {
    super.initState();
    final binding = WidgetsBinding.instance;
    final state = binding.lifecycleState;
    _foreground = state == null || state == AppLifecycleState.resumed;
    binding.addObserver(this);
    unawaited(_restore());
  }

  @override
  void didChangeAppLifecycleState(AppLifecycleState state) {
    _foreground = state == AppLifecycleState.resumed;
    if (_foreground) {
      _schedulePoll(Duration.zero);
    } else {
      _pollTimer?.cancel();
    }
  }

  Future<void> _restore() async {
    try {
      final origin = await _registry.restore();
      final approval = origin == null
          ? await _registry.restoreApproval()
          : null;
      if (!mounted) return;
      final address = origin ?? approval?.origin;
      if (address != null) _address.text = address.toString();
      setState(() {
        _signedIn = origin != null;
        _approval = approval;
      });
      if (approval != null) _schedulePoll(Duration.zero);
    } catch (error) {
      if (mounted) setState(() => _error = displayError(error));
    } finally {
      if (mounted) setState(() => _restoring = false);
    }
  }

  Future<void> _begin() async {
    if (_working || _approval != null) return;
    setState(() {
      _working = true;
      _error = null;
    });
    try {
      final approval = await _registry.beginApproval(
        registryOrigin(_address.text),
      );
      if (!mounted) return;
      setState(() {
        _approval = approval;
        _working = false;
      });
      _schedulePoll();
    } catch (error) {
      if (!mounted) return;
      setState(() {
        _working = false;
        _error = displayError(error);
      });
    }
  }

  Future<void> _openBrowser(Approval approval) async {
    try {
      await Clipboard.setData(ClipboardData(text: approval.code));
      if (!await launchUrl(
        approval.url,
        mode: LaunchMode.externalApplication,
      )) {
        throw const RegistryException('Could not open the browser.');
      }
    } catch (_) {
      if (mounted && _approval == approval) {
        setState(
          () => _error = 'Could not open the browser. Copy the approval link to open it manually.',
        );
      }
    }
  }

  bool _canPoll(Approval? approval) =>
      mounted && approval != null && _approval == approval && !_working;

  void _schedulePoll([Duration delay = const Duration(seconds: 6)]) {
    _pollTimer?.cancel();
    final approval = _approval;
    if (!_foreground || _polling || approval == null || !_canPoll(approval)) {
      return;
    }
    _pollTimer = Timer(delay, () => unawaited(_poll(approval)));
  }

  Future<void> _poll(Approval approval) async {
    if (!_foreground || _polling || !_canPoll(approval)) return;
    if (!DateTime.now().isBefore(approval.expires)) {
      await _endApproval(
        message: 'The approval code expired. Start sign-in again.',
      );
      return;
    }
    _polling = true;
    var delay = const Duration(seconds: 6);
    try {
      final tokens = await _registry.poll(approval);
      if (!_canPoll(approval)) return;
      if (tokens == null) {
        if (_error != null) setState(() => _error = null);
        return;
      }
      setState(() => _working = true);
      await _registry.signIn(approval, tokens);
      if (!mounted) return;
      setState(() {
        _approval = null;
        _working = false;
        _signedIn = true;
        _error = null;
      });
    } catch (error) {
      if (!mounted || _approval != approval) return;
      if (_working) {
        // The approval can be retrieved again if saving the credentials fails.
        setState(() {
          _working = false;
          _error = 'Could not save sign-in. Retrying…';
        });
      } else if (_retryablePollError(error)) {
        if (error is RegistryException && error.status == 429) {
          delay = const Duration(seconds: 15);
        }
        setState(() => _error = 'Connection interrupted. Retrying approval…');
      } else {
        await _endApproval(message: displayError(error));
      }
    } finally {
      _polling = false;
      if (mounted) _schedulePoll(delay);
    }
  }

  bool _retryablePollError(Object error) => switch (error) {
    SocketException() || HttpException() || TimeoutException() => true,
    RegistryException(:final status) =>
      status == 429 || (status != null && status >= 500),
    _ => false,
  };

  Future<void> _endApproval({String? message}) async {
    if (_working) return;
    _pollTimer?.cancel();
    final approval = _approval;
    setState(() {
      _approval = null;
      _working = true;
      _error = message;
    });
    try {
      await _registry.cancelApproval();
    } catch (error) {
      if (!mounted) return;
      setState(() {
        _approval = approval;
        _error = displayError(error);
      });
    } finally {
      if (mounted) setState(() => _working = false);
    }
  }

  Future<void> _logout({bool revoked = false}) async {
    if (_working) return;
    setState(() {
      _working = true;
      _error = null;
    });
    try {
      if (revoked) {
        await _registry.forget();
      } else {
        await _registry.logout();
      }
      if (!mounted) return;
      Navigator.of(context).popUntil((route) => route.isFirst);
      setState(() {
        _signedIn = false;
        if (revoked) {
          _error = 'This device’s authorization ended. Sign in again.';
        }
      });
    } catch (error) {
      if (mounted) setState(() => _error = displayError(error));
    } finally {
      if (mounted) setState(() => _working = false);
    }
  }

  @override
  void dispose() {
    WidgetsBinding.instance.removeObserver(this);
    _pollTimer?.cancel();
    _address.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    if (_restoring) {
      return const Scaffold(body: Center(child: CircularProgressIndicator()));
    }
    if (_signedIn) {
      return MachineScreen(
        registry: _registry,
        onLogout: _working ? null : _logout,
        onRevoked: () => unawaited(_logout(revoked: true)),
        error: _error,
      );
    }

    final approval = _approval;
    return Scaffold(
      body: SafeArea(
        child: Center(
          child: SingleChildScrollView(
            padding: const EdgeInsets.all(24),
            child: ConstrainedBox(
              constraints: const BoxConstraints(maxWidth: 420),
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.stretch,
                children: [
                  const Align(
                    alignment: Alignment.centerLeft,
                    child: Card(
                      color: _panel,
                      child: Padding(
                        padding: EdgeInsets.all(14),
                        child: Icon(Icons.terminal, color: _accent, size: 30),
                      ),
                    ),
                  ),
                  const SizedBox(height: 16),
                  Text(
                    'Tentaicle',
                    style: Theme.of(context).textTheme.headlineLarge,
                  ),
                  const SizedBox(height: 8),
                  const Text('Sign in to access your remote terminals.'),
                  const SizedBox(height: 28),
                  if (approval == null) ...[
                    TextField(
                      controller: _address,
                      keyboardType: TextInputType.url,
                      autocorrect: false,
                      enabled: !_working,
                      onSubmitted: (_) => unawaited(_begin()),
                      decoration: const InputDecoration(
                        labelText: 'Registry URL',
                        hintText: 'https://registry.example.com',
                        prefixIcon: Icon(Icons.dns_outlined),
                      ),
                    ),
                    const SizedBox(height: 16),
                    FilledButton(
                      onPressed: _working ? null : _begin,
                      child: Text(
                        _working ? 'Starting sign-in…' : 'Sign in with Google',
                      ),
                    ),
                  ] else ...[
                    const Text(
                      'Paste this code in your browser, approve the device, then return here.',
                    ),
                    const SizedBox(height: 12),
                    OutlinedButton.icon(
                      onPressed: () => _copy(approval.code, 'Code copied'),
                      icon: const Icon(Icons.copy, size: 18),
                      label: Text(
                        approval.code,
                        style: const TextStyle(
                          fontFamily: 'monospace',
                          fontSize: 22,
                          letterSpacing: 3,
                        ),
                      ),
                    ),
                    const SizedBox(height: 12),
                    FilledButton(
                      onPressed: _working ? null : () => _openBrowser(approval),
                      child: const Text('Copy code and open browser'),
                    ),
                    TextButton(
                      onPressed: () => _copy(
                        approval.url.toString(),
                        'Approval link copied',
                      ),
                      child: const Text('Copy approval link'),
                    ),
                    TextButton(
                      onPressed: _working ? null : () => _endApproval(),
                      child: const Text('Cancel sign-in'),
                    ),
                  ],
                  if (_error != null) _Notice(_error!),
                ],
              ),
            ),
          ),
        ),
      ),
    );
  }

  Future<void> _copy(String value, String message) async {
    await Clipboard.setData(ClipboardData(text: value));
    if (mounted) {
      ScaffoldMessenger.of(context)
          .showSnackBar(SnackBar(content: Text(message)));
    }
  }
}

class MachineScreen extends StatefulWidget {
  const MachineScreen({
    super.key,
    required this.registry,
    required this.onLogout,
    required this.onRevoked,
    this.error,
  });

  final Registry registry;
  final VoidCallback? onLogout;
  final VoidCallback onRevoked;
  final String? error;

  @override
  State<MachineScreen> createState() => _MachineScreenState();
}

class _MachineScreenState extends State<MachineScreen> {
  late Future<List<Machine>> _machines;

  @override
  void initState() {
    super.initState();
    _machines = _load();
  }

  Future<List<Machine>> _load() async {
    try {
      return await widget.registry.machines();
    } on RegistryException catch (error) {
      if (mounted && error.denied) widget.onRevoked();
      rethrow;
    }
  }

  void _refresh() {
    final next = _load();
    setState(() {
      _machines = next;
    });
  }

  @override
  Widget build(BuildContext context) => Scaffold(
    appBar: AppBar(
      title: const Text('Machines'),
      actions: [
        IconButton(
          tooltip: 'Refresh machines',
          onPressed: _refresh,
          icon: const Icon(Icons.refresh),
        ),
        TextButton.icon(
          onPressed: widget.onLogout,
          icon: const Icon(Icons.logout),
          label: const Text('Log out'),
        ),
        const SizedBox(width: 8),
      ],
    ),
    body: Column(
      children: [
        if (widget.error != null) _Notice(widget.error!),
        Expanded(
          child: _Inventory(
            future: _machines,
            empty: 'No machines enrolled.',
            retry: _refresh,
            item: (machine) => ListTile(
              leading: const Icon(Icons.computer),
              title: Text(machine.name),
              subtitle: Text(
                !machine.online
                    ? 'Offline'
                    : machine.terminal
                    ? 'Online'
                    : 'Terminal unavailable',
              ),
              trailing: const Icon(Icons.chevron_right),
              enabled: machine.online && machine.terminal,
              onTap: () async {
                await Navigator.of(context).push<void>(
                  MaterialPageRoute(
                    builder: (_) => SessionScreen(
                      registry: widget.registry,
                      machine: machine,
                      onRevoked: widget.onRevoked,
                    ),
                  ),
                );
                if (mounted) _refresh();
              },
            ),
          ),
        ),
      ],
    ),
  );
}

class SessionScreen extends StatefulWidget {
  const SessionScreen({
    super.key,
    required this.registry,
    required this.machine,
    required this.onRevoked,
  });

  final Registry registry;
  final Machine machine;
  final VoidCallback onRevoked;

  @override
  State<SessionScreen> createState() => _SessionScreenState();
}

class _SessionScreenState extends State<SessionScreen> {
  late Future<List<Session>> _sessions;

  @override
  void initState() {
    super.initState();
    _sessions = _load();
  }

  Future<List<Session>> _load() async {
    try {
      return await widget.registry.sessions(widget.machine.name);
    } on RegistryException catch (error) {
      if (mounted && error.denied) widget.onRevoked();
      rethrow;
    }
  }

  void _refresh() {
    final next = _load();
    setState(() {
      _sessions = next;
    });
  }

  Future<void> _connect(Session? session, {bool takeover = false}) async {
    final takeOver = await Navigator.of(context).push<bool>(
      MaterialPageRoute(
        builder: (_) => ConsoleScreen(
          registry: widget.registry,
          machine: widget.machine,
          session: session,
          takeover: takeover,
          onRevoked: widget.onRevoked,
        ),
      ),
    );
    if (!mounted) return;
    if (takeOver == true && session != null) {
      await _connect(session, takeover: true);
    } else {
      _refresh();
    }
  }

  Future<void> _takeOver(Session session) async {
    if (await _confirmTakeover(context, session) && mounted) {
      await _connect(session, takeover: true);
    }
  }

  @override
  Widget build(BuildContext context) => Scaffold(
    appBar: AppBar(
      automaticallyImplyLeading: false,
      title: Text(widget.machine.name),
      actions: [
        IconButton(
          tooltip: 'Refresh sessions',
          onPressed: _refresh,
          icon: const Icon(Icons.refresh),
        ),
        IconButton(
          tooltip: 'Back to machines',
          onPressed: () => Navigator.of(context).pop(),
          icon: const Icon(Icons.close),
        ),
      ],
    ),
    body: Column(
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Padding(
          padding: const EdgeInsets.fromLTRB(20, 8, 20, 14),
          child: Row(
            children: [
              Expanded(
                child: Text(
                  'Sessions',
                  style: Theme.of(context).textTheme.titleLarge,
                ),
              ),
              FilledButton.tonalIcon(
                onPressed: () => _connect(null),
                icon: const Icon(Icons.add),
                label: const Text('New session'),
              ),
            ],
          ),
        ),
        Expanded(
          child: _Inventory(
            future: _sessions,
            empty: 'No sessions yet.',
            retry: _refresh,
            item: (session) => ListTile(
              leading: const Icon(Icons.terminal),
              title: Text(session.name),
              subtitle: Text(session.state),
              trailing: session.needsTakeover
                  ? TextButton(
                      onPressed: () => _takeOver(session),
                      child: const Text('Take over'),
                    )
                  : const Icon(Icons.chevron_right),
              onTap: session.needsTakeover
                  ? () => _takeOver(session)
                  : () => _connect(session),
            ),
          ),
        ),
      ],
    ),
  );
}

Future<bool> _confirmTakeover(BuildContext context, Session session) async =>
    await showDialog<bool>(
      context: context,
      builder: (context) => AlertDialog(
        title: const Text('Take over session?'),
        content: Text(
          '${session.name} will keep running. Any other client will be disconnected.',
        ),
        actions: [
          TextButton(
            onPressed: () => Navigator.of(context).pop(false),
            child: const Text('Cancel'),
          ),
          FilledButton(
            onPressed: () => Navigator.of(context).pop(true),
            child: const Text('Take over'),
          ),
        ],
      ),
    ) ??
    false;

class ConsoleScreen extends StatefulWidget {
  const ConsoleScreen({
    super.key,
    required this.registry,
    required this.machine,
    required this.session,
    required this.onRevoked,
    this.takeover = false,
  });

  final Registry registry;
  final Machine machine;
  final Session? session;
  final VoidCallback onRevoked;
  final bool takeover;

  @override
  State<ConsoleScreen> createState() => _ConsoleScreenState();
}

class _ConsoleScreenState extends State<ConsoleScreen> {
  final _terminal = Terminal(maxLines: 2000);
  final _focus = FocusNode();
  final _view = GlobalKey<TerminalViewState>();
  late final ConsoleConnection _connection;
  bool _ready = false;
  bool _leaving = false;
  bool _offerTakeover = false;
  String? _status;

  @override
  void initState() {
    super.initState();
    _connection = ConsoleConnection(
      registry: widget.registry,
      machine: widget.machine,
      session: widget.session,
      takeover: widget.takeover,
      onProgress: (message) {
        if (mounted && !_leaving) setState(() => _status = message);
      },
      onReady: () {
        if (!mounted || _leaving) return;
        setState(() => _ready = true);
        WidgetsBinding.instance.addPostFrameCallback((_) {
          if (mounted && _ready && !_leaving) {
            _view.currentState?.requestKeyboard();
          }
        });
      },
      onOutput: (text) {
        if (mounted) _terminal.write(text);
      },
      onEnd: (message, reason) {
        if (!mounted || _leaving) return;
        setState(() {
          _offerTakeover = reason == ConsoleEndReason.takeoverRequired;
          _status = _offerTakeover
              ? 'This session is already in use.'
              : message;
          _ready = false;
        });
        _focus.unfocus();
        if (reason == ConsoleEndReason.unauthorized) widget.onRevoked();
      },
    );
    _terminal.onOutput = _connection.input;
    _terminal.onResize = (cols, rows, _, _) => _connection.resize(cols, rows);
    unawaited(_connection.start());
  }

  Future<void> _takeOver() async {
    final session = widget.session;
    if (session != null &&
        await _confirmTakeover(context, session) &&
        mounted) {
      await _leave(takeover: true);
    }
  }

  Future<void> _compose() {
    final view = _view.currentState;
    view?.commitComposing();
    view?.closeKeyboard();
    return composeAndSendConsoleText(
      context,
      _terminal,
      canSend: () => mounted && _ready && !_leaving,
    );
  }

  Future<void> _leave({bool takeover = false}) async {
    if (_leaving) return;
    setState(() => _leaving = true);
    _focus.unfocus();
    try {
      await _connection.detach();
    } finally {
      if (mounted && ModalRoute.of(context)?.isCurrent == true) {
        Navigator.of(context).pop(takeover);
      }
    }
  }

  @override
  void dispose() {
    unawaited(_connection.close());
    _focus.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) => PopScope(
    canPop: false,
    onPopInvokedWithResult: (didPop, _) {
      if (!didPop) unawaited(_leave());
    },
    child: Scaffold(
      appBar: AppBar(
        automaticallyImplyLeading: false,
        title: Text(widget.session?.name ?? 'New session'),
        actions: [
          IconButton(
            tooltip: 'Show keyboard',
            onPressed: _ready && !_leaving
                ? () => _view.currentState?.requestKeyboard()
                : null,
            icon: const Icon(Icons.keyboard_outlined),
          ),
          IconButton(
            tooltip: 'Back to sessions',
            onPressed: _leaving ? null : _leave,
            icon: const Icon(Icons.close),
          ),
        ],
      ),
      body: SafeArea(
        top: false,
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            if (!_ready || _leaving)
              _Notice(
                _leaving
                    ? 'Detaching…'
                    : _status ?? 'Connecting to ${widget.machine.name}…',
              ),
            if (_offerTakeover && !_leaving)
              Center(
                child: FilledButton(
                  onPressed: _takeOver,
                  child: const Text('Take over'),
                ),
              ),
            Expanded(
              child: TerminalView(
                _terminal,
                key: _view,
                focusNode: _focus,
                readOnly: !_ready || _leaving,
                deleteDetection: true,
                padding: const EdgeInsets.fromLTRB(10, 8, 10, 4),
              ),
            ),
            if (_ready && !_leaving)
              Material(
                color: _panel,
                child: SingleChildScrollView(
                  scrollDirection: Axis.horizontal,
                  padding: const EdgeInsets.symmetric(horizontal: 4),
                  child: Row(
                    children: [
                      TextButton.icon(
                        onPressed: _compose,
                        icon: const Icon(Icons.spellcheck, size: 18),
                        label: const Text('Compose'),
                      ),
                      TextButton(
                        onPressed: () => _connection.input('\x03'),
                        child: const Text('Ctrl+C'),
                      ),
                      TextButton(
                        onPressed: () => _terminal.keyInput(TerminalKey.escape),
                        child: const Text('Esc'),
                      ),
                      TextButton(
                        onPressed: () => _terminal.keyInput(TerminalKey.tab),
                        child: const Text('Tab'),
                      ),
                      for (final (key, icon, label) in [
                        (TerminalKey.arrowLeft, Icons.arrow_back, 'Left arrow'),
                        (TerminalKey.arrowUp, Icons.arrow_upward, 'Up arrow'),
                        (
                          TerminalKey.arrowDown,
                          Icons.arrow_downward,
                          'Down arrow',
                        ),
                        (
                          TerminalKey.arrowRight,
                          Icons.arrow_forward,
                          'Right arrow',
                        ),
                      ])
                        IconButton(
                          tooltip: label,
                          onPressed: () => _terminal.keyInput(key),
                          icon: Icon(icon, size: 18),
                        ),
                    ],
                  ),
                ),
              ),
          ],
        ),
      ),
    ),
  );
}

class _Inventory<T> extends StatelessWidget {
  const _Inventory({
    required this.future,
    required this.empty,
    required this.retry,
    required this.item,
  });

  final Future<List<T>> future;
  final String empty;
  final VoidCallback retry;
  final Widget Function(T item) item;

  @override
  Widget build(BuildContext context) => FutureBuilder<List<T>>(
    future: future,
    builder: (context, snapshot) {
      if (snapshot.connectionState != ConnectionState.done) {
        return const Center(child: CircularProgressIndicator());
      }
      if (snapshot.hasError) {
        return Center(
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              _Notice(displayError(snapshot.error!)),
              TextButton(onPressed: retry, child: const Text('Retry')),
            ],
          ),
        );
      }
      final items = snapshot.data ?? [];
      if (items.isEmpty) return Center(child: Text(empty));
      return ListView.separated(
        padding: const EdgeInsets.fromLTRB(12, 4, 12, 16),
        itemCount: items.length,
        separatorBuilder: (_, _) => const SizedBox(height: 4),
        itemBuilder: (_, index) =>
            Card(color: _panel, child: item(items[index])),
      );
    },
  );
}

class _Notice extends StatelessWidget {
  const _Notice(this.text);
  final String text;

  @override
  Widget build(BuildContext context) => Padding(
    padding: const EdgeInsets.all(14),
    child: Text(text, textAlign: TextAlign.center, semanticsLabel: text),
  );
}

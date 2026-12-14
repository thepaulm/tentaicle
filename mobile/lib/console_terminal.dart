import 'package:flutter/widgets.dart';
import 'package:xterm3/xterm.dart';

class ConsoleTerminal extends StatefulWidget {
  const ConsoleTerminal(
    this.terminal, {
    super.key,
    this.viewKey,
    this.focusNode,
    this.readOnly = false,
  });

  final Terminal terminal;
  final GlobalKey<TerminalViewState>? viewKey;
  final FocusNode? focusNode;
  final bool readOnly;

  @override
  State<ConsoleTerminal> createState() => _ConsoleTerminalState();
}

class _ConsoleTerminalState extends State<ConsoleTerminal> {
  bool _paged = false;

  bool _onScroll(ScrollNotification notification) {
    if (notification is ScrollStartNotification) {
      _paged = false;
    }

    // Let xterm handle shell scrollback and applications that request wheel
    // events. In other full-screen apps, arrows can recall prompt history.
    final terminal = widget.terminal;
    if (!_paged &&
        !widget.readOnly &&
        terminal.isUsingAltBuffer &&
        !terminal.mouseMode.reportScroll &&
        notification is ScrollUpdateNotification &&
        notification.dragDetails != null &&
        notification.metrics.axis == Axis.vertical) {
      final delta = notification.scrollDelta ?? 0;
      if (delta != 0) {
        // Page once per drag, ignoring subsequent updates and fling momentum.
        _paged = true;
        terminal.keyInput(
          delta < 0 ? TerminalKey.pageUp : TerminalKey.pageDown,
        );
      }
    }
    return false;
  }

  @override
  Widget build(BuildContext context) {
    return NotificationListener<ScrollNotification>(
      onNotification: _onScroll,
      child: TerminalView(
        widget.terminal,
        key: widget.viewKey,
        focusNode: widget.focusNode,
        readOnly: widget.readOnly,
        simulateScroll: false,
        deleteDetection: true,
        padding: const EdgeInsets.fromLTRB(10, 8, 10, 4),
      ),
    );
  }
}

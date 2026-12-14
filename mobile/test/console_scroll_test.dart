import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tentaicle_mobile/console_terminal.dart';
import 'package:xterm3/xterm.dart';

void main() {
  final console = find.byType(TerminalView);
  late Terminal terminal;
  late StringBuffer output;

  Future<void> showConsole(WidgetTester tester, {bool readOnly = false}) async {
    output = StringBuffer();
    terminal = Terminal(onOutput: output.write);
    await tester.pumpWidget(
      WidgetsApp(
        color: const Color(0xff000000),
        builder: (context, child) =>
            ConsoleTerminal(terminal, readOnly: readOnly),
      ),
    );
    await tester.pump();
  }

  testWidgets('one page per swipe without recalling prompt history', (
    tester,
  ) async {
    await showConsole(tester);
    terminal.write('\x1b[?1049h');
    await tester.pump();
    await tester.fling(console, const Offset(0, 180), 1200);
    await tester.pumpAndSettle();
    expect(output.toString(), '\x1b[5~');

    output.clear();
    await tester.drag(console, const Offset(0, -120));
    await tester.pumpAndSettle();
    expect(output.toString(), '\x1b[6~');
  });

  testWidgets('mouse tracking keeps native wheel reports', (tester) async {
    await showConsole(tester);
    terminal.write('\x1b[?1049h\x1b[?1002h\x1b[?1006h');
    await tester.pump();
    await tester.drag(console, const Offset(0, 120));
    await tester.pumpAndSettle();
    expect(output.toString(), contains('\x1b[<64;'));
    expect(output.toString(), isNot(contains('\x1b[5~')));
  });

  testWidgets('shell scrollback stays local after a full-screen app exits', (
    tester,
  ) async {
    await showConsole(tester);
    terminal.write('\x1b[?1049h');
    await tester.pump();
    terminal.write('\x1b[?1049l');
    terminal.write('line\r\n' * 100);
    await tester.pumpAndSettle();
    final scrollable = tester.state<ScrollableState>(
      find.descendant(of: console, matching: find.byType(Scrollable)),
    );
    final bottom = scrollable.position.pixels;
    await tester.drag(console, const Offset(0, 120));
    await tester.pumpAndSettle();
    expect(scrollable.position.pixels, lessThan(bottom));
    expect(output.toString(), isEmpty);
  });

  testWidgets('read-only swipes send nothing', (tester) async {
    await showConsole(tester, readOnly: true);
    terminal.write('\x1b[?1049h');
    await tester.pump();
    await tester.drag(console, const Offset(0, 120));
    await tester.pumpAndSettle();
    expect(output.toString(), isEmpty);
  });
}

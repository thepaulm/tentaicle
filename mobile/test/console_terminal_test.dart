import 'package:flutter_test/flutter_test.dart';
import 'package:material_ui/material_ui.dart';
import 'package:tentaicle_mobile/console_composer.dart';
import 'package:tentaicle_mobile/console_terminal.dart';
import 'package:xterm3/xterm.dart';

void main() {
  testWidgets('composer requests autocorrect and sends text with Enter', (
    tester,
  ) async {
    final output = StringBuffer();
    final terminal = Terminal(onOutput: output.write);
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Builder(
            builder: (context) => TextButton(
              onPressed: () => composeAndSendConsoleText(
                context,
                terminal,
                canSend: () => true,
              ),
              child: const Text('Compose'),
            ),
          ),
        ),
      ),
    );
    await tester.tap(find.text('Compose'));
    await tester.pumpAndSettle();
    expect(tester.testTextInput.isVisible, isTrue);
    final arguments =
        tester.testTextInput.log
                .lastWhere((call) => call.method == 'TextInput.setClient')
                .arguments
            as List<dynamic>;
    final config = arguments[1] as Map<String, dynamic>;
    expect(config['autocorrect'], isTrue);
    expect(config['enableSuggestions'], isTrue);

    await tester.enterText(find.byType(TextField), 'discard this');
    await tester.tap(find.text('Cancel'));
    await tester.pumpAndSettle();
    expect(output.toString(), isEmpty);

    await tester.tap(find.text('Compose'));
    await tester.pumpAndSettle();
    await tester.enterText(find.byType(TextField), 'please fix\n this');
    expect(output.toString(), isEmpty);
    await tester.tap(find.text('Send'));
    await tester.pumpAndSettle();
    expect(output.toString(), 'please fix this\r');

    output.clear();
    terminal.write('\x1b[?2004h');
    await tester.tap(find.text('Compose'));
    await tester.pumpAndSettle();
    await tester.enterText(find.byType(TextField), 'please explain this');
    await tester.testTextInput.receiveAction(TextInputAction.send);
    await tester.pumpAndSettle();
    expect(output.toString(), '\x1b[200~please explain this\x1b[201~\r');
  });

  testWidgets(
    'resizes and processes reverse scrolling while keeping IME input',
    (tester) async {
      final keyboardOutput = StringBuffer();
      final terminal = Terminal(maxLines: 2000, onOutput: keyboardOutput.write);
      final view = GlobalKey<TerminalViewState>();
      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(body: ConsoleTerminal(terminal, viewKey: view)),
        ),
      );
      await tester.pump();
      view.currentState!.requestKeyboard();
      await tester.pump();
      expect(tester.testTextInput.isVisible, isTrue);

      tester.view.viewInsets = const FakeViewPadding(bottom: 220);
      addTearDown(tester.view.resetViewInsets);
      await tester.pump();
      terminal.write('\x1b[?1049h\x1b[2;12r\x1b[2;1H');
      for (var line = 0; line < 30; line++) {
        terminal.write('test\x1bM');
      }
      terminal.write('\x1b[r\x1b[?1049l');

      tester.view.resetViewInsets();
      await tester.pump();
      final current = TextEditingValue.fromJSON(
        tester.testTextInput.editingState!,
      );
      final typed = '${current.text}terminal input';
      tester.testTextInput.updateEditingValue(
        TextEditingValue(
          text: typed,
          selection: TextSelection.collapsed(offset: typed.length),
        ),
      );
      await tester.pump();
      expect(keyboardOutput.toString(), contains('terminal input'));
      expect(tester.takeException(), isNull);
    },
  );
}

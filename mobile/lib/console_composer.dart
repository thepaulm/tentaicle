import 'package:flutter/services.dart';
import 'package:material_ui/material_ui.dart';
import 'package:xterm3/xterm.dart';

Future<void> composeAndSendConsoleText(
  BuildContext context,
  Terminal terminal, {
  required bool Function() canSend,
}) async {
  var draft = '';
  final text = await showDialog<String>(
    context: context,
    builder: (context) => AlertDialog(
      scrollable: true,
      title: const Text('Compose text'),
      content: TextField(
        autofocus: true,
        minLines: 2,
        maxLines: 4,
        keyboardType: TextInputType.text,
        textInputAction: TextInputAction.send,
        autocorrect: true,
        enableSuggestions: true,
        enableIMEPersonalizedLearning: false,
        smartDashesType: SmartDashesType.disabled,
        smartQuotesType: SmartQuotesType.disabled,
        inputFormatters: [FilteringTextInputFormatter.deny(RegExp(r'[\r\n]'))],
        decoration: const InputDecoration(hintText: 'Text to send'),
        onChanged: (text) => draft = text,
        onSubmitted: (text) => Navigator.of(context).pop(text),
      ),
      actions: [
        TextButton(
          onPressed: () => Navigator.of(context).pop(),
          child: const Text('Cancel'),
        ),
        FilledButton(
          onPressed: () => Navigator.of(context).pop(draft),
          child: const Text('Send'),
        ),
      ],
    ),
  );
  if (text == null || text.isEmpty || !canSend()) return;
  terminal.paste(text);
  terminal.keyInput(TerminalKey.enter);
}

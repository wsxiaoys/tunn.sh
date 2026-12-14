import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_dev_preview_bridge.dart';

void main() {
  group('TerminalDevPreviewBridge helpers & scripts', () {
    test(
      'parseDevPreviewSelectionJson handles null, empty, and invalid inputs',
      () {
        expect(
          parseDevPreviewSelectionJson(
            null,
            defaultKind: TerminalDevPreviewCommentTargetKind.text,
          ),
          isNull,
        );
        expect(
          parseDevPreviewSelectionJson(
            '   ',
            defaultKind: TerminalDevPreviewCommentTargetKind.text,
          ),
          isNull,
        );
        expect(
          parseDevPreviewSelectionJson(
            'null',
            defaultKind: TerminalDevPreviewCommentTargetKind.text,
          ),
          isNull,
        );
        expect(
          parseDevPreviewSelectionJson(
            '{not-json',
            defaultKind: TerminalDevPreviewCommentTargetKind.text,
          ),
          isNull,
        );
        expect(
          parseDevPreviewSelectionJson(
            '{"selectedText": "   ", "selector": "h1"}',
            defaultKind: TerminalDevPreviewCommentTargetKind.text,
          ),
          isNull,
        );
      },
    );

    test('parseDevPreviewSelectionJson parses text and element payloads', () {
      final textSelection = parseDevPreviewSelectionJson(
        jsonEncode(<String, Object?>{
          'selectedText': '  ACTIVE TUNNELS  ',
          'selector': 'div.kpi > span.label',
          'targetKind': 'text',
        }),
        defaultKind: TerminalDevPreviewCommentTargetKind.element,
      );
      expect(
        textSelection,
        const TerminalDevPreviewSelection(
          selectedText: 'ACTIVE TUNNELS',
          selector: 'div.kpi > span.label',
          targetKind: TerminalDevPreviewCommentTargetKind.text,
        ),
      );

      final elementSelection = parseDevPreviewSelectionJson(
        jsonEncode(<String, Object?>{
          'selectedText': '<button> Deploy',
          'selector': 'button#deploy-btn',
          'targetKind': 'element',
        }),
        defaultKind: TerminalDevPreviewCommentTargetKind.text,
      );
      expect(
        elementSelection,
        const TerminalDevPreviewSelection(
          selectedText: '<button> Deploy',
          selector: 'button#deploy-btn',
          targetKind: TerminalDevPreviewCommentTargetKind.element,
        ),
      );
    });

    test(
      'parseDevPreviewSelectionJson handles double-encoded JSON and defaults',
      () {
        final inner = jsonEncode(<String, Object?>{
          'selectedText': 'Header title',
          'selector': '',
        });
        final doubleEncoded = jsonEncode(inner);

        final parsed = parseDevPreviewSelectionJson(
          doubleEncoded,
          defaultKind: TerminalDevPreviewCommentTargetKind.element,
        );
        expect(
          parsed,
          const TerminalDevPreviewSelection(
            selectedText: 'Header title',
            selector: 'document',
            targetKind: TerminalDevPreviewCommentTargetKind.element,
          ),
        );
      },
    );

    test('JS script constants are non-empty self-invoking functions', () {
      for (final script in const <String>[
        devPreviewReadSelectionJs,
        devPreviewEnableElementPickerJs,
        devPreviewDisableElementPickerJs,
        devPreviewConsumePickedElementJs,
      ]) {
        expect(script.trim(), startsWith('(function ()'));
        expect(script.trim(), endsWith('})();'));
      }
    });
  });
}

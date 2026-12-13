import 'dart:io';

import 'package:flutter/foundation.dart'
    show TargetPlatform, debugDefaultTargetPlatformOverride;
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:markdown_engine_flutter/markdown_engine_flutter.dart';
import 'package:tunn_app/core/presentation/code/code_syntax_highlighter.dart';
import 'package:tunn_app/core/presentation/markdown/tunn_markdown.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// The four-hop routing diagram our agents actually draw: `flowchart LR`
/// with quoted node labels and labelled edges.
const _flow = '''```mermaid
flowchart LR
  Caller["caller"]
  Signal["signaling + central relay"]
  Peer["peer relay"]
  Node["target node"]

  Caller -->|"1 direct: QUIC over the LAN"| Node
  Caller -->|"2 punched: QUIC 打洞"| Node
  Caller -->|"3 peer relay: QUIC splice"| Peer
  Peer --> Node
  Caller -->|"4 relay: encrypted ssh -W"| Signal
  Signal -->|"ssh -W"| Node
```
''';

/// A real-shaped agent reply: every block kind the renderer must handle.
const _reply = r'''
### tunn.sh routing

中文段落：这条隧道的第四跳走加密的 ssh -W，绕开中间节点，检查长句换行的位置是否自然。**加粗**、`inline code`、[链接](https://tunn.sh)。

| hop | transport | note |
| --- | --- | --- |
| direct | QUIC over LAN | fastest |
| relay | encrypted ssh -W | central |

- [x] parse the table
- [ ] draw the diagram

```dart
// Dial the node.
final t = await dial("node", port: 22);
```

Inline math $E = mc^2$ and a block:

$$
\int_0^1 x^2\,dx
$$

Costs $5 and $10, not math.
''';

/// Goldens are rendered on Linux (the host the gate runs on); other hosts
/// rasterise text differently, so they skip the pixel comparison.
final bool _goldenHost = Platform.isLinux;

Widget _host(Widget child, {double width = 390}) => MaterialApp(
  debugShowCheckedModeBanner: false,
  theme: ThemeData(brightness: Brightness.dark),
  home: Scaffold(
    backgroundColor: AppPalette.tunn.canvasFor(Brightness.dark),
    body: Align(
      alignment: Alignment.topLeft,
      child: SizedBox(
        width: width,
        child: SingleChildScrollView(
          padding: const EdgeInsets.all(12),
          child: child,
        ),
      ),
    ),
  ),
);

TunnMarkdown _md(String data, {ValueChanged<String>? onOpenLink}) =>
    TunnMarkdown(
      key: const ValueKey('md'),
      data: data,
      palette: AppPalette.tunn,
      brightness: Brightness.dark,
      onOpenLink: onOpenLink,
    );

Finder _byType(String name) =>
    find.byWidgetPredicate((w) => w.runtimeType.toString() == name);

void main() {
  group('TunnMarkdown', () {
    testWidgets('renders a full agent reply: heading, table, tasks, code, '
        'math', (tester) async {
      await tester.pumpWidget(_host(_md(_reply)));
      await tester.pump();

      expect(find.text('tunn.sh routing'), findsOneWidget);
      // Table cells are laid out as cells, not a pipe-delimited line.
      expect(find.text('transport'), findsOneWidget);
      expect(find.text('encrypted ssh -W'), findsOneWidget);
      expect(find.textContaining('|'), findsNothing);
      // Task items become checkboxes; the brackets are gone.
      expect(find.bySemanticsLabel('Completed task'), findsOneWidget);
      expect(find.bySemanticsLabel('Incomplete task'), findsOneWidget);
      expect(find.textContaining('[x]'), findsNothing);
      // The fence goes through our highlighted code block.
      expect(find.byType(TunnCodeBlock), findsOneWidget);
      expect(find.text('dart'), findsOneWidget);
      // TeX: no raw dollar-delimited source left, but prices stay prose.
      expect(find.textContaining(r'\int'), findsNothing);
      expect(find.textContaining('Costs \$5 and \$10'), findsOneWidget);
      // CJK prose renders as one wrapped paragraph.
      expect(find.textContaining('中文段落'), findsOneWidget);
      expect(tester.takeException(), isNull);
    });

    testWidgets('draws a mermaid flowchart natively at phone width', (
      tester,
    ) async {
      await tester.pumpWidget(_host(_md(_flow)));
      await tester.pump();
      expect(_byType('BuiltInMermaidDiagram'), findsOneWidget);
      // A parsed diagram (a failed one falls back to its source as text).
      expect(find.textContaining('flowchart LR'), findsNothing);
      final size = tester.getSize(_byType('BuiltInMermaidDiagram'));
      expect(size.width, lessThanOrEqualTo(390));
      expect(size.height, greaterThan(40));
      expect(tester.takeException(), isNull);

      // A tap opens it full screen, fitted to the width, pinch-zoomable.
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1;
      addTearDown(tester.view.reset);
      await tester.pump();
      await tester.tap(_byType('BuiltInMermaidDiagram'));
      await tester.pumpAndSettle();
      expect(find.byType(TunnMermaidViewer), findsOneWidget);
      expect(find.byType(InteractiveViewer), findsOneWidget);
      final full = tester.getRect(_byType('BuiltInMermaidDiagram').last);
      expect(full.left, greaterThanOrEqualTo(0));
      expect(full.right, lessThanOrEqualTo(390));
      expect(tester.takeException(), isNull);
    });

    testWidgets('a diagram on a phone carries the expand affordance', (
      tester,
    ) async {
      debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
      addTearDown(() => debugDefaultTargetPlatformOverride = null);
      await tester.pumpWidget(_host(_md(_flow)));
      await tester.pump();

      expect(_byType('BuiltInMermaidDiagram'), findsOneWidget);
      // A graph wider than the bubble scrolls sideways, so say so: nothing
      // else on a phone reveals that the diagram moves or opens full screen.
      expect(find.byKey(tunnMarkdownDiagramHintKey), findsOneWidget);
      expect(find.bySemanticsLabel('Expand diagram'), findsOneWidget);

      // The affordance is a hint, not a button: the tap still reaches the
      // diagram and opens the viewer.
      await tester.tap(_byType('BuiltInMermaidDiagram'));
      await tester.pumpAndSettle();
      expect(find.byType(TunnMermaidViewer), findsOneWidget);
      expect(tester.takeException(), isNull);
    });

    testWidgets('a desktop diagram keeps hover instead of the affordance', (
      tester,
    ) async {
      debugDefaultTargetPlatformOverride = TargetPlatform.macOS;
      addTearDown(() => debugDefaultTargetPlatformOverride = null);
      await tester.pumpWidget(_host(_md(_flow)));
      await tester.pump();

      expect(_byType('BuiltInMermaidDiagram'), findsOneWidget);
      // The package's own zoom control appears on hover here.
      expect(find.byKey(tunnMarkdownDiagramHintKey), findsNothing);
      expect(tester.takeException(), isNull);
    });

    testWidgets('a growing message keeps its settled blocks', (tester) async {
      const head = '# Plan\n\n$_flow\n';
      await tester.pumpWidget(_host(_md(head)));
      await tester.pump();
      final diagram = tester.state(_byType('BuiltInMermaidDiagram'));

      // The next poll re-sends the whole message, one paragraph longer.
      await tester.pumpWidget(_host(_md('$head\nNow wiring it.')));
      await tester.pump();
      expect(find.text('Now wiring it.'), findsOneWidget);
      // Same diagram state: the settled block was reused, not rebuilt from a
      // fresh parse.
      expect(tester.state(_byType('BuiltInMermaidDiagram')), same(diagram));
    });

    test('incremental parsing reuses the unchanged prefix', () {
      const engine = MarkdownEngine();
      final first = engine.parse(_reply, options: tunnMarkdownOptions);
      final result = const IncrementalMarkdownParser().parseIncremental(
        '$_reply\nOne more line.',
        previousDocument: first,
        options: tunnMarkdownOptions,
      );
      expect(result.reusedBlockCount, greaterThan(first.blocks.length - 2));
      expect(result.reparsedBlockCount, lessThanOrEqualTo(2));
    });

    test('a message grown in chunks parses like a one-shot parse', () {
      const engine = MarkdownEngine();
      const parser = IncrementalMarkdownParser();
      const full = '$_reply\n$_flow\nDone[^1].\n\n[^1]: Footnote body.\n';
      // Poll-sized chunks, cut mid-word and mid-fence as a growing reply is.
      var doc = engine.parse('', options: tunnMarkdownOptions);
      for (var end = 0; end < full.length; end += 37) {
        doc = parser
            .parseIncremental(
              full.substring(0, end),
              previousDocument: doc,
              options: tunnMarkdownOptions,
            )
            .document;
      }
      doc = parser
          .parseIncremental(
            full,
            previousDocument: doc,
            options: tunnMarkdownOptions,
          )
          .document;
      final oneShot = engine.parse(full, options: tunnMarkdownOptions);
      expect(doc.toHtml(), oneShot.toHtml());
      expect(
        doc.blocks.map((b) => b.runtimeType),
        oneShot.blocks.map((b) => b.runtimeType),
      );
    });

    testWidgets('footnotes render as a numbered section', (tester) async {
      await tester.pumpWidget(
        _host(_md('Routed via relay[^r].\n\n[^r]: Central relay, ssh -W.\n')),
      );
      await tester.pump();
      expect(find.textContaining('[^r]'), findsNothing);
      expect(find.textContaining('Central relay, ssh -W.'), findsOneWidget);
      expect(tester.takeException(), isNull);
    });

    testWidgets('an unterminated fence renders as code, not prose', (
      tester,
    ) async {
      // An agent mid-reply: the closing ``` has not arrived yet.
      await tester.pumpWidget(_host(_md('Run:\n\n```sh\nmake build\nmake te')));
      await tester.pump();
      expect(find.byType(TunnCodeBlock), findsOneWidget);
      expect(find.textContaining('```'), findsNothing);
      expect(tester.takeException(), isNull);
    });

    testWidgets(
      'a fenced code block renders colourised spans for the fence language',
      (tester) async {
        await tester.pumpWidget(
          _host(_md('```go\nfunc main() {\n\t// hi\n\tx := 1\n}\n```')),
        );
        await tester.pump();

        final block = find.byType(TunnCodeBlock);
        expect(block, findsOneWidget);
        final richText = tester.widget<Text>(
          find.descendant(
            of: block,
            matching: find.byWidgetPredicate(
              (w) => w is Text && w.textSpan != null,
            ),
          ),
        );
        final root = richText.textSpan! as TextSpan;
        final children = root.children!.whereType<TextSpan>().toList();
        final joined = children.map((s) => s.text ?? '').join();
        expect(joined, 'func main() {\n    // hi\n    x := 1\n}');
        final styles = children.map((s) => s.style).whereType<TextStyle>().toSet();
        expect(styles.length, greaterThanOrEqualTo(2));
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets('an unknown fence language renders with a single flat style', (
      tester,
    ) async {
      await tester.pumpWidget(
        _host(_md('```cobol\nDISPLAY "HELLO".\nSTOP RUN.\n```')),
      );
      await tester.pump();

      final block = find.byType(TunnCodeBlock);
      expect(block, findsOneWidget);
      final richText = tester.widget<Text>(
        find.descendant(
          of: block,
          matching: find.byWidgetPredicate(
            (w) => w is Text && w.textSpan != null,
          ),
        ),
      );
      final root = richText.textSpan! as TextSpan;
      final children = root.children!.whereType<TextSpan>().toList();
      final joined = children.map((s) => s.text ?? '').join();
      expect(joined, 'DISPLAY "HELLO".\nSTOP RUN.');
      final styles = children.map((s) => s.style).whereType<TextStyle>().toSet();
      expect(styles, hasLength(1));
      expect(tester.takeException(), isNull);
    });

    testWidgets('a long CJK paragraph wraps without spaces', (tester) async {
      final para = '这条隧道的第四跳走加密的隧道绕开中间节点' * 6;
      await tester.pumpWidget(_host(_md('$para `ssh -W` 结束。')));
      await tester.pump();
      final text = find.textContaining('这条隧道');
      expect(text, findsOneWidget);
      // Several lines inside the 366pt column, no horizontal overflow.
      final size = tester.getSize(text);
      expect(size.width, lessThanOrEqualTo(366));
      expect(size.height, greaterThan(3 * 15));
      // The code span keeps its monospace style inside the CJK run.
      final span = (tester.widget(text) as Text).textSpan!;
      final mono = <String>[];
      span.visitChildren((s) {
        final family = s.style?.fontFamily;
        if (s is TextSpan &&
            (s.text?.contains('ssh -W') ?? false) &&
            family != null) {
          mono.add(family);
        }
        return true;
      });
      expect(mono, isNotEmpty);
      expect(tester.takeException(), isNull);
    });

    testWidgets('opens http links and ignores everything else', (tester) async {
      final opened = <String>[];
      Future<void> tapLink(String markdown, String label) async {
        await tester.pumpWidget(
          _host(_md('see $markdown now', onOpenLink: opened.add)),
        );
        await tester.pump();
        // A refused link may render as plain text; tapping it must be inert.
        final range = find.textRange.ofSubstring(label);
        if (range.evaluate().isNotEmpty) {
          await tester.tapOnText(range);
        } else {
          expect(find.textContaining(label), findsOneWidget);
          await tester.tap(find.textContaining(label));
        }
      }

      await tapLink('[tunn](https://tunn.sh/docs)', 'tunn');
      expect(opened, ['https://tunn.sh/docs']);
      await tapLink('[bad](javascript:alert(1))', 'bad');
      await tapLink('[rel](docs/guide.md)', 'rel');
      await tapLink('[top](#plan)', 'top');
      expect(opened, ['https://tunn.sh/docs']);
    });

    testWidgets('an oversized document is cut, not thrown', (tester) async {
      final huge = 'word ' * ((tunnMarkdownMaxLength ~/ 5) + 100);
      await tester.pumpWidget(_host(_md(huge)));
      await tester.pump();
      expect(tester.takeException(), isNull);
    });

    testWidgets('golden: a diagram at phone width with the affordance', (
      tester,
    ) async {
      debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
      addTearDown(() => debugDefaultTargetPlatformOverride = null);
      tester.view.physicalSize = const Size(390, 620);
      tester.view.devicePixelRatio = 1;
      addTearDown(tester.view.reset);
      await tester.pumpWidget(_host(_md(_flow)));
      await tester.pumpAndSettle();
      await expectLater(
        find.byKey(const ValueKey('md')),
        matchesGoldenFile('goldens/tunn_markdown_diagram_phone.png'),
      );
    }, skip: !_goldenHost);

    testWidgets('golden: agent reply at phone width', (tester) async {
      tester.view.physicalSize = const Size(390, 1400);
      tester.view.devicePixelRatio = 1;
      addTearDown(tester.view.reset);
      await tester.pumpWidget(_host(_md('$_reply\n$_flow')));
      await tester.pump();
      await expectLater(
        find.byKey(const ValueKey('md')),
        matchesGoldenFile('goldens/tunn_markdown_reply.png'),
      );
    }, skip: !_goldenHost);
  });

  group('resolveFenceLanguage', () {
    test('maps fence info words and aliases to registered language ids', () {
      expect(resolveFenceLanguage('sh'), 'bash');
      expect(resolveFenceLanguage('GOLANG'), 'go');
      expect(resolveFenceLanguage('ts'), 'typescript');
      expect(resolveFenceLanguage('yml'), 'yaml');
      expect(resolveFenceLanguage('cs'), 'csharp');
      expect(resolveFenceLanguage('cobol'), isNull);
      expect(resolveFenceLanguage(null), isNull);
    });
  });
}

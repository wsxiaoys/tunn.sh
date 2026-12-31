import 'dart:async';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/share_to_agent_model.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/share_to_agent_sheet.dart';

import '../../support/terminal_test_harness.dart';

// Valid 1x1 transparent PNG bytes for testing Image.memory preview.
final Uint8List _kOneByOnePng = Uint8List.fromList(const <int>[
  0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D,
  0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
  0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4, 0x89, 0x00, 0x00, 0x00,
  0x0A, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
  0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00, 0x00, 0x00, 0x00, 0x49,
  0x45, 0x4E, 0x44, 0xAE, 0x42, 0x60, 0x82,
]);

DateTime _fixedClock() => DateTime(2026, 12, 13, 10, 30);

ShareToAgentNodeOption _node(
  String name, {
  bool online = true,
  bool recent = false,
  bool sleeping = false,
  List<String> harnesses = defaultShareToAgentHarnesses,
  List<String> recentDirs = const [],
  String? home,
  bool supportsCwd = true,
}) => ShareToAgentNodeOption(
  name: name,
  isOnline: online,
  isRecent: recent,
  isSleeping: sleeping,
  harnesses: harnesses,
  recentDirs: recentDirs,
  home: home,
  supportsCwd: supportsCwd,
);

ShareToAgentAttachment _att(
  String id,
  String fileName, {
  int size = 4096,
  bool image = true,
  String? localPath,
  Uint8List? thumb,
}) => ShareToAgentAttachment(
  id: id,
  fileName: fileName,
  sizeBytes: size,
  isImage: image,
  localPath: localPath,
  thumbnailBytes: thumb,
);

List<ShareToAgentNodeOption> _sampleNodes() => [
  _node(
    'dev-mini',
    online: false,
    recent: true,
    harnesses: const ['claude', 'codex'],
    recentDirs: const ['/home/dev/legacy'],
    home: '/home/dev',
  ),
  _node(
    'workstation-a',
    recent: true,
    harnesses: const ['', 'claude', 'codex', 'pi'],
    recentDirs: const ['/home/dev/project', '/home/dev/api'],
    home: '/home/dev',
  ),
  _node(
    'build-box',
    harnesses: const ['opencode', 'codex'],
    recentDirs: const ['/srv/builds/app'],
    home: '/home/builder',
  ),
];

Widget _sheetContainer(Widget child) => Align(
  alignment: Alignment.bottomCenter,
  child: Material(color: AppPalette.tunn.panelFor(Brightness.dark), child: child),
);

Future<void> _pumpShareSheet(
  WidgetTester tester, {
  String? sharedText,
  String? sharedUrl,
  List<ShareToAgentAttachment> attachments = const [],
  List<ShareToAgentNodeOption>? nodes,
  ValueChanged<ShareToAgentSubmission>? onSubmit,
  ShareToAgentAnnotateCallback? onAnnotateAttachment,
  ShareToAgentExecuteSubmitCallback? onExecuteSubmit,
  Duration simulateUploadDuration = Duration.zero,
}) => pumpTerminalApp(
  tester,
  _sheetContainer(
    ShareToAgentSheet(
      palette: AppPalette.tunn,
      brightness: Brightness.dark,
      payload: ShareToAgentPayload(
        sharedText: sharedText,
        sharedUrl: sharedUrl,
        attachments: attachments,
      ),
      nodes: nodes ?? _sampleNodes(),
      onSubmit: onSubmit ?? (_) {},
      onAnnotateAttachment: onAnnotateAttachment,
      onExecuteSubmit: onExecuteSubmit,
      simulateUploadDuration: simulateUploadDuration,
      clock: _fixedClock,
    ),
  ),
  theme: ThemeData.dark(),
);

VoidCallback? _submitOnPressed(WidgetTester tester) =>
    tester.widget<FilledButton>(find.byKey(shareToAgentSubmitKey)).onPressed;

Future<void> _tap(WidgetTester tester, Finder finder) async {
  await tester.tap(finder);
  await tester.pump();
}

Future<void> _tapKey(WidgetTester tester, Key key) => _tap(tester, find.byKey(key));

void main() {
  group('ShareToAgentPayload', () {
    test('combines shared text and url cleanly without duplication', () {
      expect(
        const ShareToAgentPayload(
          sharedText: 'Please investigate this issue',
          sharedUrl: 'https://example.com/issues/42',
        ).initialPromptText,
        'Please investigate this issue\nhttps://example.com/issues/42',
      );
      expect(
        const ShareToAgentPayload(
          sharedText: 'See https://example.com/issues/42 for context',
          sharedUrl: 'https://example.com/issues/42',
        ).initialPromptText,
        'See https://example.com/issues/42 for context',
      );
      expect(
        const ShareToAgentPayload(sharedUrl: 'https://example.com/docs').initialPromptText,
        'https://example.com/docs',
      );
    });

    test('deduplicates coding-agent harnesses case-insensitively', () {
      expect(
        _node(
          'workstation-a',
          harnesses: const ['', 'Claude', 'claude', 'CODEX', '  codex  ', 'Pi'],
        ).codingAgentHarnesses,
        const ['claude', 'codex', 'pi'],
      );
    });

    test(
      'returns empty codingAgentHarnesses when explicit harnesses are empty or shell-only',
      () {
        expect(_node('workstation-a', harnesses: const []).codingAgentHarnesses, isEmpty);
        expect(_node('workstation-a', harnesses: const ['', '   ']).codingAgentHarnesses, isEmpty);
        expect(
          _node('now-sandbox', online: false, sleeping: true).codingAgentHarnesses,
          defaultShareToAgentHarnesses,
        );
      },
    );

    test('composeShareToAgentPrompt joins prompt and uploaded paths cleanly', () {
      expect(
        composeShareToAgentPrompt(
          userPrompt: '  Inspect this screenshot  ',
          uploadedPathsText: '  ~/.cache/tunn.sh/uploads/2026-12-13/shot.png  ',
        ),
        'Inspect this screenshot\n~/.cache/tunn.sh/uploads/2026-12-13/shot.png',
      );
      expect(
        composeShareToAgentPrompt(userPrompt: '  Only prompt  ', uploadedPathsText: '   '),
        'Only prompt',
      );
      expect(
        composeShareToAgentPrompt(
          userPrompt: '   ',
          uploadedPathsText: '  ~/uploads/a.png ~/uploads/b.txt  ',
        ),
        '~/uploads/a.png ~/uploads/b.txt',
      );
      expect(composeShareToAgentPrompt(userPrompt: ' ', uploadedPathsText: ''), isEmpty);
    });

    test('ShareToAgentNodeOption.uploadDestinationDisplay resolves Windows custom dirs', () {
      final now = DateTime(2026, 12, 13, 10, 30);
      expect(
        const ShareToAgentNodeOption(
          name: 'win',
          isOnline: true,
          platform: 'windows/amd64',
          home: '/C:/Users/Alice',
          uploadDirectory: r'D:\uploads',
        ).uploadDestinationDisplay(now),
        '/D:/uploads',
      );
      expect(
        const ShareToAgentNodeOption(
          name: 'win',
          isOnline: true,
          platform: 'windows/amd64',
          home: '/C:/Users/Alice',
          uploadDirectory: 'C:/temp',
        ).uploadDestinationDisplay(now),
        '/C:/temp',
      );
      expect(
        const ShareToAgentNodeOption(
          name: 'win',
          isOnline: true,
          platform: 'windows/amd64',
          home: '/C:/Users/Alice',
          uploadDirectory: r'~\incoming',
        ).uploadDestinationDisplay(now),
        '~/incoming',
      );
    });
  });

  group('ShareToAgentSheet', () {
    testWidgets('never renders a Shell chip even if node lists empty harness', (
      tester,
    ) async {
      await _pumpShareSheet(tester, sharedText: 'Fix failing unit test');
      expect(find.byKey(shareToAgentHarnessKey('')), findsNothing);
      expect(find.text('Shell'), findsNothing);
      for (final h in const ['claude', 'codex', 'pi']) {
        expect(find.byKey(shareToAgentHarnessKey(h)), findsOneWidget);
      }
    });

    testWidgets(
      'selects default online node, disables offline node, and updates harnesses & recent dirs on switch',
      (tester) async {
        ShareToAgentSubmission? submitted;
        await _pumpShareSheet(
          tester,
          sharedText: 'Check build output',
          onSubmit: (s) => submitted = s,
        );

        expect(find.byKey(shareToAgentRecentDirKey('/home/dev/project')), findsOneWidget);
        expect(find.text('Start Claude Code'), findsOneWidget);

        // Tapping offline dev-mini does nothing.
        await _tapKey(tester, shareToAgentNodeKey('dev-mini'));
        expect(find.byKey(shareToAgentRecentDirKey('/home/dev/project')), findsOneWidget);

        // Pick recent dir on workstation-a, switch to build-box -> falls back to opencode.
        await _tapKey(tester, shareToAgentRecentDirKey('/home/dev/project'));
        await _tapKey(tester, shareToAgentNodeKey('build-box'));

        expect(find.byKey(shareToAgentHarnessKey('claude')), findsNothing);
        expect(find.byKey(shareToAgentHarnessKey('opencode')), findsOneWidget);
        expect(find.byKey(shareToAgentHarnessKey('codex')), findsOneWidget);
        expect(find.text('Start OpenCode'), findsOneWidget);
        expect(find.byKey(shareToAgentRecentDirKey('/srv/builds/app')), findsOneWidget);
        expect(find.byKey(shareToAgentRecentDirKey('/home/dev/project')), findsNothing);

        // Select codex on build-box, switch back to workstation-a -> codex preserved.
        await _tapKey(tester, shareToAgentHarnessKey('codex'));
        await _tapKey(tester, shareToAgentNodeKey('workstation-a'));
        expect(find.text('Start Codex'), findsOneWidget);

        await _tapKey(tester, shareToAgentSubmitKey);
        expect(submitted?.nodeName, 'workstation-a');
        expect(submitted?.harness, 'codex');
        expect(submitted?.cwd, isNull);
        expect(submitted?.prompt, 'Check build output');
      },
    );

    testWidgets(
      'prefills text/url into prompt and allows submitting with empty prompt when attachments exist',
      (tester) async {
        ShareToAgentSubmission? submitted;
        await _pumpShareSheet(
          tester,
          attachments: [_att('att-1', 'crash-screenshot.png', size: 245760, thumb: _kOneByOnePng)],
          onSubmit: (s) => submitted = s,
        );

        expect(find.text('Uploads to ~/.cache/tunn.sh/uploads/2026-12-13'), findsOneWidget);
        expect(find.text('Upload & Start Claude Code'), findsOneWidget);

        await _tapKey(tester, shareToAgentSubmitKey);
        expect(submitted?.nodeName, 'workstation-a');
        expect(submitted?.harness, 'claude');
        expect(submitted?.prompt, isEmpty);
        expect(submitted?.attachments.single.fileName, 'crash-screenshot.png');
      },
    );

    testWidgets('removing all attachments with empty prompt disables submit', (
      tester,
    ) async {
      var submitted = false;
      await _pumpShareSheet(
        tester,
        attachments: [_att('att-log', 'build.log', image: false)],
        onSubmit: (_) => submitted = true,
      );

      expect(find.byKey(shareToAgentAttachmentAnnotateKey('att-log')), findsNothing);
      await _tapKey(tester, shareToAgentAttachmentRemoveKey('att-log'));
      expect(find.byKey(shareToAgentAttachmentKey('att-log')), findsNothing);
      expect(find.text('Add a prompt or attachment to start.'), findsOneWidget);
      expect(_submitOnPressed(tester), isNull);

      await _tapKey(tester, shareToAgentSubmitKey);
      expect(submitted, isFalse);

      await tester.enterText(find.byKey(shareToAgentPromptFieldKey), 'Summarize recent commits');
      await tester.pump();
      expect(_submitOnPressed(tester), isNotNull);
    });

    testWidgets('image markup action marks attachment as annotated', (
      tester,
    ) async {
      ShareToAgentSubmission? submitted;
      await _pumpShareSheet(
        tester,
        attachments: [_att('img-1', 'layout-bug.png', size: 512000, thumb: _kOneByOnePng)],
        onSubmit: (s) => submitted = s,
      );

      expect(find.text('Marked up'), findsNothing);
      await _tapKey(tester, shareToAgentAttachmentAnnotateKey('img-1'));
      expect(find.text('Marked up'), findsOneWidget);

      await _tapKey(tester, shareToAgentSubmitKey);
      expect(submitted?.attachments.single.markupApplied, isTrue);
    });

    testWidgets(
      'shows simulated uploading state before delivering final submission payload',
      (tester) async {
        ShareToAgentSubmission? submitted;
        await _pumpShareSheet(
          tester,
          sharedText: 'Inspect this crash',
          sharedUrl: 'https://example.com/run/99',
          attachments: [
            _att('img-1', 'screen.png', size: 120000),
            _att('doc-2', 'trace.txt', size: 2048, image: false),
          ],
          simulateUploadDuration: const Duration(milliseconds: 300),
          onSubmit: (s) => submitted = s,
        );

        await _tapKey(tester, shareToAgentRecentDirKey('/home/dev/project'));
        await _tapKey(tester, shareToAgentSubmitKey);

        expect(find.byKey(shareToAgentUploadingBannerKey), findsOneWidget);
        expect(find.text('Uploading 2 files…'), findsOneWidget);
        expect(
          find.descendant(
            of: find.byKey(shareToAgentUploadingBannerKey),
            matching: find.text('~/.cache/tunn.sh/uploads/2026-12-13'),
          ),
          findsOneWidget,
        );
        expect(submitted, isNull);

        await tester.pump(const Duration(milliseconds: 300));
        await tester.pump();

        expect(find.byKey(shareToAgentUploadingBannerKey), findsNothing);
        expect(submitted?.nodeName, 'workstation-a');
        expect(submitted?.harness, 'claude');
        expect(submitted?.cwd, '/home/dev/project');
        expect(submitted?.prompt, 'Inspect this crash\nhttps://example.com/run/99');
        expect(submitted?.attachments, hasLength(2));
      },
    );

    testWidgets(
      'empty-online-nodes state disables submit and shows informative message',
      (tester) async {
        await _pumpShareSheet(
          tester,
          sharedText: 'Run tests',
          nodes: [_node('dev-mini', online: false, harnesses: const ['claude'])],
        );
        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsOneWidget);
        expect(find.textContaining('No online nodes available'), findsOneWidget);
        expect(_submitOnPressed(tester), isNull);
      },
    );

    testWidgets('showShareToAgentSheet opens modal sheet and returns submission', (
      tester,
    ) async {
      ShareToAgentSubmission? result;
      await pumpTerminalApp(
        tester,
        Builder(
          builder: (context) => ElevatedButton(
            onPressed: () async {
              result = await showShareToAgentSheet(
                context: context,
                palette: AppPalette.tunn,
                brightness: Brightness.dark,
                payload: const ShareToAgentPayload(sharedUrl: 'https://example.com/pr/12'),
                nodes: _sampleNodes(),
                clock: _fixedClock,
              );
            },
            child: const Text('Open'),
          ),
        ),
        theme: ThemeData.dark(),
      );

      await tester.tap(find.text('Open'));
      await pumpTransition(tester);
      expect(find.byKey(shareToAgentSheetKey), findsOneWidget);

      await tester.tap(find.byKey(shareToAgentSubmitKey));
      await pumpTransition(tester);
      expect(result?.nodeName, 'workstation-a');
      expect(result?.harness, 'claude');
      expect(result?.prompt, 'https://example.com/pr/12');
    });

    testWidgets(
      'didUpdateWidget switches away when selected node goes offline and recovers when a node comes online',
      (tester) async {
        ShareToAgentSubmission? submitted;
        var currentNodes = _sampleNodes();
        late StateSetter rebuildParent;

        await pumpTerminalApp(
          tester,
          StatefulBuilder(
            builder: (_, setState) {
              rebuildParent = setState;
              return _sheetContainer(
                ShareToAgentSheet(
                  palette: AppPalette.tunn,
                  brightness: Brightness.dark,
                  payload: const ShareToAgentPayload(sharedText: 'Reconcile node state'),
                  nodes: currentNodes,
                  onSubmit: (s) => submitted = s,
                  clock: _fixedClock,
                ),
              );
            },
          ),
          theme: ThemeData.dark(),
        );
        expect(find.text('Start Claude Code'), findsOneWidget);

        // Selected workstation-a goes offline -> falls back to build-box.
        rebuildParent(() {
          currentNodes = [
            _node(
              'workstation-a',
              online: false,
              recent: true,
              harnesses: const ['claude'],
              recentDirs: const ['/home/dev/project'],
              home: '/home/dev',
            ),
            _node(
              'build-box',
              harnesses: const ['opencode'],
              recentDirs: const ['/srv/builds/app'],
              home: '/home/builder',
            ),
          ];
        });
        await tester.pump();
        expect(find.text('Start OpenCode'), findsOneWidget);
        expect(find.byKey(shareToAgentRecentDirKey('/srv/builds/app')), findsOneWidget);

        // All nodes go offline -> banner appears and submit disables.
        rebuildParent(() {
          currentNodes = [
            _node('workstation-a', online: false, harnesses: const ['claude']),
            _node('build-box', online: false, harnesses: const ['opencode']),
          ];
        });
        await tester.pump();
        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsOneWidget);
        expect(_submitOnPressed(tester), isNull);

        // A node comes back online -> auto-selects it and re-enables submit.
        rebuildParent(() {
          currentNodes = [_node('workstation-a', harnesses: const ['codex'])];
        });
        await tester.pump();
        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsNothing);
        expect(find.text('Start Codex'), findsOneWidget);

        await _tapKey(tester, shareToAgentSubmitKey);
        expect(submitted?.nodeName, 'workstation-a');
        expect(submitted?.harness, 'codex');
      },
    );

    testWidgets(
      'async onAnnotateAttachment guards re-entrancy, handles updated/null results, and ignores completion after unmount',
      (tester) async {
        ShareToAgentSubmission? submitted;
        var callCount = 0;
        var completer = Completer<ShareToAgentAttachment?>();
        final screenshot = _att('img-async', 'capture.png', size: 64000);

        await _pumpShareSheet(
          tester,
          attachments: [screenshot],
          onAnnotateAttachment: (_) {
            callCount += 1;
            return completer.future;
          },
          onSubmit: (s) => submitted = s,
        );

        final annotateKey = shareToAgentAttachmentAnnotateKey('img-async');
        await _tapKey(tester, annotateKey);
        expect(callCount, 1);
        expect(_submitOnPressed(tester), isNull);

        // Overlapping tap ignored while in flight.
        await _tapKey(tester, annotateKey);
        expect(callCount, 1);

        // Null completion leaves attachment unchanged and re-enables submit.
        completer.complete(null);
        await tester.pump();
        expect(find.text('Marked up'), findsNothing);
        expect(_submitOnPressed(tester), isNotNull);

        // Second tap completes with updated attachment.
        completer = Completer<ShareToAgentAttachment?>();
        await _tapKey(tester, annotateKey);
        completer.complete(screenshot.copyWith(markupApplied: true));
        await tester.pump();
        expect(find.text('Marked up'), findsOneWidget);

        // Third tap, then unmount before completion -> no error.
        completer = Completer<ShareToAgentAttachment?>();
        await _tapKey(tester, annotateKey);
        await pumpTerminalApp(tester, const SizedBox.shrink(), scaffold: false);
        completer.complete(screenshot.copyWith(markupApplied: false));
        await tester.pump();
        expect(submitted, isNull);
      },
    );

    testWidgets(
      're-formats preserved directory for new node home on switch and supports inline directory pill editing',
      (tester) async {
        ShareToAgentSubmission? submitted;
        await _pumpShareSheet(
          tester,
          sharedText: 'Run linter',
          nodes: [
            _node(
              'workstation-a',
              recent: true,
              harnesses: const ['claude'],
              recentDirs: const ['/home/dev/shared'],
              home: '/home/dev',
            ),
            _node(
              'build-box',
              harnesses: const ['claude'],
              recentDirs: const ['/home/dev/shared'],
              home: '/home/builder',
            ),
          ],
          onSubmit: (s) => submitted = s,
        );

        await _tapKey(tester, shareToAgentRecentDirKey('/home/dev/shared'));
        expect(find.text('~/shared'), findsOneWidget);

        await _tapKey(tester, shareToAgentNodeKey('build-box'));
        expect(find.text('/home/dev/shared'), findsOneWidget);

        await _tapKey(tester, shareToAgentDirectoryPillKey);
        await tester.enterText(find.byKey(shareToAgentDirectoryFieldKey), '~/custom-repo');
        await tester.pump();

        await _tapKey(tester, shareToAgentSubmitKey);
        expect(submitted?.nodeName, 'build-box');
        expect(submitted?.cwd, '/home/builder/custom-repo');
      },
    );

    testWidgets('hides directory controls when supportsCwd is false', (
      tester,
    ) async {
      ShareToAgentSubmission? submitted;
      await _pumpShareSheet(
        tester,
        sharedText: 'Inspect logs',
        nodes: [
          _node(
            'dev-mini',
            harnesses: const ['claude'],
            recentDirs: const ['/home/dev/project'],
            home: '/home/dev',
            supportsCwd: false,
          ),
        ],
        onSubmit: (s) => submitted = s,
      );

      expect(find.byKey(shareToAgentDirectoryPillKey), findsNothing);
      expect(find.byKey(shareToAgentRecentDirKey('/home/dev/project')), findsNothing);
      await _tapKey(tester, shareToAgentSubmitKey);
      expect(submitted, isNotNull);
      expect(submitted!.cwd, isNull);
    });

    testWidgets('empty nodes list shows no-online-nodes banner and disables submit', (
      tester,
    ) async {
      await _pumpShareSheet(tester, sharedText: 'Hello', nodes: const []);
      expect(find.byKey(shareToAgentNoOnlineNodesKey), findsOneWidget);
      expect(_submitOnPressed(tester), isNull);
    });

    testWidgets(
      'onExecuteSubmit reports live progress, locks PopScope during upload, shows inline error on failure, and preserves state for retry',
      (tester) async {
        ShareToAgentSubmission? completedSubmission;
        late Completer<String?> attemptCompleter;
        late ShareToAgentProgressCallback capturedProgress;
        var attempts = 0;

        await _pumpShareSheet(
          tester,
          sharedText: 'Explain this diagram',
          attachments: [
            _att('att-err', 'diagram.png', localPath: '/tmp/diagram.png', thumb: _kOneByOnePng),
          ],
          onExecuteSubmit: (_, onProgress) {
            attempts += 1;
            capturedProgress = onProgress;
            return (attemptCompleter = Completer<String?>()).future;
          },
          onSubmit: (s) => completedSubmission = s,
        );

        expect(tester.widget<PopScope>(find.byType(PopScope)).canPop, isTrue);

        // First attempt: uploading state + live progress updates.
        await _tapKey(tester, shareToAgentSubmitKey);
        expect(attempts, 1);
        expect(find.byKey(shareToAgentUploadingBannerKey), findsOneWidget);
        expect(tester.widget<PopScope>(find.byType(PopScope)).canPop, isFalse);

        capturedProgress(0.45, 'Uploading diagram.png…');
        await tester.pump();
        expect(find.text('Uploading diagram.png…'), findsOneWidget);
        expect(
          tester.widget<LinearProgressIndicator>(find.byType(LinearProgressIndicator)).value,
          closeTo(0.45, 0.001),
        );

        // Failure unlocks PopScope, shows inline error, preserves prompt + attachment.
        attemptCompleter.complete('SFTP upload failed: permission denied');
        await tester.pump();
        expect(completedSubmission, isNull);
        expect(find.byKey(shareToAgentUploadingBannerKey), findsNothing);
        expect(find.byKey(shareToAgentErrorBannerKey), findsOneWidget);
        expect(find.text('SFTP upload failed: permission denied'), findsOneWidget);
        expect(tester.widget<PopScope>(find.byType(PopScope)).canPop, isTrue);
        expect(find.byKey(shareToAgentAttachmentKey('att-err')), findsOneWidget);
        expect(find.text('Explain this diagram'), findsOneWidget);

        // Retry succeeds with preserved payload.
        await _tapKey(tester, shareToAgentSubmitKey);
        expect(attempts, 2);
        expect(find.byKey(shareToAgentErrorBannerKey), findsNothing);

        attemptCompleter.complete(null);
        await tester.pump();
        expect(completedSubmission?.prompt, 'Explain this diagram');
        expect(completedSubmission?.attachments.single.localPath, '/tmp/diagram.png');
      },
    );

    testWidgets(
      'onExecuteSubmit catches thrown exceptions and renders inline error banner',
      (tester) async {
        ShareToAgentSubmission? completedSubmission;
        await _pumpShareSheet(
          tester,
          sharedText: 'Check logs',
          onExecuteSubmit: (_, _) async => throw StateError('Connection reset'),
          onSubmit: (s) => completedSubmission = s,
        );

        await _tapKey(tester, shareToAgentSubmitKey);
        expect(completedSubmission, isNull);
        expect(find.byKey(shareToAgentErrorBannerKey), findsOneWidget);
        expect(find.textContaining('Connection reset'), findsOneWidget);
      },
    );

    testWidgets(
      'renders sleeping node with warning dot and sleeping label and allows selecting it while keeping offline non-selectable',
      (tester) async {
        ShareToAgentSubmission? submitted;
        await _pumpShareSheet(
          tester,
          sharedText: 'Hello',
          nodes: [
            _node('workstation-a', recent: true, harnesses: const ['claude']),
            _node('now-sandbox', online: false, sleeping: true),
            _node('dev-mini', online: false),
          ],
          onSubmit: (s) => submitted = s,
        );

        final sleepingChip = find.byKey(shareToAgentNodeKey('now-sandbox'));
        final offlineChip = find.byKey(shareToAgentNodeKey('dev-mini'));
        expect(find.descendant(of: sleepingChip, matching: find.text('sleeping')), findsOneWidget);
        expect(find.descendant(of: offlineChip, matching: find.text('offline')), findsOneWidget);

        final dot = tester.widget<Container>(
          find.descendant(of: sleepingChip, matching: find.byType(Container)).first,
        );
        expect((dot.decoration! as BoxDecoration).color, AppPalette.tunn.warningFor(Brightness.dark));

        await _tap(tester, sleepingChip);
        await _tap(tester, offlineChip);
        await _tapKey(tester, shareToAgentSubmitKey);
        expect(submitted?.nodeName, 'now-sandbox');
      },
    );

    testWidgets(
      'auto-selects sleeping node when no online nodes are available',
      (tester) async {
        ShareToAgentSubmission? submitted;
        await _pumpShareSheet(
          tester,
          sharedText: 'Wake up',
          nodes: [
            _node('now-sandbox', online: false, sleeping: true),
            _node('dev-mini', online: false),
          ],
          onSubmit: (s) => submitted = s,
        );

        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsNothing);
        await _tapKey(tester, shareToAgentSubmitKey);
        expect(submitted?.nodeName, 'now-sandbox');
      },
    );

    testWidgets(
      'handles node with zero coding agents cleanly without fallback and enables submit on switch',
      (tester) async {
        ShareToAgentSubmission? submitted;
        await _pumpShareSheet(
          tester,
          sharedText: 'Investigate bug',
          nodes: [
            _node('bare-box', recent: true, harnesses: const []),
            _node('workstation-a', harnesses: const ['codex']),
          ],
          onSubmit: (s) => submitted = s,
        );

        expect(tester.takeException(), isNull);
        expect(find.byKey(shareToAgentNoAgentsKey), findsOneWidget);
        expect(find.text('No coding agents available on bare-box.'), findsOneWidget);
        for (final id in defaultShareToAgentHarnesses) {
          expect(find.byKey(shareToAgentHarnessKey(id)), findsNothing);
        }
        expect(_submitOnPressed(tester), isNull);

        await _tapKey(tester, shareToAgentNodeKey('workstation-a'));
        expect(find.byKey(shareToAgentNoAgentsKey), findsNothing);
        expect(find.byKey(shareToAgentHarnessKey('codex')), findsOneWidget);
        expect(find.text('Start Codex'), findsOneWidget);

        await _tapKey(tester, shareToAgentSubmitKey);
        expect(submitted?.nodeName, 'workstation-a');
        expect(submitted?.harness, 'codex');
      },
    );

    testWidgets(
      'showShareToAgentSheet updates live via nodesListenable and nodesBuilder from empty to online',
      (tester) async {
        ShareToAgentSubmission? result;
        final nodesNotifier = ValueNotifier<List<ShareToAgentNodeOption>>(
          const [],
        );
        addTearDown(nodesNotifier.dispose);

        await pumpTerminalApp(
          tester,
          Builder(
            builder: (context) => ElevatedButton(
              onPressed: () async {
                result = await showShareToAgentSheet(
                  context: context,
                  palette: AppPalette.tunn,
                  brightness: Brightness.dark,
                  payload: const ShareToAgentPayload(
                    sharedText: 'Warm resume share',
                  ),
                  nodes: nodesNotifier.value,
                  nodesListenable: nodesNotifier,
                  nodesBuilder: () => nodesNotifier.value,
                  clock: _fixedClock,
                );
              },
              child: const Text('Open'),
            ),
          ),
          theme: ThemeData.dark(),
        );

        await tester.tap(find.text('Open'));
        await pumpTransition(tester);
        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsOneWidget);
        expect(_submitOnPressed(tester), isNull);

        nodesNotifier.value = [
          _node(
            'workstation-a',
            harnesses: const ['claude', 'codex'],
            recentDirs: const ['/home/dev/project'],
            home: '/home/dev',
          ),
        ];
        await tester.pump();

        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsNothing);
        expect(find.text('Start Claude Code'), findsOneWidget);
        expect(_submitOnPressed(tester), isNotNull);

        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await pumpTransition(tester);
        expect(result?.nodeName, 'workstation-a');
        expect(result?.harness, 'claude');
        expect(result?.cwd, isNull);
      },
    );

    testWidgets(
      'didUpdateWidget guards active upload against live node mutation and reconciles after upload failure without clearing error',
      (tester) async {
        ShareToAgentSubmission? submitted;
        var currentNodes = [
          _node(
            'workstation-a',
            recent: true,
            harnesses: const ['claude', 'codex'],
            recentDirs: const ['/home/dev/project'],
            home: '/home/dev',
          ),
          _node(
            'build-box',
            harnesses: const ['opencode'],
            recentDirs: const ['/srv/builds/app'],
            home: '/home/builder',
          ),
        ];
        late StateSetter rebuildParent;
        late Completer<String?> attemptCompleter;

        await pumpTerminalApp(
          tester,
          StatefulBuilder(
            builder: (_, setState) {
              rebuildParent = setState;
              return _sheetContainer(
                ShareToAgentSheet(
                  palette: AppPalette.tunn,
                  brightness: Brightness.dark,
                  payload: const ShareToAgentPayload(
                    sharedText: 'Upload while room refreshes',
                  ),
                  nodes: currentNodes,
                  onExecuteSubmit: (_, _) =>
                      (attemptCompleter = Completer<String?>()).future,
                  onSubmit: (s) => submitted = s,
                  clock: _fixedClock,
                ),
              );
            },
          ),
          theme: ThemeData.dark(),
        );

        await _tapKey(tester, shareToAgentHarnessKey('codex'));
        await _tapKey(tester, shareToAgentDirectoryPillKey);
        await tester.enterText(
          find.byKey(shareToAgentDirectoryFieldKey),
          '~/custom-work',
        );
        await tester.pump();
        await _tapKey(tester, shareToAgentSubmitKey);

        expect(find.byKey(shareToAgentUploadingBannerKey), findsOneWidget);

        // Live room update takes workstation-a offline mid-upload.
        rebuildParent(() {
          currentNodes = [
            _node(
              'workstation-a',
              online: false,
              harnesses: const ['claude', 'codex'],
              home: '/home/dev',
            ),
            _node(
              'build-box',
              harnesses: const ['opencode'],
              recentDirs: const ['/srv/builds/app'],
              home: '/home/builder',
            ),
          ];
        });
        await tester.pump();

        // While uploading, selected node, harness, and directory must stay intact.
        expect(find.byKey(shareToAgentUploadingBannerKey), findsOneWidget);
        expect(find.text('Starting Codex…'), findsOneWidget);
        expect(find.text('~/custom-work'), findsOneWidget);
        expect(find.byKey(shareToAgentHarnessKey('codex')), findsOneWidget);

        // Upload fails -> error is preserved AND deferred reconcile switches to build-box.
        attemptCompleter.complete('Connection lost to workstation-a');
        await tester.pump();

        expect(submitted, isNull);
        expect(find.byKey(shareToAgentUploadingBannerKey), findsNothing);
        expect(find.byKey(shareToAgentErrorBannerKey), findsOneWidget);
        expect(find.text('Connection lost to workstation-a'), findsOneWidget);
        expect(find.text('Start OpenCode'), findsOneWidget);
        expect(
          find.byKey(shareToAgentRecentDirKey('/srv/builds/app')),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'live node refresh preserves user node, harness, and custom directory and clears stale submitError on node switch',
      (tester) async {
        ShareToAgentSubmission? submitted;
        var currentNodes = [
          _node(
            'workstation-a',
            recent: true,
            harnesses: const ['claude', 'codex'],
            recentDirs: const ['/home/dev/project'],
            home: '/home/dev',
          ),
          _node(
            'build-box',
            harnesses: const ['opencode', 'codex'],
            recentDirs: const ['/srv/builds/app'],
            home: '/home/builder',
          ),
        ];
        late StateSetter rebuildParent;
        var failNext = true;

        await pumpTerminalApp(
          tester,
          StatefulBuilder(
            builder: (_, setState) {
              rebuildParent = setState;
              return _sheetContainer(
                ShareToAgentSheet(
                  palette: AppPalette.tunn,
                  brightness: Brightness.dark,
                  payload: const ShareToAgentPayload(
                    sharedText: 'Keep selections',
                  ),
                  nodes: currentNodes,
                  onExecuteSubmit: (_, _) async =>
                      failNext ? 'Workstation timed out' : null,
                  onSubmit: (s) => submitted = s,
                  clock: _fixedClock,
                ),
              );
            },
          ),
          theme: ThemeData.dark(),
        );

        await _tapKey(tester, shareToAgentHarnessKey('codex'));
        await _tapKey(tester, shareToAgentDirectoryPillKey);
        await tester.enterText(
          find.byKey(shareToAgentDirectoryFieldKey),
          '~/my-feature',
        );
        await tester.pump();

        // Trigger a submit error on workstation-a.
        await _tapKey(tester, shareToAgentSubmitKey);
        expect(find.byKey(shareToAgentErrorBannerKey), findsOneWidget);
        expect(find.text('Workstation timed out'), findsOneWidget);

        // Same node refreshed -> selections, custom dir, and current node error preserved.
        rebuildParent(() {
          currentNodes = [
            _node(
              'workstation-a',
              recent: true,
              harnesses: const ['claude', 'codex', 'pi'],
              recentDirs: const ['/home/dev/project', '/home/dev/new-dir'],
              home: '/home/dev',
            ),
            _node(
              'build-box',
              harnesses: const ['opencode', 'codex'],
              recentDirs: const ['/srv/builds/app'],
              home: '/home/builder',
            ),
          ];
        });
        await tester.pump();

        expect(find.text('Start Codex'), findsOneWidget);
        expect(find.text('~/my-feature'), findsOneWidget);
        expect(
          find.byKey(shareToAgentRecentDirKey('/home/dev/new-dir')),
          findsOneWidget,
        );
        expect(find.byKey(shareToAgentErrorBannerKey), findsOneWidget);

        // Switching to a different node via live refresh clears stale submitError.
        rebuildParent(() {
          currentNodes = [
            _node(
              'workstation-a',
              online: false,
              harnesses: const ['claude', 'codex'],
              home: '/home/dev',
            ),
            _node(
              'build-box',
              harnesses: const ['opencode', 'codex'],
              recentDirs: const ['/srv/builds/app'],
              home: '/home/builder',
            ),
          ];
        });
        await tester.pump();

        expect(find.byKey(shareToAgentErrorBannerKey), findsNothing);
        expect(find.text('Start Codex'), findsOneWidget);

        failNext = false;
        await _tapKey(tester, shareToAgentSubmitKey);
        expect(submitted?.nodeName, 'build-box');
        expect(submitted?.harness, 'codex');
        expect(submitted?.cwd, isNull);
      },
    );
  });
}

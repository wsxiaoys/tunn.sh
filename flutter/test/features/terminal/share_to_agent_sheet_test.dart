import 'dart:async';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/share_to_agent_model.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/share_to_agent_sheet.dart';

// Valid 1x1 transparent PNG bytes for testing Image.memory preview.
final Uint8List _kOneByOnePng = Uint8List.fromList(const <int>[
  0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, // PNG signature
  0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52, // IHDR
  0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, // 1x1
  0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4, 0x89,
  0x00, 0x00, 0x00, 0x0A, 0x49, 0x44, 0x41, 0x54, // IDAT
  0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00, 0x05, 0x00, 0x01,
  0x0D, 0x0A, 0x2D, 0xB4,
  0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, // IEND
  0xAE, 0x42, 0x60, 0x82,
]);

DateTime _fixedClock() => DateTime(2026, 12, 13, 10, 30);

List<ShareToAgentNodeOption> _sampleNodes() => const <ShareToAgentNodeOption>[
  ShareToAgentNodeOption(
    name: 'dev-mini',
    isOnline: false,
    isRecent: true,
    harnesses: <String>['claude', 'codex'],
    recentDirs: <String>['/home/dev/legacy'],
    home: '/home/dev',
  ),
  ShareToAgentNodeOption(
    name: 'workstation-a',
    isOnline: true,
    isRecent: true,
    harnesses: <String>['', 'claude', 'codex', 'pi'],
    recentDirs: <String>['/home/dev/project', '/home/dev/api'],
    home: '/home/dev',
  ),
  ShareToAgentNodeOption(
    name: 'build-box',
    isOnline: true,
    harnesses: <String>['opencode', 'codex'],
    recentDirs: <String>['/srv/builds/app'],
    home: '/home/builder',
  ),
];

Widget _wrapSheet(Widget child) {
  return MaterialApp(
    theme: ThemeData.dark(),
    home: Scaffold(
      body: Align(
        alignment: Alignment.bottomCenter,
        child: Material(
          color: AppPalette.tunn.panelFor(Brightness.dark),
          child: child,
        ),
      ),
    ),
  );
}

void main() {
  group('ShareToAgentPayload', () {
    test('combines shared text and url cleanly without duplication', () {
      const combined = ShareToAgentPayload(
        sharedText: 'Please investigate this issue',
        sharedUrl: 'https://example.com/issues/42',
      );
      expect(
        combined.initialPromptText,
        'Please investigate this issue\nhttps://example.com/issues/42',
      );

      const alreadyIncluded = ShareToAgentPayload(
        sharedText: 'See https://example.com/issues/42 for context',
        sharedUrl: 'https://example.com/issues/42',
      );
      expect(
        alreadyIncluded.initialPromptText,
        'See https://example.com/issues/42 for context',
      );

      const urlOnly = ShareToAgentPayload(
        sharedUrl: 'https://example.com/docs',
      );
      expect(urlOnly.initialPromptText, 'https://example.com/docs');
    });

    test('deduplicates coding-agent harnesses case-insensitively', () {
      const node = ShareToAgentNodeOption(
        name: 'workstation-a',
        isOnline: true,
        harnesses: <String>['', 'Claude', 'claude', 'CODEX', '  codex  ', 'Pi'],
      );
      expect(node.codingAgentHarnesses, <String>['claude', 'codex', 'pi']);
    });

    test(
      'returns empty codingAgentHarnesses when explicit harnesses are empty or shell-only',
      () {
        const emptyNode = ShareToAgentNodeOption(
          name: 'workstation-a',
          isOnline: true,
          harnesses: <String>[],
        );
        expect(emptyNode.codingAgentHarnesses, isEmpty);

        const shellOnlyNode = ShareToAgentNodeOption(
          name: 'workstation-a',
          isOnline: true,
          harnesses: <String>['', '   '],
        );
        expect(shellOnlyNode.codingAgentHarnesses, isEmpty);

        const defaultNode = ShareToAgentNodeOption(
          name: 'now-sandbox',
          isOnline: false,
          isSleeping: true,
        );
        expect(defaultNode.codingAgentHarnesses, defaultShareToAgentHarnesses);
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
        composeShareToAgentPrompt(
          userPrompt: '  Only prompt  ',
          uploadedPathsText: '   ',
        ),
        'Only prompt',
      );
      expect(
        composeShareToAgentPrompt(
          userPrompt: '   ',
          uploadedPathsText: '  ~/uploads/a.png ~/uploads/b.txt  ',
        ),
        '~/uploads/a.png ~/uploads/b.txt',
      );
      expect(
        composeShareToAgentPrompt(userPrompt: ' ', uploadedPathsText: ''),
        isEmpty,
      );
    });
  });

  group('ShareToAgentSheet', () {
    testWidgets('never renders a Shell chip even if node lists empty harness', (
      tester,
    ) async {
      await tester.pumpWidget(
        _wrapSheet(
          ShareToAgentSheet(
            palette: AppPalette.tunn,
            brightness: Brightness.dark,
            payload: const ShareToAgentPayload(
              sharedText: 'Fix failing unit test',
            ),
            nodes: _sampleNodes(),
            onSubmit: (_) {},
            clock: _fixedClock,
          ),
        ),
      );

      expect(find.byKey(shareToAgentHarnessKey('')), findsNothing);
      expect(find.text('Shell'), findsNothing);
      expect(find.byKey(shareToAgentHarnessKey('claude')), findsOneWidget);
      expect(find.byKey(shareToAgentHarnessKey('codex')), findsOneWidget);
      expect(find.byKey(shareToAgentHarnessKey('pi')), findsOneWidget);
    });

    testWidgets(
      'selects default online node, disables offline node, and updates harnesses & recent dirs on switch',
      (tester) async {
        ShareToAgentSubmission? submitted;

        await tester.pumpWidget(
          _wrapSheet(
            ShareToAgentSheet(
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              payload: const ShareToAgentPayload(
                sharedText: 'Check build output',
              ),
              nodes: _sampleNodes(),
              onSubmit: (submission) => submitted = submission,
              clock: _fixedClock,
            ),
          ),
        );

        // Default is workstation-a (first online recent node), not offline dev-mini.
        expect(
          find.byKey(shareToAgentRecentDirKey('/home/dev/project')),
          findsOneWidget,
        );
        expect(find.text('Start Claude Code'), findsOneWidget);

        // Tapping offline dev-mini does nothing.
        await tester.tap(find.byKey(shareToAgentNodeKey('dev-mini')));
        await tester.pumpAndSettle();
        expect(
          find.byKey(shareToAgentRecentDirKey('/home/dev/project')),
          findsOneWidget,
        );

        // Pick a recent dir on workstation-a, then switch to build-box.
        // claude is not on build-box, so harness falls back to opencode, and
        // recent dirs switch to build-box's dirs.
        await tester.tap(
          find.byKey(shareToAgentRecentDirKey('/home/dev/project')),
        );
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(shareToAgentNodeKey('build-box')));
        await tester.pumpAndSettle();

        expect(find.byKey(shareToAgentHarnessKey('claude')), findsNothing);
        expect(find.byKey(shareToAgentHarnessKey('opencode')), findsOneWidget);
        expect(find.byKey(shareToAgentHarnessKey('codex')), findsOneWidget);
        expect(find.text('Start OpenCode'), findsOneWidget);
        expect(
          find.byKey(shareToAgentRecentDirKey('/srv/builds/app')),
          findsOneWidget,
        );
        expect(
          find.byKey(shareToAgentRecentDirKey('/home/dev/project')),
          findsNothing,
        );

        // Select codex on build-box, switch back to workstation-a -> codex is preserved.
        await tester.tap(find.byKey(shareToAgentHarnessKey('codex')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(shareToAgentNodeKey('workstation-a')));
        await tester.pumpAndSettle();
        expect(find.text('Start Codex'), findsOneWidget);

        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pumpAndSettle();

        expect(submitted, isNotNull);
        expect(submitted!.nodeName, 'workstation-a');
        expect(submitted!.harness, 'codex');
        expect(submitted!.cwd, isNull);
        expect(submitted!.prompt, 'Check build output');
      },
    );

    testWidgets(
      'prefills text/url into prompt and allows submitting with empty prompt when attachments exist',
      (tester) async {
        ShareToAgentSubmission? submitted;
        final screenshot = ShareToAgentAttachment(
          id: 'att-1',
          fileName: 'crash-screenshot.png',
          sizeBytes: 245760,
          isImage: true,
          thumbnailBytes: _kOneByOnePng,
        );

        await tester.pumpWidget(
          _wrapSheet(
            ShareToAgentSheet(
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              payload: ShareToAgentPayload(attachments: [screenshot]),
              nodes: _sampleNodes(),
              onSubmit: (submission) => submitted = submission,
              clock: _fixedClock,
            ),
          ),
        );

        // Upload hint matches TerminalUploadController's real path convention.
        expect(
          find.text('Uploads to ~/.cache/tunn.sh/uploads/2026-12-13'),
          findsOneWidget,
        );
        expect(find.text('Upload & Start Claude Code'), findsOneWidget);

        // Submit immediately without typing any prompt.
        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pumpAndSettle();

        expect(submitted, isNotNull);
        expect(submitted!.nodeName, 'workstation-a');
        expect(submitted!.harness, 'claude');
        expect(submitted!.prompt, isEmpty);
        expect(submitted!.attachments, hasLength(1));
        expect(submitted!.attachments.first.fileName, 'crash-screenshot.png');
      },
    );

    testWidgets('removing all attachments with empty prompt disables submit', (
      tester,
    ) async {
      var submitted = false;
      const logFile = ShareToAgentAttachment(
        id: 'att-log',
        fileName: 'build.log',
        sizeBytes: 4096,
        isImage: false,
      );

      await tester.pumpWidget(
        _wrapSheet(
          ShareToAgentSheet(
            palette: AppPalette.tunn,
            brightness: Brightness.dark,
            payload: const ShareToAgentPayload(attachments: [logFile]),
            nodes: _sampleNodes(),
            onSubmit: (_) => submitted = true,
            clock: _fixedClock,
          ),
        ),
      );

      // Non-image attachments do not expose an annotate button.
      expect(
        find.byKey(shareToAgentAttachmentAnnotateKey('att-log')),
        findsNothing,
      );

      // Remove the only attachment.
      await tester.tap(find.byKey(shareToAgentAttachmentRemoveKey('att-log')));
      await tester.pumpAndSettle();

      expect(find.byKey(shareToAgentAttachmentKey('att-log')), findsNothing);
      expect(find.text('Add a prompt or attachment to start.'), findsOneWidget);

      final button = tester.widget<FilledButton>(
        find.byKey(shareToAgentSubmitKey),
      );
      expect(button.onPressed, isNull);

      await tester.tap(find.byKey(shareToAgentSubmitKey));
      await tester.pumpAndSettle();
      expect(submitted, isFalse);

      // Typing a prompt re-enables submit.
      await tester.enterText(
        find.byKey(shareToAgentPromptFieldKey),
        'Summarize recent commits',
      );
      await tester.pumpAndSettle();

      final enabledButton = tester.widget<FilledButton>(
        find.byKey(shareToAgentSubmitKey),
      );
      expect(enabledButton.onPressed, isNotNull);
    });

    testWidgets('image markup action marks attachment as annotated', (
      tester,
    ) async {
      ShareToAgentSubmission? submitted;
      final screenshot = ShareToAgentAttachment(
        id: 'img-1',
        fileName: 'layout-bug.png',
        sizeBytes: 512000,
        isImage: true,
        thumbnailBytes: _kOneByOnePng,
      );

      await tester.pumpWidget(
        _wrapSheet(
          ShareToAgentSheet(
            palette: AppPalette.tunn,
            brightness: Brightness.dark,
            payload: ShareToAgentPayload(attachments: [screenshot]),
            nodes: _sampleNodes(),
            onSubmit: (submission) => submitted = submission,
            clock: _fixedClock,
          ),
        ),
      );

      expect(find.text('Marked up'), findsNothing);

      await tester.tap(find.byKey(shareToAgentAttachmentAnnotateKey('img-1')));
      await tester.pumpAndSettle();

      expect(find.text('Marked up'), findsOneWidget);

      await tester.tap(find.byKey(shareToAgentSubmitKey));
      await tester.pumpAndSettle();

      expect(submitted, isNotNull);
      expect(submitted!.attachments.single.markupApplied, isTrue);
    });

    testWidgets(
      'shows simulated uploading state before delivering final submission payload',
      (tester) async {
        ShareToAgentSubmission? submitted;
        const attachments = <ShareToAgentAttachment>[
          ShareToAgentAttachment(
            id: 'img-1',
            fileName: 'screen.png',
            sizeBytes: 120000,
            isImage: true,
          ),
          ShareToAgentAttachment(
            id: 'doc-2',
            fileName: 'trace.txt',
            sizeBytes: 2048,
            isImage: false,
          ),
        ];

        await tester.pumpWidget(
          _wrapSheet(
            ShareToAgentSheet(
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              payload: const ShareToAgentPayload(
                sharedText: 'Inspect this crash',
                sharedUrl: 'https://example.com/run/99',
                attachments: attachments,
              ),
              nodes: _sampleNodes(),
              simulateUploadDuration: const Duration(milliseconds: 300),
              onSubmit: (submission) => submitted = submission,
              clock: _fixedClock,
            ),
          ),
        );

        // Select recent folder /home/dev/project.
        await tester.tap(
          find.byKey(shareToAgentRecentDirKey('/home/dev/project')),
        );
        await tester.pumpAndSettle();

        // Tap submit and verify inline uploading state appears before completion.
        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pump();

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
        await tester.pumpAndSettle();

        expect(find.byKey(shareToAgentUploadingBannerKey), findsNothing);
        expect(submitted, isNotNull);
        expect(submitted!.nodeName, 'workstation-a');
        expect(submitted!.harness, 'claude');
        expect(submitted!.cwd, '/home/dev/project');
        expect(
          submitted!.prompt,
          'Inspect this crash\nhttps://example.com/run/99',
        );
        expect(submitted!.attachments, hasLength(2));
      },
    );

    testWidgets(
      'empty-online-nodes state disables submit and shows informative message',
      (tester) async {
        await tester.pumpWidget(
          _wrapSheet(
            ShareToAgentSheet(
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              payload: const ShareToAgentPayload(sharedText: 'Run tests'),
              nodes: const <ShareToAgentNodeOption>[
                ShareToAgentNodeOption(
                  name: 'dev-mini',
                  isOnline: false,
                  harnesses: <String>['claude'],
                ),
              ],
              onSubmit: (_) {},
              clock: _fixedClock,
            ),
          ),
        );

        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsOneWidget);
        expect(
          find.textContaining('No online nodes available'),
          findsOneWidget,
        );

        final button = tester.widget<FilledButton>(
          find.byKey(shareToAgentSubmitKey),
        );
        expect(button.onPressed, isNull);
      },
    );

    testWidgets('showShareToAgentSheet opens modal sheet and returns submission', (
      tester,
    ) async {
      ShareToAgentSubmission? result;

      await tester.pumpWidget(
        MaterialApp(
          theme: ThemeData.dark(),
          home: Scaffold(
            body: Builder(
              builder: (context) => ElevatedButton(
                onPressed: () async {
                  result = await showShareToAgentSheet(
                    context: context,
                    palette: AppPalette.tunn,
                    brightness: Brightness.dark,
                    payload: const ShareToAgentPayload(
                      sharedUrl: 'https://example.com/pr/12',
                    ),
                    nodes: _sampleNodes(),
                    clock: _fixedClock,
                  );
                },
                child: const Text('Open'),
              ),
            ),
          ),
        ),
      );

      await tester.tap(find.text('Open'));
      await tester.pumpAndSettle();

      expect(find.byKey(shareToAgentSheetKey), findsOneWidget);
      await tester.tap(find.byKey(shareToAgentSubmitKey));
      await tester.pumpAndSettle();

      expect(result, isNotNull);
      expect(result!.nodeName, 'workstation-a');
      expect(result!.harness, 'claude');
      expect(result!.prompt, 'https://example.com/pr/12');
    });

    testWidgets(
      'didUpdateWidget switches away when selected node goes offline and recovers when a node comes online',
      (tester) async {
        ShareToAgentSubmission? submitted;
        var currentNodes = _sampleNodes();
        late StateSetter rebuildParent;

        await tester.pumpWidget(
          MaterialApp(
            theme: ThemeData.dark(),
            home: Scaffold(
              body: StatefulBuilder(
                builder: (context, setState) {
                  rebuildParent = setState;
                  return Align(
                    alignment: Alignment.bottomCenter,
                    child: Material(
                      color: AppPalette.tunn.panelFor(Brightness.dark),
                      child: ShareToAgentSheet(
                        palette: AppPalette.tunn,
                        brightness: Brightness.dark,
                        payload: const ShareToAgentPayload(
                          sharedText: 'Reconcile node state',
                        ),
                        nodes: currentNodes,
                        onSubmit: (submission) => submitted = submission,
                        clock: _fixedClock,
                      ),
                    ),
                  );
                },
              ),
            ),
          ),
        );

        expect(find.text('Start Claude Code'), findsOneWidget);

        // Selected node workstation-a goes offline -> falls back to build-box.
        rebuildParent(() {
          currentNodes = const <ShareToAgentNodeOption>[
            ShareToAgentNodeOption(
              name: 'workstation-a',
              isOnline: false,
              isRecent: true,
              harnesses: <String>['claude'],
              recentDirs: <String>['/home/dev/project'],
              home: '/home/dev',
            ),
            ShareToAgentNodeOption(
              name: 'build-box',
              isOnline: true,
              harnesses: <String>['opencode'],
              recentDirs: <String>['/srv/builds/app'],
              home: '/home/builder',
            ),
          ];
        });
        await tester.pumpAndSettle();

        expect(find.text('Start OpenCode'), findsOneWidget);
        expect(
          find.byKey(shareToAgentRecentDirKey('/srv/builds/app')),
          findsOneWidget,
        );

        // All nodes go offline -> banner appears and submit disables.
        rebuildParent(() {
          currentNodes = const <ShareToAgentNodeOption>[
            ShareToAgentNodeOption(
              name: 'workstation-a',
              isOnline: false,
              harnesses: <String>['claude'],
            ),
            ShareToAgentNodeOption(
              name: 'build-box',
              isOnline: false,
              harnesses: <String>['opencode'],
            ),
          ];
        });
        await tester.pumpAndSettle();

        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsOneWidget);
        expect(
          tester.widget<FilledButton>(find.byKey(shareToAgentSubmitKey)).onPressed,
          isNull,
        );

        // A node comes back online -> auto-selects it and re-enables submit.
        rebuildParent(() {
          currentNodes = const <ShareToAgentNodeOption>[
            ShareToAgentNodeOption(
              name: 'workstation-a',
              isOnline: true,
              harnesses: <String>['codex'],
            ),
          ];
        });
        await tester.pumpAndSettle();

        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsNothing);
        expect(find.text('Start Codex'), findsOneWidget);
        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pumpAndSettle();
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

        const screenshot = ShareToAgentAttachment(
          id: 'img-async',
          fileName: 'capture.png',
          sizeBytes: 64000,
          isImage: true,
        );

        Widget buildSheet() => _wrapSheet(
          ShareToAgentSheet(
            palette: AppPalette.tunn,
            brightness: Brightness.dark,
            payload: const ShareToAgentPayload(attachments: [screenshot]),
            nodes: _sampleNodes(),
            onAnnotateAttachment: (_) {
              callCount += 1;
              return completer.future;
            },
            onSubmit: (submission) => submitted = submission,
            clock: _fixedClock,
          ),
        );

        await tester.pumpWidget(buildSheet());

        // Tap annotate -> in-flight blocks overlapping taps & submit.
        await tester.tap(
          find.byKey(shareToAgentAttachmentAnnotateKey('img-async')),
        );
        await tester.pump();
        expect(callCount, 1);
        expect(
          tester.widget<FilledButton>(find.byKey(shareToAgentSubmitKey)).onPressed,
          isNull,
        );

        // Overlapping tap is ignored while annotation is in flight.
        await tester.tap(
          find.byKey(shareToAgentAttachmentAnnotateKey('img-async')),
        );
        await tester.pump();
        expect(callCount, 1);

        // Completing with null leaves attachment unchanged and re-enables submit.
        completer.complete(null);
        await tester.pumpAndSettle();
        expect(find.text('Marked up'), findsNothing);
        expect(
          tester.widget<FilledButton>(find.byKey(shareToAgentSubmitKey)).onPressed,
          isNotNull,
        );

        // Second tap completes with an updated attachment.
        completer = Completer<ShareToAgentAttachment?>();
        await tester.tap(
          find.byKey(shareToAgentAttachmentAnnotateKey('img-async')),
        );
        await tester.pump();
        completer.complete(screenshot.copyWith(markupApplied: true));
        await tester.pumpAndSettle();
        expect(find.text('Marked up'), findsOneWidget);

        // Third tap, then dismiss (unmount) before completion -> no error.
        completer = Completer<ShareToAgentAttachment?>();
        await tester.tap(
          find.byKey(shareToAgentAttachmentAnnotateKey('img-async')),
        );
        await tester.pump();
        await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
        completer.complete(screenshot.copyWith(markupApplied: false));
        await tester.pumpAndSettle();
        expect(submitted, isNull);
      },
    );

    testWidgets(
      're-formats preserved directory for new node home on switch and supports inline directory pill editing',
      (tester) async {
        ShareToAgentSubmission? submitted;
        const nodes = <ShareToAgentNodeOption>[
          ShareToAgentNodeOption(
            name: 'workstation-a',
            isOnline: true,
            isRecent: true,
            harnesses: <String>['claude'],
            recentDirs: <String>['/home/dev/shared'],
            home: '/home/dev',
          ),
          ShareToAgentNodeOption(
            name: 'build-box',
            isOnline: true,
            harnesses: <String>['claude'],
            recentDirs: <String>['/home/dev/shared'],
            home: '/home/builder',
          ),
        ];

        await tester.pumpWidget(
          _wrapSheet(
            ShareToAgentSheet(
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              payload: const ShareToAgentPayload(sharedText: 'Run linter'),
              nodes: nodes,
              onSubmit: (submission) => submitted = submission,
              clock: _fixedClock,
            ),
          ),
        );

        // Select /home/dev/shared on workstation-a (displayed as ~/shared).
        await tester.tap(
          find.byKey(shareToAgentRecentDirKey('/home/dev/shared')),
        );
        await tester.pumpAndSettle();
        expect(find.text('~/shared'), findsOneWidget);

        // Switch to build-box (different home) -> preserved dir re-formats as
        // /home/dev/shared instead of ~/shared.
        await tester.tap(find.byKey(shareToAgentNodeKey('build-box')));
        await tester.pumpAndSettle();
        expect(find.text('/home/dev/shared'), findsOneWidget);

        // Inline directory pill editing overrides the cwd.
        await tester.tap(find.byKey(shareToAgentDirectoryPillKey));
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(shareToAgentDirectoryFieldKey),
          '~/custom-repo',
        );
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pumpAndSettle();
        expect(submitted, isNotNull);
        expect(submitted!.nodeName, 'build-box');
        expect(submitted!.cwd, '/home/builder/custom-repo');
      },
    );

    testWidgets('hides directory controls when supportsCwd is false', (
      tester,
    ) async {
      ShareToAgentSubmission? submitted;
      await tester.pumpWidget(
        _wrapSheet(
          ShareToAgentSheet(
            palette: AppPalette.tunn,
            brightness: Brightness.dark,
            payload: const ShareToAgentPayload(sharedText: 'Inspect logs'),
            nodes: const <ShareToAgentNodeOption>[
              ShareToAgentNodeOption(
                name: 'dev-mini',
                isOnline: true,
                harnesses: <String>['claude'],
                recentDirs: <String>['/home/dev/project'],
                home: '/home/dev',
                supportsCwd: false,
              ),
            ],
            onSubmit: (submission) => submitted = submission,
            clock: _fixedClock,
          ),
        ),
      );

      expect(find.byKey(shareToAgentDirectoryPillKey), findsNothing);
      expect(
        find.byKey(shareToAgentRecentDirKey('/home/dev/project')),
        findsNothing,
      );

      await tester.tap(find.byKey(shareToAgentSubmitKey));
      await tester.pumpAndSettle();
      expect(submitted, isNotNull);
      expect(submitted!.cwd, isNull);
    });

    testWidgets('empty nodes list shows no-online-nodes banner and disables submit', (
      tester,
    ) async {
      await tester.pumpWidget(
        _wrapSheet(
          ShareToAgentSheet(
            palette: AppPalette.tunn,
            brightness: Brightness.dark,
            payload: const ShareToAgentPayload(sharedText: 'Hello'),
            nodes: const <ShareToAgentNodeOption>[],
            onSubmit: (_) {},
            clock: _fixedClock,
          ),
        ),
      );

      expect(find.byKey(shareToAgentNoOnlineNodesKey), findsOneWidget);
      expect(
        tester.widget<FilledButton>(find.byKey(shareToAgentSubmitKey)).onPressed,
        isNull,
      );
    });

    testWidgets(
      'onExecuteSubmit reports live progress, locks PopScope during upload, shows inline error on failure, and preserves state for retry',
      (tester) async {
        ShareToAgentSubmission? completedSubmission;
        late Completer<String?> attemptCompleter;
        late ShareToAgentProgressCallback capturedProgress;
        var attempts = 0;

        final attachment = ShareToAgentAttachment(
          id: 'att-err',
          fileName: 'diagram.png',
          sizeBytes: 4096,
          isImage: true,
          localPath: '/tmp/diagram.png',
          thumbnailBytes: _kOneByOnePng,
        );

        await tester.pumpWidget(
          _wrapSheet(
            ShareToAgentSheet(
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              payload: ShareToAgentPayload(
                sharedText: 'Explain this diagram',
                attachments: [attachment],
              ),
              nodes: _sampleNodes(),
              onExecuteSubmit: (submission, onProgress) {
                attempts += 1;
                capturedProgress = onProgress;
                attemptCompleter = Completer<String?>();
                return attemptCompleter.future;
              },
              onSubmit: (submission) => completedSubmission = submission,
              clock: _fixedClock,
            ),
          ),
        );

        // PopScope allows pop while idle.
        expect(
          tester.widget<PopScope>(find.byType(PopScope)).canPop,
          isTrue,
        );

        // First attempt: enter uploading state and push progress updates.
        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pump();

        expect(attempts, 1);
        expect(find.byKey(shareToAgentUploadingBannerKey), findsOneWidget);
        expect(
          tester.widget<PopScope>(find.byType(PopScope)).canPop,
          isFalse,
        );

        capturedProgress(0.45, 'Uploading diagram.png…');
        await tester.pump();

        expect(find.text('Uploading diagram.png…'), findsOneWidget);
        final indicator = tester.widget<LinearProgressIndicator>(
          find.byType(LinearProgressIndicator),
        );
        expect(indicator.value, closeTo(0.45, 0.001));

        // Fail first attempt with an error string -> sheet stays open with
        // error banner, PopScope unlocks, and prompt + attachment remain intact.
        attemptCompleter.complete('SFTP upload failed: permission denied');
        await tester.pumpAndSettle();

        expect(completedSubmission, isNull);
        expect(find.byKey(shareToAgentUploadingBannerKey), findsNothing);
        expect(find.byKey(shareToAgentErrorBannerKey), findsOneWidget);
        expect(
          find.text('SFTP upload failed: permission denied'),
          findsOneWidget,
        );
        expect(
          tester.widget<PopScope>(find.byType(PopScope)).canPop,
          isTrue,
        );
        expect(find.byKey(shareToAgentAttachmentKey('att-err')), findsOneWidget);
        expect(find.text('Explain this diagram'), findsOneWidget);

        // Retry succeeds -> error clears and onSubmit receives preserved payload.
        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pump();
        expect(attempts, 2);
        expect(find.byKey(shareToAgentErrorBannerKey), findsNothing);

        attemptCompleter.complete(null);
        await tester.pumpAndSettle();

        expect(completedSubmission, isNotNull);
        expect(completedSubmission!.prompt, 'Explain this diagram');
        expect(completedSubmission!.attachments, hasLength(1));
        expect(completedSubmission!.attachments.single.localPath, '/tmp/diagram.png');
      },
    );

    testWidgets(
      'onExecuteSubmit catches thrown exceptions and renders inline error banner',
      (tester) async {
        ShareToAgentSubmission? completedSubmission;

        await tester.pumpWidget(
          _wrapSheet(
            ShareToAgentSheet(
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              payload: const ShareToAgentPayload(sharedText: 'Check logs'),
              nodes: _sampleNodes(),
              onExecuteSubmit: (_, _) async {
                throw StateError('Connection reset');
              },
              onSubmit: (submission) => completedSubmission = submission,
              clock: _fixedClock,
            ),
          ),
        );

        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pumpAndSettle();

        expect(completedSubmission, isNull);
        expect(find.byKey(shareToAgentErrorBannerKey), findsOneWidget);
        expect(find.textContaining('Connection reset'), findsOneWidget);
      },
    );

    testWidgets(
      'renders sleeping node with warning dot and sleeping label and allows selecting it while keeping offline non-selectable',
      (tester) async {
        ShareToAgentSubmission? submitted;
        const nodes = <ShareToAgentNodeOption>[
          ShareToAgentNodeOption(
            name: 'workstation-a',
            isOnline: true,
            isRecent: true,
            harnesses: <String>['claude'],
          ),
          ShareToAgentNodeOption(
            name: 'now-sandbox',
            isOnline: false,
            isSleeping: true,
          ),
          ShareToAgentNodeOption(
            name: 'dev-mini',
            isOnline: false,
          ),
        ];

        await tester.pumpWidget(
          _wrapSheet(
            ShareToAgentSheet(
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              payload: const ShareToAgentPayload(sharedText: 'Hello'),
              nodes: nodes,
              onSubmit: (submission) => submitted = submission,
              clock: _fixedClock,
            ),
          ),
        );

        final sleepingChip = find.byKey(shareToAgentNodeKey('now-sandbox'));
        final offlineChip = find.byKey(shareToAgentNodeKey('dev-mini'));
        expect(sleepingChip, findsOneWidget);
        expect(offlineChip, findsOneWidget);
        expect(
          find.descendant(of: sleepingChip, matching: find.text('sleeping')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: offlineChip, matching: find.text('offline')),
          findsOneWidget,
        );

        final dotContainer = tester.widget<Container>(
          find
              .descendant(of: sleepingChip, matching: find.byType(Container))
              .first,
        );
        final decoration = dotContainer.decoration! as BoxDecoration;
        expect(
          decoration.color,
          AppPalette.tunn.warningFor(Brightness.dark),
        );

        // Tapping the sleeping node selects it for wake-on-connect.
        await tester.tap(sleepingChip);
        await tester.pumpAndSettle();
        // Tapping the offline node does not override the selection.
        await tester.tap(offlineChip);
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pumpAndSettle();
        expect(submitted?.nodeName, 'now-sandbox');
      },
    );

    testWidgets(
      'auto-selects sleeping node when no online nodes are available',
      (tester) async {
        ShareToAgentSubmission? submitted;
        const nodes = <ShareToAgentNodeOption>[
          ShareToAgentNodeOption(
            name: 'now-sandbox',
            isOnline: false,
            isSleeping: true,
          ),
          ShareToAgentNodeOption(
            name: 'dev-mini',
            isOnline: false,
          ),
        ];

        await tester.pumpWidget(
          _wrapSheet(
            ShareToAgentSheet(
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              payload: const ShareToAgentPayload(sharedText: 'Wake up'),
              nodes: nodes,
              onSubmit: (submission) => submitted = submission,
              clock: _fixedClock,
            ),
          ),
        );

        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsNothing);
        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pumpAndSettle();
        expect(submitted?.nodeName, 'now-sandbox');
      },
    );

    testWidgets(
      'handles node with zero coding agents cleanly without fallback and enables submit on switch',
      (tester) async {
        ShareToAgentSubmission? submitted;
        const nodes = <ShareToAgentNodeOption>[
          ShareToAgentNodeOption(
            name: 'bare-box',
            isOnline: true,
            isRecent: true,
            harnesses: <String>[],
          ),
          ShareToAgentNodeOption(
            name: 'workstation-a',
            isOnline: true,
            harnesses: <String>['codex'],
          ),
        ];

        await tester.pumpWidget(
          _wrapSheet(
            ShareToAgentSheet(
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              payload: const ShareToAgentPayload(sharedText: 'Investigate bug'),
              nodes: nodes,
              onSubmit: (submission) => submitted = submission,
              clock: _fixedClock,
            ),
          ),
        );

        expect(tester.takeException(), isNull);
        expect(find.byKey(shareToAgentNoAgentsKey), findsOneWidget);
        expect(
          find.text('No coding agents available on bare-box.'),
          findsOneWidget,
        );
        for (final id in defaultShareToAgentHarnesses) {
          expect(find.byKey(shareToAgentHarnessKey(id)), findsNothing);
        }
        expect(
          tester.widget<FilledButton>(find.byKey(shareToAgentSubmitKey)).onPressed,
          isNull,
        );

        // Switching to a node with coding agents restores chips and enables submit.
        await tester.tap(find.byKey(shareToAgentNodeKey('workstation-a')));
        await tester.pumpAndSettle();
        expect(find.byKey(shareToAgentNoAgentsKey), findsNothing);
        expect(find.byKey(shareToAgentHarnessKey('codex')), findsOneWidget);
        expect(find.text('Start Codex'), findsOneWidget);

        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pumpAndSettle();
        expect(submitted?.nodeName, 'workstation-a');
        expect(submitted?.harness, 'codex');
      },
    );
  });
}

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
        expect(
          find.text('Uploading 2 files to ~/.cache/tunn.sh/uploads/2026-12-13…'),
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
  });
}

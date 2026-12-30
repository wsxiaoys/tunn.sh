import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/feedback/presentation/feedback_sheet.dart';

import '../../support/feedback_doubles.dart';

const _deviceInfo = DeviceFeedbackInfo(
  platform: 'ios',
  appVersion: '1.5.0',
  buildNumber: '39',
  osVersion: '18.2',
  deviceModel: 'iPhone16,1',
);

const _sampleAttachment = DebugLogAttachment(
  fileName: 'debug.log',
  sizeBytes: 42 * 1024,
  content:
      '14:21:03.504 INF relay: fallback window 400ms reached\n'
      '14:21:03.719 INF upgrade: promoting target=workstation-a relay -> peer-relay (build-01)',
);

Widget _host(
  FakeFeedbackService service, {
  DebugLogAttachment? debugLogAttachment,
  String? diagnostics = 'room=ready, nodes=2/2 online',
}) {
  return MaterialApp(
    theme: AppTheme.build(
      brightness: Brightness.dark,
      palette: AppPalette.tunn,
    ),
    home: Scaffold(
      body: FeedbackSheet(
        palette: AppPalette.tunn,
        feedbackService: service,
        deviceInfo: _deviceInfo,
        diagnostics: diagnostics,
        debugLogAttachment: debugLogAttachment,
      ),
    ),
  );
}

void main() {
  group('FeedbackSheet debug log attachment', () {
    testWidgets('default checked, expands preview, and submits attachment', (
      tester,
    ) async {
      final service = FakeFeedbackService();
      await tester.pumpWidget(
        _host(service, debugLogAttachment: _sampleAttachment),
      );
      await tester.pumpAndSettle();

      expect(find.text('Attach recent debug log'), findsOneWidget);
      expect(find.text('debug.log · 42 KB'), findsOneWidget);

      final checkbox = tester.widget<Checkbox>(
        find.byKey(const ValueKey('feedback-debug-log-switch')),
      );
      expect(checkbox.value, isTrue);

      // Expand preview.
      await tester.ensureVisible(
        find.byKey(const ValueKey('feedback-debug-log-expand')),
      );
      await tester.tap(find.byKey(const ValueKey('feedback-debug-log-expand')));
      await tester.pumpAndSettle();

      expect(
        find.byKey(const ValueKey('feedback-debug-log-preview')),
        findsOneWidget,
      );
      expect(find.textContaining('peer-relay (build-01)'), findsOneWidget);

      // Enter feedback and submit.
      await tester.enterText(
        find.byKey(const ValueKey('feedback-message-field')),
        'Route upgrade felt slow',
      );
      await tester.pumpAndSettle();

      await tester.ensureVisible(
        find.byKey(const ValueKey('feedback-submit-button')),
      );
      await tester.tap(find.byKey(const ValueKey('feedback-submit-button')));
      await tester.pumpAndSettle();

      expect(service.submissions, hasLength(1));
      expect(service.submissions.single.debugLog, _sampleAttachment);
    });

    testWidgets('unchecking excludes debug log from submission', (
      tester,
    ) async {
      final service = FakeFeedbackService();
      await tester.pumpWidget(
        _host(service, debugLogAttachment: _sampleAttachment),
      );
      await tester.pumpAndSettle();

      await tester.ensureVisible(
        find.byKey(const ValueKey('feedback-debug-log-switch')),
      );
      await tester.tap(find.byKey(const ValueKey('feedback-debug-log-switch')));
      await tester.pumpAndSettle();

      final checkbox = tester.widget<Checkbox>(
        find.byKey(const ValueKey('feedback-debug-log-switch')),
      );
      expect(checkbox.value, isFalse);
      expect(
        find.byKey(const ValueKey('feedback-debug-log-expand')),
        findsNothing,
      );

      await tester.enterText(
        find.byKey(const ValueKey('feedback-message-field')),
        'No log attached',
      );
      await tester.pumpAndSettle();

      await tester.ensureVisible(
        find.byKey(const ValueKey('feedback-submit-button')),
      );
      await tester.tap(find.byKey(const ValueKey('feedback-submit-button')));
      await tester.pumpAndSettle();

      expect(service.submissions, hasLength(1));
      expect(service.submissions.single.debugLog, isNull);
    });

    testWidgets('hidden when debugLogAttachment is null', (tester) async {
      final service = FakeFeedbackService();
      await tester.pumpWidget(_host(service));
      await tester.pumpAndSettle();

      expect(
        find.byKey(const ValueKey('feedback-debug-log-card')),
        findsNothing,
      );
      expect(find.text('Attach recent debug log'), findsNothing);
    });

    testWidgets(
      'typing transitions toggle submit button and clear inline error banner',
      (tester) async {
        final service = FakeFeedbackService();
        await tester.pumpWidget(_host(service));
        await tester.pumpAndSettle();

        FilledButton submitButton() => tester.widget<FilledButton>(
          find.byKey(const ValueKey('feedback-submit-button')),
        );
        final messageField = find.byKey(
          const ValueKey('feedback-message-field'),
        );

        // Initially empty (0 screenshots): disabled.
        expect(submitButton().onPressed, isNull);

        // Whitespace-only: stays disabled.
        await tester.enterText(messageField, '   \n\t  ');
        await tester.pumpAndSettle();
        expect(submitButton().onPressed, isNull);

        // Non-empty: enables submit button.
        await tester.enterText(messageField, 'a');
        await tester.pumpAndSettle();
        expect(submitButton().onPressed, isNotNull);

        // Back to empty: disables submit button again.
        await tester.enterText(messageField, '');
        await tester.pumpAndSettle();
        expect(submitButton().onPressed, isNull);

        // Trigger a submission error, then verify the next keystroke clears it
        // even when _hasMessageText stays true.
        service.errorToThrow = const FeedbackException(
          'Upload failed temporarily',
        );
        await tester.enterText(messageField, 'Connection dropped');
        await tester.pumpAndSettle();
        expect(submitButton().onPressed, isNotNull);

        await tester.ensureVisible(
          find.byKey(const ValueKey('feedback-submit-button')),
        );
        await tester.tap(find.byKey(const ValueKey('feedback-submit-button')));
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('feedback-error-text')),
          findsOneWidget,
        );
        expect(find.text('Upload failed temporarily'), findsOneWidget);

        await tester.enterText(messageField, 'Connection dropped!');
        await tester.pumpAndSettle();

        expect(find.byKey(const ValueKey('feedback-error-text')), findsNothing);
        expect(submitButton().onPressed, isNotNull);
      },
    );

    testWidgets(
      'diagnostics and debug-log cards preserve keys, toggle/collapse, and refresh previews on didUpdateWidget',
      (tester) async {
        final service = FakeFeedbackService();
        const initialAttachment = DebugLogAttachment(
          fileName: 'debug.log',
          sizeBytes: 2048,
          content: '14:00:01 INF [alpha.tunn] dial 10.0.0.42:51820',
        );
        const updatedAttachment = DebugLogAttachment(
          fileName: 'debug-2.log',
          sizeBytes: 4096,
          content: '14:05:09 INF [beta.tunn] dial 198.51.100.7:443',
        );

        await tester.pumpWidget(
          _host(
            service,
            debugLogAttachment: initialAttachment,
            diagnostics: 'room=alpha, nodes=1/2 online',
          ),
        );
        await tester.pumpAndSettle();

        // Diagnostics card: keys, Preview/Hide toggle, auto-collapse on uncheck.
        final diagSwitch = find.byKey(
          const ValueKey('feedback-diagnostics-switch'),
        );
        final diagExpand = find.byKey(
          const ValueKey('feedback-diagnostics-expand'),
        );
        final diagPreview = find.byKey(
          const ValueKey('feedback-diagnostics-preview'),
        );
        expect(diagSwitch, findsOneWidget);
        expect(diagExpand, findsOneWidget);
        expect(diagPreview, findsNothing);

        await tester.ensureVisible(diagExpand);
        await tester.tap(diagExpand);
        await tester.pumpAndSettle();
        expect(diagPreview, findsOneWidget);
        expect(find.textContaining('room=alpha'), findsOneWidget);

        // Hide preview via button.
        await tester.tap(diagExpand);
        await tester.pumpAndSettle();
        expect(diagPreview, findsNothing);

        // Re-expand, then uncheck -> auto-collapses and hides expand button.
        await tester.tap(diagExpand);
        await tester.pumpAndSettle();
        expect(diagPreview, findsOneWidget);

        await tester.tap(diagSwitch);
        await tester.pumpAndSettle();
        expect(diagExpand, findsNothing);
        expect(diagPreview, findsNothing);

        // Re-check -> expand button returns, preview stays collapsed.
        await tester.tap(diagSwitch);
        await tester.pumpAndSettle();
        expect(diagExpand, findsOneWidget);
        expect(diagPreview, findsNothing);

        // Debug log card: keys, redacted preview, didUpdateWidget refresh, auto-collapse.
        final logCard = find.byKey(const ValueKey('feedback-debug-log-card'));
        final logSwitch = find.byKey(
          const ValueKey('feedback-debug-log-switch'),
        );
        final logSubtitle = find.byKey(
          const ValueKey('feedback-debug-log-subtitle'),
        );
        final logExpand = find.byKey(
          const ValueKey('feedback-debug-log-expand'),
        );
        final logPreview = find.byKey(
          const ValueKey('feedback-debug-log-preview'),
        );
        expect(logCard, findsOneWidget);
        expect(logSwitch, findsOneWidget);
        expect(logSubtitle, findsOneWidget);
        expect(logExpand, findsOneWidget);
        expect(logPreview, findsNothing);

        await tester.ensureVisible(logExpand);
        await tester.tap(logExpand);
        await tester.pumpAndSettle();
        expect(logPreview, findsOneWidget);
        expect(
          find.textContaining('[node-1.tunn] dial <lan-v4-1>:51820'),
          findsOneWidget,
        );
        expect(find.textContaining('10.0.0.42'), findsNothing);

        // Update both diagnostics and debugLogAttachment via didUpdateWidget.
        await tester.pumpWidget(
          _host(
            service,
            debugLogAttachment: updatedAttachment,
            diagnostics: 'room=beta, nodes=2/2 online',
          ),
        );
        await tester.pumpAndSettle();

        expect(
          find.textContaining('[node-1.tunn] dial <pub-v4-1>:443'),
          findsOneWidget,
        );
        expect(find.textContaining('198.51.100.7'), findsNothing);
        expect(find.textContaining('<lan-v4-1>'), findsNothing);
        expect(find.text('debug-2.log · 4.0 KB'), findsOneWidget);

        // Verify diagnostics preview cache also invalidated on didUpdateWidget.
        await tester.ensureVisible(diagExpand);
        await tester.tap(diagExpand);
        await tester.pumpAndSettle();
        expect(find.textContaining('room=beta'), findsOneWidget);
        expect(find.textContaining('room=alpha'), findsNothing);

        // Hide debug-log preview via button, re-expand, then uncheck -> auto-collapses.
        await tester.ensureVisible(logExpand);
        await tester.tap(logExpand);
        await tester.pumpAndSettle();
        expect(logPreview, findsNothing);

        await tester.tap(logExpand);
        await tester.pumpAndSettle();
        expect(logPreview, findsOneWidget);

        await tester.tap(logSwitch);
        await tester.pumpAndSettle();
        expect(logExpand, findsNothing);
        expect(logPreview, findsNothing);
      },
    );
  });
}

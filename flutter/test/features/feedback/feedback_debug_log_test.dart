import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/feedback/presentation/feedback_sheet.dart';

class _RecordingFeedbackService implements FeedbackService {
  final List<FeedbackSubmission> submissions = <FeedbackSubmission>[];

  @override
  Future<void> submit(FeedbackSubmission submission) async {
    submissions.add(submission);
  }
}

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
  _RecordingFeedbackService service, {
  DebugLogAttachment? debugLogAttachment,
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
        diagnostics: 'room=ready, nodes=2/2 online',
        debugLogAttachment: debugLogAttachment,
      ),
    ),
  );
}

void main() {
  group('FeedbackSheet debug log attachment', () {
    testWidgets(
      'default checked, expands preview, and submits attachment',
      (tester) async {
        final service = _RecordingFeedbackService();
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
        await tester.tap(
          find.byKey(const ValueKey('feedback-debug-log-expand')),
        );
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
      },
    );

    testWidgets('unchecking excludes debug log from submission', (
      tester,
    ) async {
      final service = _RecordingFeedbackService();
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
      final service = _RecordingFeedbackService();
      await tester.pumpWidget(_host(service));
      await tester.pumpAndSettle();

      expect(find.byKey(const ValueKey('feedback-debug-log-card')), findsNothing);
      expect(find.text('Attach recent debug log'), findsNothing);
    });
  });
}

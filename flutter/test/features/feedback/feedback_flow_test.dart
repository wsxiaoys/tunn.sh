import 'dart:async';
import 'dart:typed_data';
import 'dart:ui' as ui;

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/feedback/presentation/feedback_screenshot_host.dart';

class _FakeScreenshotSignal implements ScreenshotSignal {
  _FakeScreenshotSignal();

  static const DeviceFeedbackInfo defaultDeviceInfo = DeviceFeedbackInfo(
    platform: 'ios',
    appVersion: '1.5.0',
    buildNumber: '39',
    osVersion: '18.2',
    deviceModel: 'iPhone16,1',
  );

  final StreamController<void> _controller = StreamController<void>.broadcast();

  void emitScreenshot() => _controller.add(null);

  Future<void> dispose() => _controller.close();

  @override
  Stream<void> get onScreenshot => _controller.stream;

  @override
  Future<DeviceFeedbackInfo> getDeviceInfo() async => defaultDeviceInfo;
}

class _FakeFeedbackService implements FeedbackService {
  final List<FeedbackSubmission> submissions = <FeedbackSubmission>[];
  Object? errorToThrow;

  @override
  Future<void> submit(FeedbackSubmission submission) async {
    if (errorToThrow != null) {
      throw errorToThrow!;
    }
    submissions.add(submission);
  }
}

/// Generates a real 32x32 solid white PNG using `dart:ui` so `Image.memory`
/// and `ScreenshotRedactionPage` can decode and rasterize strokes cleanly.
Future<Uint8List> _makeSolidWhitePng() async {
  final recorder = ui.PictureRecorder();
  final canvas = Canvas(recorder, const Rect.fromLTWH(0, 0, 32, 32));
  canvas.drawRect(
    const Rect.fromLTWH(0, 0, 32, 32),
    Paint()..color = Colors.white,
  );
  final picture = recorder.endRecording();
  final image = await picture.toImage(32, 32);
  picture.dispose();
  final byteData = await image.toByteData(format: ui.ImageByteFormat.png);
  image.dispose();
  return byteData!.buffer.asUint8List();
}

Widget _buildHarness({
  required bool enabled,
  required _FakeFeedbackService feedbackService,
  required _FakeScreenshotSignal signal,
  required Uint8List fakePng,
  Duration pillDuration = const Duration(seconds: 5),
}) {
  return MaterialApp(
    theme: AppTheme.build(brightness: Brightness.dark, palette: AppPalette.tunn),
    home: FeedbackScreenshotHost(
      enabled: enabled,
      palette: AppPalette.tunn,
      feedbackService: feedbackService,
      screenshotSignal: signal,
      diagnosticsBuilder: () => 'room=ready, nodes=1/1 online',
      pillDuration: pillDuration,
      captureOverride: () async => fakePng,
      child: const Scaffold(body: Center(child: Text('Terminal content'))),
    ),
  );
}

void main() {
  late Uint8List whitePng;

  setUpAll(() async {
    whitePng = await _makeSolidWhitePng();
  });

  testWidgets(
    'screenshot event -> pill -> Share -> redact -> submit sends redacted PNG and diagnostics',
    (tester) async {
      final signal = _FakeScreenshotSignal();
      final service = _FakeFeedbackService();
      addTearDown(signal.dispose);

      await tester.pumpWidget(
        _buildHarness(
          enabled: true,
          feedbackService: service,
          signal: signal,
          fakePng: whitePng,
        ),
      );

      // Emit OS screenshot event.
      signal.emitScreenshot();
      await tester.pump();
      await tester.pump();

      expect(
        find.byKey(const ValueKey('feedback-screenshot-pill')),
        findsOneWidget,
      );
      expect(find.text('Send feedback?'), findsOneWidget);

      // Tap Share to open FeedbackSheet.
      await tester.tap(find.byKey(const ValueKey('feedback-pill-share')));
      await tester.pumpAndSettle();

      expect(
        find.byKey(const ValueKey('feedback-screenshot-card')),
        findsOneWidget,
      );
      expect(
        find.textContaining('Triaged automatically by a coding agent'),
        findsOneWidget,
      );
      // Pill is dismissed once sheet opens.
      expect(
        find.byKey(const ValueKey('feedback-screenshot-pill')),
        findsNothing,
      );

      // Open Redact editor and wait for real dart:ui PNG decoding.
      await tester.tap(find.byKey(const ValueKey('feedback-redact-button')));
      await tester.pump();
      await tester.runAsync(
        () => Future<void>.delayed(const Duration(milliseconds: 50)),
      );
      await tester.pumpAndSettle();

      final canvasFinder = find.byKey(const ValueKey('redaction-canvas'));
      expect(canvasFinder, findsOneWidget);
      final center = tester.getCenter(canvasFinder);
      await tester.dragFrom(center - const Offset(30, 0), const Offset(60, 0));
      await tester.pump();

      // Verify Undo & Clear are enabled after drawing, test Undo, then redraw.
      await tester.tap(find.byKey(const ValueKey('redaction-undo')));
      await tester.pump();
      await tester.dragFrom(center - const Offset(20, 0), const Offset(40, 0));
      await tester.pump();

      await tester.tap(find.byKey(const ValueKey('redaction-done')));
      await tester.pump();
      await tester.runAsync(
        () => Future<void>.delayed(const Duration(milliseconds: 50)),
      );
      await tester.pumpAndSettle();

      // Back in FeedbackSheet: expand diagnostics preview, enter message & contact, submit.
      await tester.ensureVisible(
        find.byKey(const ValueKey('feedback-diagnostics-expand')),
      );
      await tester.tap(find.byKey(const ValueKey('feedback-diagnostics-expand')));
      await tester.pumpAndSettle();
      expect(
        find.byKey(const ValueKey('feedback-diagnostics-preview')),
        findsOneWidget,
      );

      await tester.enterText(
        find.byKey(const ValueKey('feedback-message-field')),
        'Cursor shifted after resize',
      );
      await tester.enterText(
        find.byKey(const ValueKey('feedback-contact-field')),
        '@tester',
      );
      await tester.pump();

      await tester.ensureVisible(
        find.byKey(const ValueKey('feedback-submit-button')),
      );
      await tester.tap(find.byKey(const ValueKey('feedback-submit-button')));
      await tester.pumpAndSettle();

      expect(service.submissions, hasLength(1));
      final submitted = service.submissions.single;
      expect(submitted.message, 'Cursor shifted after resize');
      expect(submitted.contact, '@tester');
      expect(submitted.deviceInfo, _FakeScreenshotSignal.defaultDeviceInfo);
      expect(submitted.diagnostics, 'room=ready, nodes=1/1 online');
      expect(submitted.screenshotPngBytes, isNotNull);
      // Rasterized PNG with black stroke should differ from original solid white PNG.
      expect(submitted.screenshotPngBytes, isNot(equals(whitePng)));

      // Confirmation toast shown.
      expect(find.text('Feedback sent. Thank you!'), findsOneWidget);
    },
  );

  testWidgets('toggling diagnostics OFF and removing screenshot omits them', (
    tester,
  ) async {
    final signal = _FakeScreenshotSignal();
    final service = _FakeFeedbackService();
    addTearDown(signal.dispose);

    await tester.pumpWidget(
      _buildHarness(
        enabled: true,
        feedbackService: service,
        signal: signal,
        fakePng: whitePng,
      ),
    );

    signal.emitScreenshot();
    await tester.pump();
    await tester.pump();

    await tester.tap(find.byKey(const ValueKey('feedback-pill-share')));
    await tester.pumpAndSettle();

    // Remove screenshot.
    await tester.tap(find.byKey(const ValueKey('feedback-remove-screenshot')));
    await tester.pumpAndSettle();
    expect(
      find.byKey(const ValueKey('feedback-screenshot-card')),
      findsNothing,
    );

    // Toggle diagnostics OFF.
    await tester.tap(find.byKey(const ValueKey('feedback-diagnostics-switch')));
    await tester.pumpAndSettle();

    await tester.enterText(
      find.byKey(const ValueKey('feedback-message-field')),
      'No diagnostics please',
    );
    await tester.pump();

    await tester.ensureVisible(
      find.byKey(const ValueKey('feedback-submit-button')),
    );
    await tester.tap(find.byKey(const ValueKey('feedback-submit-button')));
    await tester.pumpAndSettle();

    expect(service.submissions, hasLength(1));
    final submitted = service.submissions.single;
    expect(submitted.message, 'No diagnostics please');
    expect(submitted.deviceInfo, isNull);
    expect(submitted.diagnostics, isNull);
    expect(submitted.screenshotPngBytes, isNull);
  });

  testWidgets('lock screen (enabled: false) suppresses and dismisses pill', (
    tester,
  ) async {
    final signal = _FakeScreenshotSignal();
    final service = _FakeFeedbackService();
    addTearDown(signal.dispose);

    await tester.pumpWidget(
      _buildHarness(
        enabled: false,
        feedbackService: service,
        signal: signal,
        fakePng: whitePng,
      ),
    );

    signal.emitScreenshot();
    await tester.pump();
    await tester.pump();

    expect(
      find.byKey(const ValueKey('feedback-screenshot-pill')),
      findsNothing,
    );

    // Unlock, emit screenshot -> pill appears, then lock -> pill immediately hides.
    await tester.pumpWidget(
      _buildHarness(
        enabled: true,
        feedbackService: service,
        signal: signal,
        fakePng: whitePng,
      ),
    );
    signal.emitScreenshot();
    await tester.pump();
    await tester.pump();
    expect(
      find.byKey(const ValueKey('feedback-screenshot-pill')),
      findsOneWidget,
    );

    await tester.pumpWidget(
      _buildHarness(
        enabled: false,
        feedbackService: service,
        signal: signal,
        fakePng: whitePng,
      ),
    );
    await tester.pump();
    expect(
      find.byKey(const ValueKey('feedback-screenshot-pill')),
      findsNothing,
    );
  });

  testWidgets('floating pill auto-dismisses after pillDuration', (tester) async {
    final signal = _FakeScreenshotSignal();
    final service = _FakeFeedbackService();
    addTearDown(signal.dispose);

    await tester.pumpWidget(
      _buildHarness(
        enabled: true,
        feedbackService: service,
        signal: signal,
        fakePng: whitePng,
      ),
    );

    signal.emitScreenshot();
    await tester.pump();
    await tester.pump();
    expect(
      find.byKey(const ValueKey('feedback-screenshot-pill')),
      findsOneWidget,
    );

    await tester.pump(const Duration(seconds: 5));
    expect(
      find.byKey(const ValueKey('feedback-screenshot-pill')),
      findsNothing,
    );
  });

  testWidgets('submit failure displays inline error without closing sheet', (
    tester,
  ) async {
    final signal = _FakeScreenshotSignal();
    final service = _FakeFeedbackService()
      ..errorToThrow = const FeedbackException('Upstream unavailable');
    addTearDown(signal.dispose);

    await tester.pumpWidget(
      _buildHarness(
        enabled: true,
        feedbackService: service,
        signal: signal,
        fakePng: whitePng,
      ),
    );

    signal.emitScreenshot();
    await tester.pump();
    await tester.pump();
    await tester.tap(find.byKey(const ValueKey('feedback-pill-share')));
    await tester.pumpAndSettle();

    await tester.enterText(
      find.byKey(const ValueKey('feedback-message-field')),
      'Test failure',
    );
    await tester.pump();

    await tester.ensureVisible(
      find.byKey(const ValueKey('feedback-submit-button')),
    );
    await tester.tap(find.byKey(const ValueKey('feedback-submit-button')));
    await tester.pumpAndSettle();

    expect(find.byKey(const ValueKey('feedback-error-text')), findsOneWidget);
    expect(find.text('Upstream unavailable'), findsOneWidget);
  });

  testWidgets(
    'long-pressing dismiss pill inside MaterialApp.builder does not throw No Overlay',
    (tester) async {
      final signal = _FakeScreenshotSignal();
      final service = _FakeFeedbackService();
      final navKey = GlobalKey<NavigatorState>();
      addTearDown(signal.dispose);

      await tester.pumpWidget(
        MaterialApp(
          navigatorKey: navKey,
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          builder: (context, child) => FeedbackScreenshotHost(
            enabled: true,
            palette: AppPalette.tunn,
            feedbackService: service,
            screenshotSignal: signal,
            navigatorKey: navKey,
            captureOverride: () async => whitePng,
            child: child ?? const SizedBox.shrink(),
          ),
          home: const Scaffold(body: Center(child: Text('Terminal content'))),
        ),
      );

      signal.emitScreenshot();
      await tester.pump();
      await tester.pump();

      final dismiss = find.byKey(const ValueKey('feedback-pill-dismiss'));
      expect(dismiss, findsOneWidget);

      await tester.longPress(dismiss);
      await tester.pump();
      expect(tester.takeException(), isNull);
    },
  );
}

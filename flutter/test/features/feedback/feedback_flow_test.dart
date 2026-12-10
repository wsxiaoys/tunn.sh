import 'dart:async';
import 'dart:ui' as ui;

import 'package:flutter/foundation.dart';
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

/// Generates a real 32x32 solid-color PNG using `dart:ui` so `Image.memory`
/// and `ScreenshotRedactionPage` can decode and rasterize strokes cleanly.
Future<Uint8List> _makeSolidPng(Color color) async {
  final recorder = ui.PictureRecorder();
  final canvas = Canvas(recorder, const Rect.fromLTWH(0, 0, 32, 32));
  canvas.drawRect(
    const Rect.fromLTWH(0, 0, 32, 32),
    Paint()..color = color,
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
  required Future<Uint8List?> Function() captureOverride,
  Future<List<Uint8List>> Function()? pickScreenshotsOverride,
}) {
  return MaterialApp(
    theme: AppTheme.build(brightness: Brightness.dark, palette: AppPalette.tunn),
    home: FeedbackScreenshotHost(
      enabled: enabled,
      palette: AppPalette.tunn,
      feedbackService: feedbackService,
      screenshotSignal: signal,
      diagnosticsBuilder: () => 'room=ready, nodes=1/1 online',
      captureOverride: captureOverride,
      pickScreenshotsOverride: pickScreenshotsOverride,
      child: const Scaffold(body: Center(child: Text('Terminal content'))),
    ),
  );
}

/// Polls real-time engine async work (`instantiateImageCodec` / `toByteData`)
/// without relying on a fixed sleep duration that flakes on slower CI runners.
Future<void> _pumpUntilFound(
  WidgetTester tester,
  Finder finder, {
  Duration timeout = const Duration(seconds: 5),
}) async {
  final deadline = DateTime.now().add(timeout);
  while (DateTime.now().isBefore(deadline)) {
    await tester.pump();
    if (finder.evaluate().isNotEmpty) {
      await tester.pumpAndSettle();
      return;
    }
    await tester.runAsync(
      () => Future<void>.delayed(const Duration(milliseconds: 10)),
    );
  }
  await tester.pumpAndSettle();
  expect(finder, findsOneWidget);
}

void main() {
  late Uint8List whitePng;
  late Uint8List bluePng;
  late Uint8List greenPng;

  setUpAll(() async {
    whitePng = await _makeSolidPng(Colors.white);
    bluePng = await _makeSolidPng(Colors.blue);
    greenPng = await _makeSolidPng(Colors.green);
  });

  testWidgets(
    'multi-screenshot pill -> Share -> redact -> add via picker -> remove -> compact diagnostics -> submit',
    (tester) async {
      final signal = _FakeScreenshotSignal();
      final service = _FakeFeedbackService();
      var captureCount = 0;
      addTearDown(signal.dispose);

      await tester.pumpWidget(
        _buildHarness(
          enabled: true,
          feedbackService: service,
          signal: signal,
          captureOverride: () async {
            captureCount++;
            return captureCount == 1 ? whitePng : bluePng;
          },
          pickScreenshotsOverride: () async => <Uint8List>[greenPng],
        ),
      );

      // First screenshot -> pill says "Send feedback?".
      signal.emitScreenshot();
      await tester.pump();
      await tester.pump();
      expect(
        find.byKey(const ValueKey('feedback-screenshot-pill')),
        findsOneWidget,
      );
      expect(find.text('Send feedback?'), findsOneWidget);

      // Second screenshot while pill is visible -> accumulates and updates label.
      signal.emitScreenshot();
      await tester.pump();
      await tester.pump();
      expect(find.text('Send 2 screenshots?'), findsOneWidget);

      // Tap Share to open FeedbackSheet with both screenshots.
      await tester.tap(find.byKey(const ValueKey('feedback-pill-share')));
      await tester.pumpAndSettle();

      expect(
        find.byKey(const ValueKey('feedback-screenshot-strip')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('feedback-screenshot-tile-0')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('feedback-screenshot-tile-1')),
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

      // Tap first screenshot tile to open Redact editor and wait for PNG decode.
      await tester.tap(find.byKey(const ValueKey('feedback-screenshot-tile-0')));
      final canvasFinder = find.byKey(const ValueKey('redaction-canvas'));
      await _pumpUntilFound(tester, canvasFinder);
      final center = tester.getCenter(canvasFinder);
      await tester.dragFrom(center - const Offset(30, 0), const Offset(60, 0));
      await tester.pump();

      // Verify Undo & redraw.
      await tester.tap(find.byKey(const ValueKey('redaction-undo')));
      await tester.pump();
      await tester.dragFrom(center - const Offset(20, 0), const Offset(40, 0));
      await tester.pump();

      await tester.tap(find.byKey(const ValueKey('redaction-done')));
      final addTileFinder = find.byKey(const ValueKey('feedback-add-screenshot'));
      await _pumpUntilFound(tester, addTileFinder);

      // Add a 3rd screenshot via the + Add tile.
      await tester.ensureVisible(addTileFinder);
      await tester.tap(addTileFinder);
      await tester.pumpAndSettle();
      expect(
        find.byKey(const ValueKey('feedback-screenshot-tile-2')),
        findsOneWidget,
      );

      // Remove the 2nd screenshot (bluePng), leaving redacted whitePng + greenPng.
      await tester.tap(
        find.byKey(const ValueKey('feedback-remove-screenshot-1')),
      );
      await tester.pumpAndSettle();
      expect(
        find.byKey(const ValueKey('feedback-screenshot-tile-2')),
        findsNothing,
      );

      // Compact diagnostics row: tap inline Preview button.
      await tester.ensureVisible(
        find.byKey(const ValueKey('feedback-diagnostics-expand')),
      );
      expect(find.text('Preview'), findsOneWidget);
      await tester.tap(find.byKey(const ValueKey('feedback-diagnostics-expand')));
      await tester.pumpAndSettle();
      expect(find.text('Hide'), findsOneWidget);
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
      expect(submitted.screenshots, hasLength(2));
      // First screenshot was redacted so it differs from the original whitePng.
      expect(submitted.screenshots[0], isNot(equals(whitePng)));
      // Second screenshot is the picked greenPng.
      expect(submitted.screenshots[1], equals(greenPng));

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
        captureOverride: () async => whitePng,
      ),
    );

    signal.emitScreenshot();
    await tester.pump();
    await tester.pump();

    await tester.tap(find.byKey(const ValueKey('feedback-pill-share')));
    await tester.pumpAndSettle();

    // Remove the single screenshot.
    await tester.tap(
      find.byKey(const ValueKey('feedback-remove-screenshot-0')),
    );
    await tester.pumpAndSettle();
    expect(
      find.byKey(const ValueKey('feedback-screenshot-tile-0')),
      findsNothing,
    );

    // Toggle compact diagnostics Checkbox OFF -> inline Preview disappears.
    await tester.ensureVisible(
      find.byKey(const ValueKey('feedback-diagnostics-switch')),
    );
    await tester.tap(find.byKey(const ValueKey('feedback-diagnostics-switch')));
    await tester.pumpAndSettle();
    expect(
      find.byKey(const ValueKey('feedback-diagnostics-expand')),
      findsNothing,
    );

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
    expect(submitted.screenshots, isEmpty);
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
        captureOverride: () async => whitePng,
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
        captureOverride: () async => whitePng,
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
        captureOverride: () async => whitePng,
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
        captureOverride: () async => whitePng,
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

  testWidgets('floating pill pauses countdown when app leaves foreground and restarts on resume', (
    tester,
  ) async {
    final signal = _FakeScreenshotSignal();
    final service = _FakeFeedbackService();
    addTearDown(signal.dispose);
    addTearDown(
      () => tester.binding.handleAppLifecycleStateChanged(
        AppLifecycleState.resumed,
      ),
    );

    await tester.pumpWidget(
      _buildHarness(
        enabled: true,
        feedbackService: service,
        signal: signal,
        captureOverride: () async => whitePng,
      ),
    );

    signal.emitScreenshot();
    await tester.pump();
    await tester.pump();
    expect(
      find.byKey(const ValueKey('feedback-screenshot-pill')),
      findsOneWidget,
    );

    // Move app out of the foreground before pillDuration elapses.
    tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
    await tester.pump(const Duration(seconds: 10));
    expect(
      find.byKey(const ValueKey('feedback-screenshot-pill')),
      findsOneWidget,
    );

    // Return to foreground: pill stays visible and gets a fresh full countdown.
    tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
    await tester.pump();
    expect(
      find.byKey(const ValueKey('feedback-screenshot-pill')),
      findsOneWidget,
    );

    await tester.pump(const Duration(seconds: 4));
    expect(
      find.byKey(const ValueKey('feedback-screenshot-pill')),
      findsOneWidget,
    );

    await tester.pump(const Duration(seconds: 2));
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
        captureOverride: () async => whitePng,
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

  testWidgets('allows submitting screenshot-only feedback without text', (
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
        captureOverride: () async => whitePng,
      ),
    );

    signal.emitScreenshot();
    await tester.pump();
    await tester.pump();
    await tester.tap(find.byKey(const ValueKey('feedback-pill-share')));
    await tester.pumpAndSettle();

    await tester.ensureVisible(
      find.byKey(const ValueKey('feedback-submit-button')),
    );
    await tester.tap(find.byKey(const ValueKey('feedback-submit-button')));
    await tester.pumpAndSettle();

    expect(service.submissions, hasLength(1));
    expect(service.submissions.single.message, isEmpty);
    expect(service.submissions.single.screenshots, hasLength(1));
  });

  testWidgets('tapping outside feedback fields dismisses keyboard', (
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
        captureOverride: () async => whitePng,
      ),
    );

    signal.emitScreenshot();
    await tester.pump();
    await tester.pump();
    await tester.tap(find.byKey(const ValueKey('feedback-pill-share')));
    await tester.pumpAndSettle();

    final messageField = find.byKey(const ValueKey('feedback-message-field'));
    await tester.ensureVisible(messageField);
    await tester.tap(messageField);
    await tester.pump();
    expect(tester.testTextInput.isVisible, isTrue);

    final sheetTitle = find.text('Send feedback').first;
    await tester.ensureVisible(sheetTitle);
    await tester.tap(sheetTitle);
    await tester.pump();

    expect(tester.testTextInput.isVisible, isFalse);
    expect(
      FocusManager.instance.primaryFocus?.context?.findAncestorWidgetOfExactType<
          TextField>(),
      isNull,
    );

    // Also verify the contact field unfocuses on tap outside.
    final contactField = find.byKey(const ValueKey('feedback-contact-field'));
    await tester.ensureVisible(contactField);
    await tester.tap(contactField);
    await tester.pump();
    expect(tester.testTextInput.isVisible, isTrue);

    await tester.ensureVisible(sheetTitle);
    await tester.tap(sheetTitle);
    await tester.pump();
    expect(tester.testTextInput.isVisible, isFalse);
  });

  testWidgets(
    'dragging feedback sheet body dismisses keyboard without closing sheet or losing text',
    (tester) async {
      final signal = _FakeScreenshotSignal();
      final service = _FakeFeedbackService();
      addTearDown(signal.dispose);

      await tester.pumpWidget(
        _buildHarness(
          enabled: true,
          feedbackService: service,
          signal: signal,
          captureOverride: () async => whitePng,
        ),
      );

      signal.emitScreenshot();
      await tester.pump();
      await tester.pump();
      await tester.tap(find.byKey(const ValueKey('feedback-pill-share')));
      await tester.pumpAndSettle();

      final messageField = find.byKey(const ValueKey('feedback-message-field'));
      await tester.ensureVisible(messageField);
      await tester.enterText(messageField, 'Keep this draft intact');
      await tester.pump();
      expect(tester.testTextInput.isVisible, isTrue);

      // Start the drag inside the focused field so PointerDown does not fire
      // onTapOutside; the vertical drag scrolls the SingleChildScrollView and
      // triggers ScrollViewKeyboardDismissBehavior.onDrag.
      final scrollViewFinder = find.byType(SingleChildScrollView);
      expect(scrollViewFinder, findsOneWidget);
      await tester.dragFrom(
        tester.getCenter(messageField),
        const Offset(0, 120),
      );
      await tester.pumpAndSettle();

      expect(tester.testTextInput.isVisible, isFalse);
      expect(messageField, findsOneWidget);
      final fieldWidget = tester.widget<TextField>(messageField);
      expect(fieldWidget.controller?.text, 'Keep this draft intact');
    },
  );

  testWidgets(
    'explicit hide-keyboard button dismisses keyboard without closing sheet',
    (tester) async {
      final signal = _FakeScreenshotSignal();
      final service = _FakeFeedbackService();
      addTearDown(signal.dispose);

      await tester.pumpWidget(
        _buildHarness(
          enabled: true,
          feedbackService: service,
          signal: signal,
          captureOverride: () async => whitePng,
        ),
      );

      signal.emitScreenshot();
      await tester.pump();
      await tester.pump();
      await tester.tap(find.byKey(const ValueKey('feedback-pill-share')));
      await tester.pumpAndSettle();

      final messageField = find.byKey(const ValueKey('feedback-message-field'));
      await tester.ensureVisible(messageField);
      await tester.enterText(messageField, 'Draft before explicit dismiss');
      await tester.pump();
      expect(tester.testTextInput.isVisible, isTrue);

      final dismissKeyboardButton = find.byKey(
        const ValueKey('feedback-dismiss-keyboard-button'),
      );
      await tester.ensureVisible(dismissKeyboardButton);
      await tester.tap(dismissKeyboardButton);
      await tester.pump();

      expect(tester.testTextInput.isVisible, isFalse);
      expect(messageField, findsOneWidget);
      final fieldWidget = tester.widget<TextField>(messageField);
      expect(fieldWidget.controller?.text, 'Draft before explicit dismiss');
    },
  );

  testWidgets(
    'hide-keyboard button onPressed callback alone dismisses keyboard without pointer event',
    (tester) async {
      final signal = _FakeScreenshotSignal();
      final service = _FakeFeedbackService();
      addTearDown(signal.dispose);

      await tester.pumpWidget(
        _buildHarness(
          enabled: true,
          feedbackService: service,
          signal: signal,
          captureOverride: () async => whitePng,
        ),
      );

      signal.emitScreenshot();
      await tester.pump();
      await tester.pump();
      await tester.tap(find.byKey(const ValueKey('feedback-pill-share')));
      await tester.pumpAndSettle();

      final messageField = find.byKey(const ValueKey('feedback-message-field'));
      await tester.ensureVisible(messageField);
      await tester.enterText(messageField, 'Draft before direct callback');
      await tester.pump();
      expect(tester.testTextInput.isVisible, isTrue);

      final dismissKeyboardButton = tester.widget<IconButton>(
        find.byKey(const ValueKey('feedback-dismiss-keyboard-button')),
      );
      expect(dismissKeyboardButton.onPressed, isNotNull);

      // Invoke onPressed directly with no pointer event so onTapOutside on the
      // focused TextField cannot mask a broken or missing button handler.
      dismissKeyboardButton.onPressed!();
      await tester.pump();

      expect(tester.testTextInput.isVisible, isFalse);
      expect(messageField, findsOneWidget);
      final fieldWidget = tester.widget<TextField>(messageField);
      expect(fieldWidget.controller?.text, 'Draft before direct callback');
    },
  );

  testWidgets(
    'feedback sheet header renders without RenderFlex overflow at 320px and 2.0x text scale',
    (tester) async {
      tester.view.physicalSize = const Size(320, 640);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final signal = _FakeScreenshotSignal();
      final service = _FakeFeedbackService();
      addTearDown(signal.dispose);

      await tester.pumpWidget(
        MediaQuery(
          data: const MediaQueryData(
            size: Size(320, 640),
            textScaler: TextScaler.linear(2.0),
          ),
          child: _buildHarness(
            enabled: true,
            feedbackService: service,
            signal: signal,
            captureOverride: () async => whitePng,
          ),
        ),
      );

      signal.emitScreenshot();
      await tester.pump();
      await tester.pump();
      await tester.tap(find.byKey(const ValueKey('feedback-pill-share')));
      await tester.pumpAndSettle();

      expect(tester.takeException(), isNull);
      expect(
        find.byKey(const ValueKey('feedback-dismiss-keyboard-button')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('feedback-close-button')),
        findsOneWidget,
      );
    },
  );

  testWidgets(
    'dragging non-scrolling feedback sheet body dismisses keyboard without closing sheet or losing text',
    (tester) async {
      tester.view.physicalSize = const Size(1024, 1366);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final signal = _FakeScreenshotSignal();
      final service = _FakeFeedbackService();
      addTearDown(signal.dispose);

      await tester.pumpWidget(
        _buildHarness(
          enabled: true,
          feedbackService: service,
          signal: signal,
          captureOverride: () async => whitePng,
        ),
      );

      signal.emitScreenshot();
      await tester.pump();
      await tester.pump();
      await tester.tap(find.byKey(const ValueKey('feedback-pill-share')));
      await tester.pumpAndSettle();

      final scrollViewFinder = find.byType(SingleChildScrollView);
      expect(scrollViewFinder, findsOneWidget);
      final scrollableFinder = find
          .descendant(
            of: scrollViewFinder,
            matching: find.byType(Scrollable),
          )
          .first;
      final scrollPosition = tester
          .state<ScrollableState>(scrollableFinder)
          .position;
      expect(scrollPosition.axis, Axis.vertical);
      expect(scrollPosition.maxScrollExtent, 0.0);

      final messageField = find.byKey(const ValueKey('feedback-message-field'));
      await tester.enterText(messageField, 'Non-scrolling draft');
      await tester.pump();
      expect(tester.testTextInput.isVisible, isTrue);
      expect(scrollPosition.maxScrollExtent, 0.0);

      // Start drag inside the focused field so PointerDown does not trigger
      // onTapOutside; AlwaysScrollableScrollPhysics allows the drag to fire
      // onDrag even when maxScrollExtent == 0.
      await tester.drag(messageField, const Offset(0, 120));
      await tester.pumpAndSettle();

      expect(tester.testTextInput.isVisible, isFalse);
      expect(messageField, findsOneWidget);
      final fieldWidget = tester.widget<TextField>(messageField);
      expect(fieldWidget.controller?.text, 'Non-scrolling draft');
    },
    // iOS only: with AlwaysScrollableScrollPhysics the gesture is accepted on
    // every platform (`shouldAcceptUserOffset` => true), but
    // `keyboardDismissBehavior: onDrag` fires on a ScrollUpdateNotification,
    // which only exists once the scroll position moves. A non-scrolling body
    // has no room to move, so the notification comes from the platform
    // physics: iOS BouncingScrollPhysics lets `pixels` move past the boundary,
    // while Android ClampingScrollPhysics clamps it at 0.0 and reports an
    // OverscrollNotification instead. The iPad-sized viewport this finding was
    // reported on is iOS; the Android case is documented in the PR body.
    variant: TargetPlatformVariant.only(TargetPlatform.iOS),
  );

  testWidgets(
    'screenshot card fits 390pt phone width, keeps 44pt+ tap targets, and survives 2x text scale',
    (tester) async {
      final signal = _FakeScreenshotSignal();
      final service = _FakeFeedbackService();
      addTearDown(signal.dispose);

      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.resetPhysicalSize);
      addTearDown(tester.view.resetDevicePixelRatio);

      Widget buildScaled(double textScale) {
        return MediaQuery(
          data: MediaQueryData(
            size: const Size(390, 844),
            textScaler: TextScaler.linear(textScale),
          ),
          child: _buildHarness(
            enabled: true,
            feedbackService: service,
            signal: signal,
            captureOverride: () async => whitePng,
          ),
        );
      }

      await tester.pumpWidget(buildScaled(1.0));

      for (var i = 0; i < 3; i++) {
        signal.emitScreenshot();
        await tester.pump();
        await tester.pump();
      }

      final pillFinder = find.byKey(const ValueKey('feedback-screenshot-pill'));
      final shareFinder = find.byKey(const ValueKey('feedback-pill-share'));
      final dismissFinder = find.byKey(const ValueKey('feedback-pill-dismiss'));

      expect(pillFinder, findsOneWidget);
      expect(tester.widget<Material>(pillFinder), isA<Material>());
      expect(find.text('Send 3 screenshots?'), findsOneWidget);
      expect(find.bySemanticsLabel('Dismiss'), findsOneWidget);
      expect(tester.takeException(), isNull);

      final pillSize = tester.getSize(pillFinder);
      final shareSize = tester.getSize(shareFinder);
      final dismissSize = tester.getSize(dismissFinder);
      expect(pillSize.width, lessThanOrEqualTo(358));
      expect(shareSize.width, greaterThanOrEqualTo(44));
      expect(shareSize.height, greaterThanOrEqualTo(44));
      expect(dismissSize.width, greaterThanOrEqualTo(44));
      expect(dismissSize.height, greaterThanOrEqualTo(44));

      // Verify large accessibility text scale does not overflow or shrink tap targets.
      await tester.pumpWidget(buildScaled(2.0));
      await tester.pump();
      expect(tester.takeException(), isNull);
      expect(find.text('Send 3 screenshots?'), findsOneWidget);
      expect(tester.getSize(shareFinder).width, greaterThanOrEqualTo(44));
      expect(tester.getSize(shareFinder).height, greaterThanOrEqualTo(44));
      expect(tester.getSize(dismissFinder).width, greaterThanOrEqualTo(44));
      expect(tester.getSize(dismissFinder).height, greaterThanOrEqualTo(44));

      // Dismiss control clears the card.
      await tester.tap(dismissFinder);
      await tester.pump();
      expect(pillFinder, findsNothing);
    },
  );
}

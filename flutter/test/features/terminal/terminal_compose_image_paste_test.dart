import 'dart:typed_data';
import 'dart:ui' as ui;

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_compose_input_bar.dart';
import 'package:wakelock_plus_platform_interface/wakelock_plus_platform_interface.dart';

import '../../support/test_doubles.dart';

class _NoopWakelock extends WakelockPlusPlatformInterface {
  @override
  Future<void> toggle({required bool enable}) async {}

  @override
  Future<bool> get enabled async => false;
}

Future<Uint8List> _createTinyPng() async {
  final recorder = ui.PictureRecorder();
  final canvas = Canvas(recorder);
  canvas.drawRect(
    const Rect.fromLTWH(0, 0, 16, 16),
    Paint()..color = const Color(0xFF2288FF),
  );
  final picture = recorder.endRecording();
  final image = await picture.toImage(16, 16);
  try {
    final data = await image.toByteData(format: ui.ImageByteFormat.png);
    return data!.buffer.asUint8List();
  } finally {
    image.dispose();
    picture.dispose();
  }
}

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
  TestWidgetsFlutterBinding.ensureInitialized();
  WakelockPlusPlatformInterface.instance = _NoopWakelock();

  late Uint8List tinyPng;

  setUpAll(() async {
    tinyPng = await _createTinyPng();
  });

  testWidgets(
    'TerminalComposeInputBar has no extra upload button and forwards pasted images',
    (tester) async {
      final controller = TextEditingController();
      addTearDown(controller.dispose);

      Uint8List? receivedBytes;
      String? receivedMime;
      String? receivedUri;

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalComposeInputBar(
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              controller: controller,
              onSend: (_) {},
              onInsert: (_) {},
              modifiersArmed: () => false,
              onModifierChord: (_) {},
              onImageInserted: (bytes, mimeType, uri) {
                receivedBytes = bytes;
                receivedMime = mimeType;
                receivedUri = uri;
              },
            ),
          ),
        ),
      );

      // Strictly only the 2 original action buttons: Insert without Enter + Send.
      expect(
        find.descendant(
          of: find.byType(TerminalComposeInputBar),
          matching: find.byType(IconButton),
        ),
        findsNWidgets(2),
      );
      expect(find.byTooltip('Insert without Enter'), findsOneWidget);
      expect(find.byTooltip('Send'), findsOneWidget);

      final textField = tester.widget<TextField>(find.byType(TextField));
      final config = textField.contentInsertionConfiguration;
      expect(config, isNotNull);
      expect(config!.allowedMimeTypes, contains('image/png'));
      expect(config.allowedMimeTypes, contains('image/jpeg'));

      // Empty payload is ignored.
      config.onContentInserted(
        KeyboardInsertedContent(
          mimeType: 'image/png',
          uri: 'content://clipboard/empty.png',
          data: Uint8List(0),
        ),
      );
      expect(receivedBytes, isNull);

      // Valid image payload fires onImageInserted.
      config.onContentInserted(
        KeyboardInsertedContent(
          mimeType: 'image/png',
          uri: 'content://clipboard/pasted.png',
          data: tinyPng,
        ),
      );
      expect(receivedBytes, equals(tinyPng));
      expect(receivedMime, 'image/png');
      expect(receivedUri, 'content://clipboard/pasted.png');
    },
  );

  testWidgets(
    'pasting an image into TerminalPage compose bar opens markup, uploads PNG, and inserts path',
    (tester) async {
      final terminalSession = TrackableTerminalSession();
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(terminalSession),
      );
      final themeController = ThemeController(InMemoryThemePreferences());
      final sftpSession = FakeSftpSession(
        home: '/home/u',
        tree: {'/home/u': []},
      );
      final sessionController = workspace.open(buildHost('h1'));
      await tester.runAsync(sessionController.connect);
      addTearDown(workspace.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: FakeSftpRepository(sftpSession),
          ),
        ),
      );
      await tester.pump();

      final textField = tester.widget<TextField>(find.byType(TextField));
      final config = textField.contentInsertionConfiguration!;
      config.onContentInserted(
        KeyboardInsertedContent(
          mimeType: 'image/png',
          uri: 'content://clipboard/clip.png',
          data: tinyPng,
        ),
      );

      // Markup page opens with "Upload" confirm button.
      await _pumpUntilFound(tester, find.byKey(const ValueKey('markup-canvas')));
      expect(find.text('Upload'), findsOneWidget);

      await tester.tap(find.byKey(const ValueKey('markup-confirm')));
      await _pumpUntilFound(tester, find.byType(TerminalComposeInputBar));
      await tester.pump(const Duration(milliseconds: 350));

      expect(sftpSession.writtenFiles.keys, hasLength(1));
      expect(sftpSession.writtenFiles.keys.single, endsWith('/clip.png'));

      final updatedField = tester.widget<TextField>(find.byType(TextField));
      expect(
        updatedField.controller!.text,
        matches(
          RegExp(
            r'^/home/u/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/clip\.png $',
          ),
        ),
      );

      await tester.pump(const Duration(milliseconds: 300));
    },
  );
}

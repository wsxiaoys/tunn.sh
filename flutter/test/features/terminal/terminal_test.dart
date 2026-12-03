
import 'package:conduit/core/app_failure.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/terminal/data/ssh_client_factory.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:conduit/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:conduit/features/terminal/presentation/terminal_keyboard_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  group('TerminalSessionController', () {
    test('ignores a connection that completes after disconnect', () async {
      final repository = PendingTerminalRepository();
      final session = TrackableTerminalSession();
      final controller = TerminalSessionController(
        host: buildHost('late'),
        repository: repository,
      );

      final connect = controller.connect();
      expect(controller.status, TerminalConnectionStatus.connecting);

      await controller.disconnect();
      repository.complete(session);
      await connect;

      expect(controller.status, TerminalConnectionStatus.disconnected);
      expect(session.closeCount, 1);

      controller.dispose();
    });

    test('sendModifierChord applies the armed modifier and consumes it', () async {
      final session = TrackableTerminalSession();
      final controller = TerminalSessionController(
        host: buildHost('chord'),
        repository: ImmediateTerminalRepository(session),
      );
      addTearDown(controller.dispose);
      await controller.connect();

      controller.keyboard.ctrl = true;
      controller.sendModifierChord('c');
      expect(session.sent.map(String.fromCharCodes), ['\x03']);
      expect(controller.keyboard.ctrl, isFalse);

      controller.keyboard.alt = true;
      controller.sendModifierChord('a');
      expect(session.sent.map(String.fromCharCodes).last, '\x1bA');
      expect(controller.keyboard.alt, isFalse);

      // A character with no chord encoding still sends as text, and the
      // modifier is consumed rather than sticking.
      controller.keyboard.ctrl = true;
      controller.sendModifierChord('1');
      expect(session.sent.map(String.fromCharCodes).last, '1');
      expect(controller.keyboard.ctrl, isFalse);
    });

    test('re-homes a roaming session when connectivity changes', () async {
      final session = FakeRoamingTerminalSession();
      final connectivity = FakeNetworkConnectivity();
      final controller = TerminalSessionController(
        host: buildHost('roam'),
        repository: ImmediateTerminalRepository(session),
        connectivity: connectivity,
      );

      await controller.connect();
      expect(controller.status, TerminalConnectionStatus.connected);

      connectivity.emit();
      await Future<void>.delayed(Duration.zero);
      expect(session.rehomeCount, 1);

      await controller.disconnect();
      connectivity.emit();
      await Future<void>.delayed(Duration.zero);
      expect(session.rehomeCount, 1);

      controller.dispose();
    });

    test('ignores connectivity changes for a non-roaming session', () async {
      final session = TrackableTerminalSession();
      final connectivity = FakeNetworkConnectivity();
      final controller = TerminalSessionController(
        host: buildHost('ssh'),
        repository: ImmediateTerminalRepository(session),
        connectivity: connectivity,
      );

      await controller.connect();
      connectivity.emit();
      await Future<void>.delayed(Duration.zero);

      expect(controller.status, TerminalConnectionStatus.connected);

      controller.dispose();
    });

    testWidgets('repeats held keyboard row navigation keys', (tester) async {
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalKeyboardBar(
              controller: controller,
              focusNode: focusNode,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              rows: const [
                TerminalKeyboardRow(
                  items: [
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.arrowDown,
                    ),
                  ],
                ),
              ],
            ),
          ),
        ),
      );

      final key = find.descendant(
        of: find.byKey(keyboardBarArrowsKey),
        matching: find.byIcon(Icons.keyboard_arrow_down_rounded),
      );
      // The arrows sit in the drawer's pinned pad, revealed by the chevron.
      await tester.tap(find.byKey(keyboardBarToggleKey));
      await tester.pumpAndSettle();

      final gesture = await tester.press(key);

      expect(controller.sentKeys, isEmpty);

      await tester.pump(const Duration(milliseconds: 249));
      expect(controller.sentKeys, isEmpty);

      await tester.pump(const Duration(milliseconds: 1));
      expect(controller.sentKeys, [TerminalKey.arrowDown]);

      await tester.pump(const Duration(milliseconds: 60));
      expect(controller.sentKeys, [
        TerminalKey.arrowDown,
        TerminalKey.arrowDown,
      ]);

      await gesture.up();
      await tester.pump(const Duration(milliseconds: 180));
      expect(controller.sentKeys, [
        TerminalKey.arrowDown,
        TerminalKey.arrowDown,
      ]);
    });

    testWidgets('does not send a keyboard row key while scrolling', (
      tester,
    ) async {
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalKeyboardBar(
              controller: controller,
              focusNode: focusNode,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              rows: const [
                TerminalKeyboardRow(
                  items: [
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.control,
                    ),
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.controlC,
                    ),
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.controlD,
                    ),
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.tab,
                    ),
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.pageDown,
                    ),
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.arrowRight,
                    ),
                  ],
                ),
              ],
            ),
          ),
        ),
      );

      final gesture = await tester.startGesture(
        tester.getCenter(find.text('^C')),
      );
      await gesture.moveBy(const Offset(-60, 0));
      await tester.pump();
      await gesture.up();

      expect(controller.sentControlKeys, isEmpty);
      expect(controller.sentKeys, isEmpty);
      expect(controller.sentText, isEmpty);

      final toggleGesture = await tester.startGesture(
        tester.getCenter(find.text('Ctrl')),
      );
      await toggleGesture.moveBy(const Offset(-60, 0));
      await tester.pump();
      await toggleGesture.up();

      expect(controller.keyboard.ctrl, isFalse);
    });

    testWidgets('sizes keyboard keys to fit longer labels', (
      tester,
    ) async {
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalKeyboardBar(
              controller: controller,
              focusNode: focusNode,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              rows: const [
                TerminalKeyboardRow(
                  items: [
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.control,
                    ),
                    TerminalKeyboardItem(
                      id: 'snapshot',
                      kind: TerminalKeyboardItemKind.customText,
                      label: 'Snapshot',
                      text: 'snapshot',
                    ),
                  ],
                ),
              ],
            ),
          ),
        ),
      );

      final controlKey = find.ancestor(
        of: find.text('Ctrl'),
        matching: find.byType(AnimatedContainer),
      );
      final longKey = find
          .ancestor(
            of: find.text('Snapshot'),
            matching: find.byType(Container),
          )
          .first;

      expect(tester.getSize(longKey).width, greaterThan(50));
      expect(
        tester.getSize(longKey).width,
        greaterThan(tester.getSize(controlKey).width),
      );
    });

    testWidgets('sends custom keyboard row items', (tester) async {
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalKeyboardBar(
              controller: controller,
              focusNode: focusNode,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              rows: const [
                TerminalKeyboardRow(
                  items: [
                    TerminalKeyboardItem(
                      id: 'custom:text',
                      kind: TerminalKeyboardItemKind.customText,
                      label: 'gs',
                      text: 'git status',
                      submit: true,
                    ),
                    TerminalKeyboardItem(
                      id: 'custom:ctrl',
                      kind: TerminalKeyboardItemKind.customControl,
                      label: 'C-a',
                      controlKey: 'A',
                    ),
                  ],
                ),
              ],
            ),
          ),
        ),
      );

      await tester.tap(find.text('gs'));
      await tester.tap(find.text('C-a'));

      expect(controller.sentText, ['git status\r']);
      expect(controller.sentControlKeys, [TerminalKey.keyA]);
    });

    test('keyboard input clears toggled row modifiers after one key', () {
      final handler = _RecordingInputHandler();
      final keyboard = TerminalKeyboardController(handler)..ctrl = true;
      final terminal = Terminal();

      final output = keyboard(
        TerminalKeyboardEvent(
          key: TerminalKey.keyC,
          shift: false,
          ctrl: false,
          alt: false,
          state: terminal,
          altBuffer: false,
          platform: TerminalTargetPlatform.unknown,
        ),
      );

      expect(output, 'ok');
      expect(handler.events.single.ctrl, isTrue);
      expect(keyboard.ctrl, isFalse);
    });

    test(
      'deduplicates iOS enter events delivered through two input paths',
      () async {
        debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
        addTearDown(() => debugDefaultTargetPlatformOverride = null);

        final session = TrackableTerminalSession();
        final controller = TerminalSessionController(
          host: buildHost('ios-enter'),
          repository: ImmediateTerminalRepository(session),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        controller.sendKey(TerminalKey.enter);
        controller.sendKey(TerminalKey.enter);

        expect(session.sent.map(String.fromCharCodes), ['\r']);
      },
    );

    test(
      'deduplicates mixed iOS enter outputs from action and text input',
      () async {
        debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
        addTearDown(() => debugDefaultTargetPlatformOverride = null);

        final session = TrackableTerminalSession();
        final controller = TerminalSessionController(
          host: buildHost('ios-mixed-enter'),
          repository: ImmediateTerminalRepository(session),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        controller.sendKey(TerminalKey.enter);
        controller.sendText('\n');

        expect(session.sent.map(String.fromCharCodes), ['\r']);
      },
    );

    test('normalizes enter key output to the configured sequence', () async {
      final session = TrackableTerminalSession();
      final controller = TerminalSessionController(
        host: buildHost('enter-sequence'),
        repository: ImmediateTerminalRepository(session),
        enterSequence: TerminalEnterSequence.crlf,
      );
      addTearDown(controller.dispose);

      await controller.connect();
      controller.sendKey(TerminalKey.enter);

      expect(session.sent.map(String.fromCharCodes), ['\r\n']);
    });

    test('normalizes raw LF enter output to the configured sequence', () async {
      final session = TrackableTerminalSession();
      final controller = TerminalSessionController(
        host: buildHost('enter-lf'),
        repository: ImmediateTerminalRepository(session),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      controller.sendText('\n');

      expect(session.sent.map(String.fromCharCodes), ['\r']);
    });
  });

  group('SshClientFactory bastion references', () {
    const jump = RoomTarget(
      id: 'jump',
      name: 'Jump',
      host: 'jump.example.com',
      port: 2222,
      username: 'jumper',
      privateKey: 'jump-key',
    );

    test('resolves a referenced machine and clears its own bastion', () {
      final factory = SshClientFactory(
        resolveBastionHost: (id) => id == 'jump' ? jump : null,
      );
      final target = buildHost('target').copyWith(bastionHostId: 'jump');

      final profile = factory.referencedBastionProfileForTesting(target);

      expect(profile?.host, 'jump.example.com');
      expect(profile?.port, 2222);
      expect(profile?.username, 'jumper');
      expect(profile?.bastionHostId, isEmpty);
      expect(profile?.hasBastion, isFalse);
    });

    test('throws when the referenced machine is missing', () {
      final factory = SshClientFactory();
      final target = buildHost('target').copyWith(bastionHostId: 'missing');

      expect(
        () => factory.referencedBastionProfileForTesting(target),
        throwsA(
          isA<AppFailure>().having(
            (failure) => failure.message,
            'message',
            contains('no longer available'),
          ),
        ),
      );
    });

    test('rejects self references', () {
      final selfFactory = SshClientFactory(
        resolveBastionHost: (id) => id == 'target' ? buildHost('target') : null,
      );

      expect(
        () => selfFactory.referencedBastionProfileForTesting(
          buildHost('target').copyWith(bastionHostId: 'target'),
        ),
        throwsA(isA<AppFailure>()),
      );
    });

    test('returns null when no bastion machine is referenced', () {
      final factory = SshClientFactory();

      expect(
        factory.referencedBastionProfileForTesting(buildHost('target')),
        isNull,
      );
    });
  });

  group('live tunnel route', () {
    test('the controller surfaces the session route and clears it on close',
        () async {
      final route = ValueNotifier<TunnelRoute?>(
        const TunnelRoute(kind: TunnelRouteKind.relay, rtt: Duration.zero),
      );
      final controller = TerminalSessionController(
        host: buildHost('route'),
        repository: ImmediateTerminalRepository(
          TrackableTerminalSession(tunnelRoute: route),
        ),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      expect(controller.tunnelRoute?.kind, TunnelRouteKind.relay);

      var notifications = 0;
      controller.addListener(() => notifications += 1);
      route.value = const TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: Duration(milliseconds: 9),
      );
      expect(controller.tunnelRoute?.kind, TunnelRouteKind.direct);
      expect(controller.tunnelRoute?.rtt, const Duration(milliseconds: 9));
      expect(notifications, 1);

      await controller.disconnect();
      expect(controller.tunnelRoute, isNull);
      route.dispose();
    });

    test('tunnelRouteLabel maps every kind and appends the RTT', () {
      expect(
        tunnelRouteLabel(
          const TunnelRoute(kind: TunnelRouteKind.direct, rtt: Duration(milliseconds: 12)),
        ),
        'Direct · 12ms',
      );
      expect(
        tunnelRouteLabel(
          const TunnelRoute(kind: TunnelRouteKind.directWan, rtt: Duration.zero),
        ),
        'Direct',
      );
      expect(
        tunnelRouteLabel(
          const TunnelRoute(kind: TunnelRouteKind.peerRelay, rtt: Duration(milliseconds: 20)),
        ),
        'Peer relay · 20ms',
      );
      expect(
        tunnelRouteLabel(
          const TunnelRoute(kind: TunnelRouteKind.relay, rtt: Duration.zero),
        ),
        'Relay',
      );
      // An unknown future kind is shown verbatim rather than hidden.
      expect(
        tunnelRouteLabel(
          const TunnelRoute(kind: 'quantum', rtt: Duration.zero),
        ),
        'quantum',
      );
    });

    testWidgets('the header chip updates in place when the route changes',
        (tester) async {
      final route = ValueNotifier<TunnelRoute?>(
        const TunnelRoute(kind: TunnelRouteKind.relay, rtt: Duration.zero),
      );
      final controller = TerminalSessionController(
        host: buildHost('chip'),
        repository: ImmediateTerminalRepository(
          TrackableTerminalSession(tunnelRoute: route),
        ),
      );
      addTearDown(controller.dispose);
      // connect() awaits the session's subscriptions, which the widget-test
      // fake-async zone does not drive; runAsync runs it on the real loop (the
      // same pattern terminal_upload_test.dart uses).
      await tester.runAsync(controller.connect);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: ListenableBuilder(
              listenable: controller,
              builder: (context, _) => TerminalHeader(
                session: controller,
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                onBack: () {},
              ),
            ),
          ),
        ),
      );
      expect(find.text('Relay'), findsOneWidget);

      route.value = const TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: Duration(milliseconds: 12),
      );
      await tester.pump();
      expect(find.text('Direct · 12ms'), findsOneWidget);
      expect(find.text('Relay'), findsNothing);

      route.dispose();
    });
  });
}

class _RecordingTerminalSessionController extends TerminalSessionController {
  _RecordingTerminalSessionController({RoomTarget? host})
    : super(
        host: host ?? buildHost('repeat'),
        repository: NoNetworkTerminalRepository(),
      );

  final List<TerminalKey> sentKeys = <TerminalKey>[];
  final List<TerminalKey> sentControlKeys = <TerminalKey>[];
  final List<String> sentText = <String>[];

  @override
  void sendKey(TerminalKey key, {bool shift = false}) {
    sentKeys.add(key);
    keyboard.clearModifiers();
  }

  @override
  void sendControl(TerminalKey key) {
    sentControlKeys.add(key);
    keyboard.clearModifiers();
  }

  @override
  void sendText(String text) {
    sentText.add(text);
    keyboard.clearModifiers();
  }
}

class _RecordingInputHandler extends TerminalInputHandler {
  final List<TerminalKeyboardEvent> events = <TerminalKeyboardEvent>[];

  @override
  String? call(TerminalKeyboardEvent event) {
    events.add(event);
    return 'ok';
  }
}

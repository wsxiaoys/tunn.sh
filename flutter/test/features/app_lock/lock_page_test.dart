import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/app_lock/domain/app_authenticator.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';
import 'package:tunn_app/features/app_lock/presentation/lock_page.dart';

import '../../support/test_doubles.dart';

/// Counts every authenticate()/canAuthenticate() call and answers with
/// [result]; while [gate] is set, canAuthenticate() waits on it so the page can
/// be observed in the `checking` state.
class _CountingAuthenticator implements AppAuthenticator {
  _CountingAuthenticator(this.result, {this.available = true});

  AppAuthenticationResult result;
  bool available;
  Completer<void>? gate;
  int checks = 0;
  int prompts = 0;

  @override
  Future<bool> canAuthenticate() async {
    checks++;
    final pending = gate;
    if (pending != null) {
      await pending.future;
    }
    return available;
  }

  @override
  Future<AppAuthenticationResult> authenticate() async {
    prompts++;
    return result;
  }
}

const _defaultCopy = 'Private SSH workspaces, protected locally.';

Future<AppLockController> _pumpLockPage(
  WidgetTester tester,
  AppAuthenticator authenticator,
) async {
  final controller = AppLockController(authenticator);
  final themeController = ThemeController(InMemoryThemePreferences());
  await tester.pumpWidget(
    MaterialApp(
      home: LockPage(controller: controller, themeController: themeController),
    ),
  );
  // The post-frame callback fires the automatic unlock attempt.
  await tester.pumpAndSettle();
  return controller;
}

void main() {
  group('LockPage', () {
    testWidgets('draws no biometric-specific glyph', (tester) async {
      final auth = _CountingAuthenticator(AppAuthenticationResult.cancelled);
      await _pumpLockPage(tester, auth);

      expect(find.byIcon(Icons.fingerprint), findsNothing);
      expect(find.byIcon(Icons.lock_open_rounded), findsOneWidget);
      // Text-only hero: the one mark on the page sits on the button, not above
      // the wordmark.
      expect(
        find.descendant(
          of: find.byType(TextButton),
          matching: find.byIcon(Icons.lock_open_rounded),
        ),
        findsOneWidget,
      );
      expect(
        find.text('Encrypted SSH sessions • zero cloud sync'),
        findsNothing,
      );
      expect(find.byTooltip('Appearance'), findsOneWidget);
    });

    testWidgets('locked: shows no subtitle copy and retries on tap', (
      tester,
    ) async {
      final auth = _CountingAuthenticator(AppAuthenticationResult.cancelled);
      final controller = await _pumpLockPage(tester, auth);

      expect(controller.status, AppLockStatus.locked);
      expect(find.byType(TunnWordmark), findsOneWidget);
      expect(find.text('Authentication was cancelled.'), findsNothing);
      expect(find.text(_defaultCopy), findsNothing);
      expect(find.text('Continue without auth'), findsNothing);
      // The automatic attempt on entry.
      expect(auth.prompts, 1);

      await tester.tap(find.text('Unlock'));
      await tester.pumpAndSettle();
      expect(auth.prompts, 2);
    });

    testWidgets('checking: shows progress, no subtitle copy, inert retry', (
      tester,
    ) async {
      final auth = _CountingAuthenticator(AppAuthenticationResult.success)
        ..gate = Completer<void>();
      final controller = AppLockController(auth);
      final themeController = ThemeController(InMemoryThemePreferences());
      await tester.pumpWidget(
        MaterialApp(
          home: LockPage(
            controller: controller,
            themeController: themeController,
          ),
        ),
      );
      await tester.pump();

      expect(controller.status, AppLockStatus.checking);
      expect(find.text(_defaultCopy), findsNothing);
      expect(find.text('Authentication was cancelled.'), findsNothing);
      expect(find.byType(CircularProgressIndicator), findsOneWidget);
      expect(auth.checks, 1);

      await tester.tap(find.text('Unlock'));
      await tester.pump();
      expect(auth.checks, 1, reason: 'retry must be disabled while checking');

      auth.gate!.complete();
      await tester.pumpAndSettle();
      expect(controller.status, AppLockStatus.unlocked);
    });

    testWidgets('unlocked: shows no subtitle copy', (tester) async {
      final auth = _CountingAuthenticator(AppAuthenticationResult.success);
      final controller = await _pumpLockPage(tester, auth);

      expect(controller.status, AppLockStatus.unlocked);
      expect(find.text(_defaultCopy), findsNothing);
      expect(find.text('Authentication was cancelled.'), findsNothing);
    });

    testWidgets('unavailable: error copy, Retry, and Continue without auth', (
      tester,
    ) async {
      final auth = _CountingAuthenticator(
        AppAuthenticationResult.success,
        available: false,
      );
      final controller = await _pumpLockPage(tester, auth);

      expect(controller.status, AppLockStatus.unavailable);
      final message = find.textContaining(
        'Device authentication is not configured.',
      );
      expect(message, findsOneWidget);
      final context = tester.element(message);
      expect(
        tester.widget<Text>(message).style?.color,
        Theme.of(context).colorScheme.error,
      );
      expect(auth.checks, 1);

      await tester.tap(find.text('Retry'));
      await tester.pumpAndSettle();
      expect(auth.checks, 2);

      await tester.tap(find.text('Continue without auth'));
      await tester.pumpAndSettle();
      expect(controller.isUnlocked, isTrue);
    });

    testWidgets(
      'pins the wordmark to exact full-screen centre across all states',
      (tester) async {
        // iPhone 16 Pro Max: 440x956 pt, 62pt status bar, 34pt home indicator.
        tester.view.physicalSize = const Size(1320, 2868);
        tester.view.devicePixelRatio = 3.0;
        tester.view.padding = const FakeViewPadding(
          top: 62 * 3,
          bottom: 34 * 3,
        );
        tester.view.viewPadding = const FakeViewPadding(
          top: 62 * 3,
          bottom: 34 * 3,
        );
        addTearDown(tester.view.reset);

        Future<void> pump(
          AppAuthenticator authenticator, {
          bool settle = true,
        }) async {
          final controller = AppLockController(authenticator);
          await tester.pumpWidget(
            MaterialApp(
              theme: AppTheme.build(
                brightness: Brightness.dark,
                palette: AppPalette.tunn,
              ),
              home: LockPage(
                key: UniqueKey(),
                controller: controller,
                themeController: ThemeController(InMemoryThemePreferences()),
              ),
            ),
          );
          if (settle) {
            await tester.pumpAndSettle();
          } else {
            await tester.pump();
          }
        }

        const expectedCenter = Offset(220, 478);

        // Locked (cancelled) state.
        await pump(ScriptedAuthenticator(AppAuthenticationResult.cancelled));
        expect(tester.getCenter(find.byType(TunnWordmark)), expectedCenter);

        // Checking state.
        final checkingAuth = _CountingAuthenticator(
          AppAuthenticationResult.success,
        )..gate = Completer<void>();
        await pump(checkingAuth, settle: false);
        expect(tester.getCenter(find.byType(TunnWordmark)), expectedCenter);
        checkingAuth.gate!.complete();
        await tester.pumpAndSettle();

        // Unavailable state (with error message + two buttons).
        await pump(UnavailableAuthenticator());
        expect(tester.getCenter(find.byType(TunnWordmark)), expectedCenter);
      },
    );
  });
}

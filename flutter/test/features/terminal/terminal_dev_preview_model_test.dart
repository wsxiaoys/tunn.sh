import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';

void main() {
  group('TerminalDevPreviewSession domain model', () {
    test('mockTerminalDevPreviewSession returns realistic defaults', () {
      final session = mockTerminalDevPreviewSession();

      expect(session.nodeName, 'workstation-a');
      expect(session.port, 5173);
      expect(session.path, '/dashboard');
      expect(session.hmrConnected, isTrue);
      expect(session.hostLabel, 'workstation-a.tunn:5173');
      expect(session.url, 'http://workstation-a.tunn:5173/dashboard');
    });

    test('hostLabel and url reflect custom session fields', () {
      const session = TerminalDevPreviewSession(
        nodeName: 'dev-box',
        port: 3000,
        path: '/settings',
        hmrConnected: false,
      );

      expect(session.hostLabel, 'dev-box.tunn:3000');
      expect(session.url, 'http://dev-box.tunn:3000/settings');
      expect(session.hmrConnected, isFalse);
      expect(session.commentCount, 0);
    });

    test(
      'TerminalDevPreviewComment, mockTerminalDevPreviewComments, and formatAgentCommentsPrompt',
      () {
        final comments = mockTerminalDevPreviewComments();
        expect(comments.length, 3);

        expect(
          comments[0].targetKind,
          TerminalDevPreviewCommentTargetKind.text,
        );
        expect(comments[0].selectedText, 'ACTIVE TUNNELS');
        expect(comments[0].selector, '.kpi-card[data-metric="tunnels"] .label');
        expect(
          comments[0].comment,
          'Shorten label to "TUNNELS" to match mobile density',
        );

        expect(
          comments[1].targetKind,
          TerminalDevPreviewCommentTargetKind.element,
        );
        expect(comments[1].selectedText, '<LatencyChart />');
        expect(comments[1].selector, 'section.latency-chart');
        expect(
          comments[1].comment,
          'Increase bar corner radius and add a 20ms max label',
        );

        expect(
          comments[2].targetKind,
          TerminalDevPreviewCommentTargetKind.screenshot,
        );
        expect(comments[2].selectedText, 'Annotated screenshot');
        expect(comments[2].selector, 'viewport · 390×844');
        expect(
          comments[2].comment,
          'Circled header spacing and arrowed the chart title (via #759 markup)',
        );
        expect(comments[2].screenshotBytes, isNull);

        final session = mockTerminalDevPreviewSession(comments: comments);
        expect(session.commentCount, 3);

        final prompt = session.formatAgentCommentsPrompt();
        expect(prompt, contains('http://workstation-a.tunn:5173/dashboard'));
        expect(
          prompt,
          contains(
            '1. [Text] "ACTIVE TUNNELS" (.kpi-card[data-metric="tunnels"] .label): '
            'Shorten label to "TUNNELS" to match mobile density',
          ),
        );
        expect(
          prompt,
          contains(
            '2. [Element] <LatencyChart /> (section.latency-chart): '
            'Increase bar corner radius and add a 20ms max label',
          ),
        );
        expect(
          prompt,
          contains(
            '3. [Screenshot] Annotated screenshot (viewport · 390×844): '
            'Circled header spacing and arrowed the chart title (via #759 markup)',
          ),
        );

        final promptWithImages = session.formatAgentCommentsPrompt(
          uploadedScreenshotPaths: const <String, String>{
            'comment-1': '/ignored/for/text.png',
            'comment-3': '/home/dev/.tunn/uploads/2026-12-10/shot.png',
          },
        );
        expect(
          promptWithImages,
          contains('  Image: /home/dev/.tunn/uploads/2026-12-10/shot.png'),
        );
        expect(promptWithImages, isNot(contains('/ignored/for/text.png')));
      },
    );

    test(
      'TerminalDevPreviewSession.fromUrl and copyWith parse URLs accurately',
      () {
        final roomHttp = TerminalDevPreviewSession.fromUrl(
          'http://workstation-a.tunn:5173/dashboard?tab=latency',
          fallbackNodeName: 'fallback',
        );
        expect(roomHttp, isNotNull);
        expect(roomHttp!.nodeName, 'workstation-a');
        expect(roomHttp.port, 5173);
        expect(roomHttp.path, '/dashboard?tab=latency');
        expect(
          roomHttp.url,
          'http://workstation-a.tunn:5173/dashboard?tab=latency',
        );

        final roomHttps = TerminalDevPreviewSession.fromUrl(
          'https://dev-box.tunn/settings',
          fallbackNodeName: 'fallback',
        );
        expect(roomHttps, isNotNull);
        expect(roomHttps!.nodeName, 'dev-box');
        expect(roomHttps.port, 443);
        expect(roomHttps.path, '/settings');
        expect(roomHttps.url, 'https://dev-box.tunn:443/settings');

        final defaultHttpPort = TerminalDevPreviewSession.fromUrl(
          'http://dev-box.tunn',
          fallbackNodeName: 'fallback',
        );
        expect(defaultHttpPort, isNotNull);
        expect(defaultHttpPort!.port, 80);
        expect(defaultHttpPort.path, '/');

        final loopback = TerminalDevPreviewSession.fromUrl(
          'http://localhost:3000/login',
          fallbackNodeName: 'laptop',
        );
        expect(loopback, isNotNull);
        expect(loopback!.nodeName, 'laptop');
        expect(loopback.port, 3000);
        expect(loopback.path, '/login');

        final copied = loopback.copyWith(
          port: 8080,
          path: '/home',
          hmrConnected: false,
        );
        expect(copied.nodeName, 'laptop');
        expect(copied.port, 8080);
        expect(copied.path, '/home');
        expect(copied.hmrConnected, isFalse);

        expect(
          TerminalDevPreviewSession.fromUrl('', fallbackNodeName: 'laptop'),
          isNull,
        );
        expect(
          TerminalDevPreviewSession.fromUrl(
            'ftp://box.tunn:21/',
            fallbackNodeName: 'laptop',
          ),
          isNull,
        );
      },
    );

    test(
      'TerminalFloatingItem supports devPreview defaults and idForDevPreview',
      () {
        final now = DateTime(2026, 12, 10);
        final fileItem = TerminalFloatingItem(
          id: TerminalFloatingItem.idFor('/workspace/README.md'),
          nodeId: 'workstation-a',
          path: '/workspace/README.md',
          title: 'README.md',
          subtitle: '/workspace/README.md',
          floatedAt: now,
        );

        expect(fileItem.kind, TerminalFloatingItemKind.file);
        expect(fileItem.isDevPreview, isFalse);
        expect(fileItem.previewUrl, isNull);
        expect(fileItem.hmrConnected, isFalse);

        expect(
          TerminalFloatingItem.idForDevPreview('workstation-a.tunn:5173'),
          'preview:workstation-a.tunn:5173',
        );

        final previewItem = fileItem.copyWith(
          id: TerminalFloatingItem.idForDevPreview('workstation-a.tunn:5173'),
          kind: TerminalFloatingItemKind.devPreview,
          previewUrl: 'http://workstation-a.tunn:5173/dashboard',
          hmrConnected: true,
        );

        expect(previewItem.isDevPreview, isTrue);
        expect(
          previewItem.previewUrl,
          'http://workstation-a.tunn:5173/dashboard',
        );
        expect(previewItem.hmrConnected, isTrue);
        expect(terminalFloatingItemIcon(previewItem), Icons.language_rounded);
      },
    );

    test('TerminalDevPreviewSession defaults and helpers', () {
      final httpSession = TerminalDevPreviewSession.fromUrl(
        'http://laptop.tunn:5173/app',
        fallbackNodeName: 'laptop',
      )!;
      expect(httpSession.rewriteHostToLocalhost, isTrue);
      expect(httpSession.supportsRewriteHost, isTrue);
      expect(httpSession.effectiveRewriteHost, isTrue);
      expect(httpSession.localhostHostHeader, 'localhost:5173');

      final port80 = TerminalDevPreviewSession.fromUrl(
        'http://laptop.tunn/',
        fallbackNodeName: 'laptop',
      )!;
      expect(port80.localhostHostHeader, 'localhost');

      final httpsSession = TerminalDevPreviewSession.fromUrl(
        'https://laptop.tunn:8443/app',
        fallbackNodeName: 'laptop',
      )!;
      expect(httpsSession.rewriteHostToLocalhost, isFalse);
      expect(httpsSession.supportsRewriteHost, isFalse);
      expect(httpsSession.effectiveRewriteHost, isFalse);

      final toggledOff = httpSession.copyWith(rewriteHostToLocalhost: false);
      expect(toggledOff.effectiveRewriteHost, isFalse);
      expect(toggledOff == httpSession, isFalse);
      expect(
        toggledOff.copyWith(rewriteHostToLocalhost: true),
        equals(httpSession),
      );
      expect(
        toggledOff.copyWith(rewriteHostToLocalhost: true).hashCode,
        equals(httpSession.hashCode),
      );
    });
  });
}

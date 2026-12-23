import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/ipad_mock/domain/ipad_mock_models.dart';

/// Desktop-first onboarding mock: auto-detects `~/.ssh/id_ed25519` so macOS
/// users connect in 1 click without scanning a QR code.
class DesktopOnboardingMockView extends StatelessWidget {
  const DesktopOnboardingMockView({
    required this.controller,
    super.key,
  });

  final IpadWorkspaceMockController controller;

  @override
  Widget build(BuildContext context) {
    final brightness = controller.brightness;
    final palette = controller.palette;
    final canvas = palette.canvasFor(brightness);
    final panel = palette.panelFor(brightness);
    final elevated = palette.panelElevatedFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);

    return Scaffold(
      key: const Key('desktop_onboarding_view'),
      backgroundColor: canvas,
      body: Column(
        children: <Widget>[
          // Top macOS traffic lights bar
          Padding(
            padding: const EdgeInsets.fromLTRB(16, 12, 16, 0),
            child: Row(
              children: <Widget>[
                Row(
                  mainAxisSize: MainAxisSize.min,
                  children: const <Widget>[
                    _WindowDot(Color(0xFFFF5F57)),
                    SizedBox(width: 7),
                    _WindowDot(Color(0xFFFEBC2E)),
                    SizedBox(width: 7),
                    _WindowDot(Color(0xFF28C840)),
                  ],
                ),
                const Spacer(),
                Text(
                  'tunn.sh Desktop',
                  style: TextStyle(
                    color: muted,
                    fontSize: 12,
                    fontWeight: FontWeight.w500,
                  ),
                ),
                const Spacer(),
                const SizedBox(width: 48),
              ],
            ),
          ),

          Expanded(
            child: Center(
              child: ConstrainedBox(
                constraints: const BoxConstraints(maxWidth: 460),
                child: Container(
                  padding: const EdgeInsets.all(28),
                  decoration: BoxDecoration(
                    color: panel,
                    borderRadius: BorderRadius.circular(TunnRadius.tile),
                    border: Border.all(color: hairline),
                  ),
                  child: Column(
                    mainAxisSize: MainAxisSize.min,
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: <Widget>[
                      Row(
                        children: <Widget>[
                          const TunnGlyph(size: 32),
                          const SizedBox(width: 12),
                          Column(
                            crossAxisAlignment: CrossAxisAlignment.start,
                            children: <Widget>[
                              Text(
                                'tunn.sh',
                                style: TextStyle(
                                  color: fg,
                                  fontSize: 20,
                                  fontWeight: FontWeight.w700,
                                  letterSpacing: -0.3,
                                ),
                              ),
                              Text(
                                'SSH workspaces · Desktop',
                                style: TextStyle(color: muted, fontSize: 12),
                              ),
                            ],
                          ),
                        ],
                      ),
                      const SizedBox(height: 22),
                      Text(
                        'LOCAL SSH IDENTITY DETECTED',
                        style: TextStyle(
                          color: muted,
                          fontSize: 10.5,
                          fontWeight: FontWeight.w700,
                          letterSpacing: 1.0,
                        ),
                      ),
                      const SizedBox(height: 10),
                      Container(
                        padding: const EdgeInsets.all(14),
                        decoration: BoxDecoration(
                          color: elevated,
                          borderRadius: BorderRadius.circular(
                            TunnRadius.control,
                          ),
                          border: Border.all(
                            color: accent.withValues(alpha: 0.45),
                          ),
                        ),
                        child: Row(
                          children: <Widget>[
                            Container(
                              width: 36,
                              height: 36,
                              decoration: BoxDecoration(
                                color: accent.withValues(alpha: 0.14),
                                borderRadius: BorderRadius.circular(
                                  TunnRadius.well,
                                ),
                              ),
                              child: Icon(
                                Icons.key_rounded,
                                size: 18,
                                color: accent,
                              ),
                            ),
                            const SizedBox(width: 12),
                            Expanded(
                              child: Column(
                                crossAxisAlignment: CrossAxisAlignment.start,
                                children: <Widget>[
                                  Row(
                                    children: <Widget>[
                                      Flexible(
                                        child: Text(
                                          '~/.ssh/id_ed25519',
                                          maxLines: 1,
                                          overflow: TextOverflow.ellipsis,
                                          style: TextStyle(
                                            color: fg,
                                            fontSize: 13,
                                            fontWeight: FontWeight.w600,
                                            fontFamily:
                                                'IoskeleyMonoTermNerdFontMono',
                                          ),
                                        ),
                                      ),
                                      const SizedBox(width: 8),
                                      TunnStatusPill(
                                        label: 'Ed25519',
                                        color: palette.success,
                                        compact: true,
                                      ),
                                    ],
                                  ),
                                  const SizedBox(height: 3),
                                  Text(
                                    'SHA256:k9fQ2mN7xV3pR8tL…  ·  relay tunn.sh:22',
                                    maxLines: 1,
                                    overflow: TextOverflow.ellipsis,
                                    style: TextStyle(
                                      color: muted,
                                      fontSize: 11,
                                      fontFamily:
                                          'IoskeleyMonoTermNerdFontMono',
                                    ),
                                  ),
                                ],
                              ),
                            ),
                          ],
                        ),
                      ),
                      const SizedBox(height: 18),
                      SizedBox(
                        width: double.infinity,
                        child: FilledButton.icon(
                          key: const Key('desktop_onboarding_connect'),
                          onPressed: () =>
                              controller.setOnboardingOpen(false),
                          style: FilledButton.styleFrom(
                            backgroundColor: accent,
                            foregroundColor: palette.onAccentFor(brightness),
                            padding: const EdgeInsets.symmetric(vertical: 12),
                            shape: RoundedRectangleBorder(
                              borderRadius: BorderRadius.circular(
                                TunnRadius.control,
                              ),
                            ),
                          ),
                          icon: const Icon(Icons.bolt_rounded, size: 17),
                          label: const Text(
                            'Connect with ~/.ssh/id_ed25519',
                            style: TextStyle(
                              fontSize: 13.5,
                              fontWeight: FontWeight.w700,
                            ),
                          ),
                        ),
                      ),
                      const SizedBox(height: 14),
                      Row(
                        children: <Widget>[
                          Expanded(child: Divider(color: hairline)),
                          Padding(
                            padding: const EdgeInsets.symmetric(horizontal: 10),
                            child: Text(
                              'or',
                              style: TextStyle(color: muted, fontSize: 11.5),
                            ),
                          ),
                          Expanded(child: Divider(color: hairline)),
                        ],
                      ),
                      const SizedBox(height: 12),
                      Row(
                        children: <Widget>[
                          Expanded(
                            child: OutlinedButton.icon(
                              onPressed: () {},
                              style: OutlinedButton.styleFrom(
                                foregroundColor: fg,
                                side: BorderSide(color: hairline),
                                padding: const EdgeInsets.symmetric(
                                  vertical: 10,
                                ),
                              ),
                              icon: Icon(
                                Icons.folder_open_rounded,
                                size: 15,
                                color: muted,
                              ),
                              label: const Text(
                                'Choose key…',
                                style: TextStyle(fontSize: 12.5),
                              ),
                            ),
                          ),
                          const SizedBox(width: 10),
                          Expanded(
                            child: OutlinedButton.icon(
                              onPressed: () {},
                              style: OutlinedButton.styleFrom(
                                foregroundColor: fg,
                                side: BorderSide(color: hairline),
                                padding: const EdgeInsets.symmetric(
                                  vertical: 10,
                                ),
                              ),
                              icon: Icon(
                                Icons.add_rounded,
                                size: 15,
                                color: muted,
                              ),
                              label: const Text(
                                'Create room',
                                style: TextStyle(fontSize: 12.5),
                              ),
                            ),
                          ),
                        ],
                      ),
                    ],
                  ),
                ),
              ),
            ),
          ),
        ],
      ),
    );
  }
}

/// Centered Desktop modal for Room Info & Diagnostics (opened by clicking the
/// room header in the Sidebar — never navigates away from active terminals).
class DesktopRoomInfoModal extends StatelessWidget {
  const DesktopRoomInfoModal({
    required this.controller,
    super.key,
  });

  final IpadWorkspaceMockController controller;

  @override
  Widget build(BuildContext context) {
    final brightness = controller.brightness;
    final palette = controller.palette;
    final elevated = palette.panelElevatedFor(brightness);
    final panel = palette.panelFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);

    return Positioned.fill(
      child: Stack(
        children: <Widget>[
          GestureDetector(
            key: const Key('room_info_scrim'),
            onTap: controller.closeRoomInfo,
            child: ColoredBox(
              color: Colors.black.withValues(alpha: 0.5),
              child: const SizedBox.expand(),
            ),
          ),
          Center(
            child: Padding(
              padding: const EdgeInsets.all(24),
              child: ConstrainedBox(
                constraints: const BoxConstraints(
                  maxWidth: 640,
                  maxHeight: 540,
                ),
                child: Material(
                  key: const Key('desktop_room_info_modal'),
                  color: elevated,
                  elevation: 20,
                  borderRadius: BorderRadius.circular(TunnRadius.tile),
                  clipBehavior: Clip.antiAlias,
                  child: DecoratedBox(
                    decoration: BoxDecoration(
                      borderRadius: BorderRadius.circular(TunnRadius.tile),
                      border: Border.all(color: palette.borderFor(brightness)),
                    ),
                    child: Column(
                      mainAxisSize: MainAxisSize.min,
                      children: <Widget>[
                        // Header
                        Container(
                          height: 54,
                          padding: const EdgeInsets.symmetric(horizontal: 18),
                          decoration: BoxDecoration(
                            border: Border(
                              bottom: BorderSide(color: hairline),
                            ),
                          ),
                          child: Row(
                            children: <Widget>[
                              const TunnGlyph(size: 22),
                              const SizedBox(width: 10),
                              Text(
                                controller.roomName,
                                style: TextStyle(
                                  color: fg,
                                  fontSize: 15,
                                  fontWeight: FontWeight.w700,
                                ),
                              ),
                              const SizedBox(width: 8),
                              TunnStatusPill(
                                label:
                                    '${controller.onlineNodeCount}/${controller.nodes.length} online',
                                color: palette.success,
                                compact: true,
                              ),
                              const Spacer(),
                              IconButton(
                                key: const Key('room_info_close_button'),
                                tooltip: 'Close',
                                icon: Icon(
                                  Icons.close_rounded,
                                  size: 18,
                                  color: muted,
                                ),
                                onPressed: controller.closeRoomInfo,
                              ),
                            ],
                          ),
                        ),

                        // Body
                        Flexible(
                          child: ListView(
                            padding: const EdgeInsets.all(18),
                            shrinkWrap: true,
                            children: <Widget>[
                              _SectionHeading(
                                label: 'IDENTITY & RELAY',
                                color: muted,
                              ),
                              const SizedBox(height: 8),
                              Container(
                                padding: const EdgeInsets.all(14),
                                decoration: BoxDecoration(
                                  color: panel,
                                  borderRadius: BorderRadius.circular(
                                    TunnRadius.control,
                                  ),
                                  border: Border.all(color: hairline),
                                ),
                                child: Column(
                                  children: <Widget>[
                                    _KeyValueLine(
                                      label: 'SSH Identity',
                                      value: '~/.ssh/id_ed25519 (dev)',
                                      fg: fg,
                                      muted: muted,
                                    ),
                                    const SizedBox(height: 8),
                                    _KeyValueLine(
                                      label: 'Relay Edge',
                                      value: 'tunn.sh:22 · 11ms RTT',
                                      fg: fg,
                                      muted: muted,
                                    ),
                                    const SizedBox(height: 8),
                                    _KeyValueLine(
                                      label: 'NAT Traversal',
                                      value:
                                          'Endpoint-Independent (UDP Direct OK)',
                                      fg: palette.success,
                                      muted: muted,
                                    ),
                                  ],
                                ),
                              ),
                              const SizedBox(height: 18),
                              _SectionHeading(
                                label: 'PER-NODE ROUTE DIAGNOSTICS',
                                color: muted,
                              ),
                              const SizedBox(height: 8),
                              Container(
                                decoration: BoxDecoration(
                                  color: panel,
                                  borderRadius: BorderRadius.circular(
                                    TunnRadius.control,
                                  ),
                                  border: Border.all(color: hairline),
                                ),
                                child: Column(
                                  children: <Widget>[
                                    _DiagRow(
                                      node: 'workstation-a',
                                      platform: 'darwin/arm64',
                                      route: 'Direct LAN · 8ms',
                                      routeColor: palette.success,
                                      fg: fg,
                                      muted: muted,
                                    ),
                                    Divider(height: 1, color: hairline),
                                    _DiagRow(
                                      node: 'build-linux',
                                      platform: 'linux/amd64',
                                      route: 'Peer Relay · 24ms',
                                      routeColor: accent,
                                      fg: fg,
                                      muted: muted,
                                    ),
                                    Divider(height: 1, color: hairline),
                                    _DiagRow(
                                      node: 'gpu-box',
                                      platform: 'linux/amd64',
                                      route: 'Sleeping (Wake on SSH)',
                                      routeColor: palette.warningFor(
                                        brightness,
                                      ),
                                      fg: fg,
                                      muted: muted,
                                    ),
                                  ],
                                ),
                              ),
                              const SizedBox(height: 16),
                              Row(
                                children: <Widget>[
                                  OutlinedButton.icon(
                                    onPressed: () {},
                                    style: OutlinedButton.styleFrom(
                                      foregroundColor: fg,
                                      side: BorderSide(color: hairline),
                                    ),
                                    icon: Icon(
                                      Icons.radar_rounded,
                                      size: 15,
                                      color: muted,
                                    ),
                                    label: const Text(
                                      'Run Netcheck',
                                      style: TextStyle(fontSize: 12.5),
                                    ),
                                  ),
                                  const SizedBox(width: 8),
                                  OutlinedButton.icon(
                                    onPressed: () {},
                                    style: OutlinedButton.styleFrom(
                                      foregroundColor: fg,
                                      side: BorderSide(color: hairline),
                                    ),
                                    icon: Icon(
                                      Icons.article_outlined,
                                      size: 15,
                                      color: muted,
                                    ),
                                    label: const Text(
                                      'Debug Logs',
                                      style: TextStyle(fontSize: 12.5),
                                    ),
                                  ),
                                  const Spacer(),
                                  TextButton(
                                    onPressed: () {
                                      controller.closeRoomInfo();
                                      controller.setOnboardingOpen(true);
                                    },
                                    style: TextButton.styleFrom(
                                      foregroundColor: palette.dangerFor(
                                        brightness,
                                      ),
                                    ),
                                    child: const Text(
                                      'Disconnect',
                                      style: TextStyle(fontSize: 12.5),
                                    ),
                                  ),
                                ],
                              ),
                            ],
                          ),
                        ),
                      ],
                    ),
                  ),
                ),
              ),
            ),
          ),
        ],
      ),
    );
  }
}

class _SectionHeading extends StatelessWidget {
  const _SectionHeading({required this.label, required this.color});

  final String label;
  final Color color;

  @override
  Widget build(BuildContext context) {
    return Text(
      label,
      style: TextStyle(
        color: color,
        fontSize: 10.5,
        fontWeight: FontWeight.w700,
        letterSpacing: 1.0,
      ),
    );
  }
}

class _KeyValueLine extends StatelessWidget {
  const _KeyValueLine({
    required this.label,
    required this.value,
    required this.fg,
    required this.muted,
  });

  final String label;
  final String value;
  final Color fg;
  final Color muted;

  @override
  Widget build(BuildContext context) {
    return Row(
      children: <Widget>[
        Text(label, style: TextStyle(color: muted, fontSize: 12.5)),
        const SizedBox(width: 12),
        Expanded(
          child: Text(
            value,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            textAlign: TextAlign.right,
            style: TextStyle(
              color: fg,
              fontSize: 12.5,
              fontWeight: FontWeight.w600,
              fontFamily: 'IoskeleyMonoTermNerdFontMono',
            ),
          ),
        ),
      ],
    );
  }
}

class _DiagRow extends StatelessWidget {
  const _DiagRow({
    required this.node,
    required this.platform,
    required this.route,
    required this.routeColor,
    required this.fg,
    required this.muted,
  });

  final String node;
  final String platform;
  final String route;
  final Color routeColor;
  final Color fg;
  final Color muted;

  @override
  Widget build(BuildContext context) {
    return Padding(
      padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 10),
      child: Row(
        children: <Widget>[
          Text(
            node,
            style: TextStyle(
              color: fg,
              fontSize: 13,
              fontWeight: FontWeight.w600,
            ),
          ),
          const SizedBox(width: 8),
          Expanded(
            child: Text(
              platform,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: muted,
                fontSize: 11.5,
                fontFamily: 'IoskeleyMonoTermNerdFontMono',
              ),
            ),
          ),
          const SizedBox(width: 12),
          Flexible(
            child: Text(
              route,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              textAlign: TextAlign.right,
              style: TextStyle(
                color: routeColor,
                fontSize: 12,
                fontWeight: FontWeight.w600,
                fontFamily: 'IoskeleyMonoTermNerdFontMono',
              ),
            ),
          ),
        ],
      ),
    );
  }
}

class _WindowDot extends StatelessWidget {
  const _WindowDot(this.color);

  final Color color;

  @override
  Widget build(BuildContext context) {
    return Container(
      width: 11,
      height: 11,
      decoration: BoxDecoration(color: color, shape: BoxShape.circle),
    );
  }
}

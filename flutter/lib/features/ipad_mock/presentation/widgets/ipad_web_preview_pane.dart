import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/ipad_mock/domain/ipad_mock_models.dart';

/// Wide-screen Web Preview surface designed for 50/50 side-by-side split with
/// the terminal or full main-canvas expansion (never squeezed into a narrow
/// 336pt inspector strip).
class IpadWebPreviewPane extends StatelessWidget {
  const IpadWebPreviewPane({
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

    final node = controller.selectedNode;
    final tab = controller.selectedTab;
    final preview = tab?.webPreview;
    final isFull = controller.previewMode == IpadPreviewMode.full;

    return ColoredBox(
      key: const Key('ipad_web_preview_pane'),
      color: canvas,
      child: Column(
        children: <Widget>[
          // Browser toolbar (URL bar + Split/Full toggle + Close)
          Container(
            height: 44,
            padding: const EdgeInsets.symmetric(horizontal: 12),
            decoration: BoxDecoration(
              color: panel,
              border: Border(bottom: BorderSide(color: hairline)),
            ),
            child: Row(
              children: <Widget>[
                Expanded(
                  child: Container(
                    height: 30,
                    padding: const EdgeInsets.symmetric(horizontal: 10),
                    decoration: BoxDecoration(
                      color: elevated,
                      borderRadius: BorderRadius.circular(TunnRadius.well),
                      border: Border.all(color: hairline),
                    ),
                    child: Row(
                      children: <Widget>[
                        Icon(
                          Icons.lock_outline_rounded,
                          size: 13,
                          color: palette.success,
                        ),
                        const SizedBox(width: 6),
                        Expanded(
                          child: Text(
                            preview?.url ?? 'http://localhost:3000',
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: TextStyle(
                              color: fg,
                              fontSize: 12,
                              fontFamily: 'IoskeleyMonoTermNerdFontMono',
                            ),
                          ),
                        ),
                        if (preview != null) ...<Widget>[
                          const SizedBox(width: 8),
                          Container(
                            padding: const EdgeInsets.symmetric(
                              horizontal: 6,
                              vertical: 2,
                            ),
                            decoration: BoxDecoration(
                              color: palette.success.withValues(alpha: 0.14),
                              borderRadius: BorderRadius.circular(999),
                            ),
                            child: Text(
                              '${node.name}:${preview.port}',
                              style: TextStyle(
                                color: palette.success,
                                fontSize: 10.5,
                                fontWeight: FontWeight.w600,
                                fontFamily: 'IoskeleyMonoTermNerdFontMono',
                              ),
                            ),
                          ),
                        ],
                      ],
                    ),
                  ),
                ),
                const SizedBox(width: 8),
                IconButton(
                  tooltip: 'Reload Preview',
                  icon: Icon(Icons.refresh_rounded, size: 17, color: muted),
                  onPressed: () {},
                  style: IconButton.styleFrom(
                    fixedSize: const Size.square(30),
                    minimumSize: const Size.square(30),
                    padding: EdgeInsets.zero,
                    tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  ),
                ),
                IconButton(
                  key: const Key('preview_expand_toggle'),
                  tooltip: isFull
                      ? 'Split 50/50 with Terminal'
                      : 'Expand Preview to Full Main',
                  icon: Icon(
                    isFull
                        ? Icons.close_fullscreen_rounded
                        : Icons.open_in_full_rounded,
                    size: 16,
                    color: isFull ? accent : muted,
                  ),
                  onPressed: controller.toggleWebPreviewExpanded,
                  style: IconButton.styleFrom(
                    fixedSize: const Size.square(30),
                    minimumSize: const Size.square(30),
                    padding: EdgeInsets.zero,
                    tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  ),
                ),
                IconButton(
                  key: const Key('preview_close_button'),
                  tooltip: 'Close Preview',
                  icon: Icon(Icons.close_rounded, size: 17, color: muted),
                  onPressed: controller.closeWebPreview,
                  style: IconButton.styleFrom(
                    fixedSize: const Size.square(30),
                    minimumSize: const Size.square(30),
                    padding: EdgeInsets.zero,
                    tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  ),
                ),
              ],
            ),
          ),

          // Wide desktop web preview viewport
          Expanded(
            child: preview == null
                ? Center(
                    child: Padding(
                      padding: const EdgeInsets.all(24),
                      child: Column(
                        mainAxisSize: MainAxisSize.min,
                        children: <Widget>[
                          Icon(Icons.public_off_rounded, size: 32, color: muted),
                          const SizedBox(height: 10),
                          Text(
                            'No loopback web server detected on this tab',
                            textAlign: TextAlign.center,
                            style: TextStyle(color: muted, fontSize: 13),
                          ),
                        ],
                      ),
                    ),
                  )
                : _WideDashboardMockSurface(
                    node: node,
                    preview: preview,
                    palette: palette,
                    brightness: brightness,
                  ),
          ),
        ],
      ),
    );
  }
}

class _WideDashboardMockSurface extends StatelessWidget {
  const _WideDashboardMockSurface({
    required this.node,
    required this.preview,
    required this.palette,
    required this.brightness,
  });

  final MockIpadNode node;
  final MockWebPreview preview;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final panel = palette.panelFor(brightness);
    final elevated = palette.panelElevatedFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final subtle = palette.subtleForegroundFor(brightness);
    final accent = palette.accentFor(brightness);

    return LayoutBuilder(
      builder: (context, constraints) {
        final isWideCanvas = constraints.maxWidth >= 520;
        final isExtraWide = constraints.maxWidth >= 820;

        return ListView(
          padding: EdgeInsets.symmetric(
            horizontal: isExtraWide ? 32 : 20,
            vertical: 20,
          ),
          children: <Widget>[
            // Mock web app top navigation bar
            Row(
              children: <Widget>[
                const TunnGlyph(size: 22),
                const SizedBox(width: 10),
                Expanded(
                  child: Text(
                    preview.title,
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: TextStyle(
                      color: fg,
                      fontSize: 16,
                      fontWeight: FontWeight.w700,
                      letterSpacing: -0.2,
                    ),
                  ),
                ),
                TunnStatusPill(
                  label: preview.statusBadge,
                  color: palette.success,
                  compact: true,
                ),
              ],
            ),
            const SizedBox(height: 6),
            Text(
              'Loopback preview forwarded from ${node.name}:${preview.port} · Hot Module Reload active',
              style: TextStyle(color: muted, fontSize: 12),
            ),
            const SizedBox(height: 18),

            // Responsive KPI grid (3 columns on wide canvas, stacked if tight)
            if (isWideCanvas)
              Row(
                children: <Widget>[
                  for (var i = 0; i < preview.previewRows.length; i++) ...<Widget>[
                    Expanded(
                      child: _MetricCard(
                        row: preview.previewRows[i],
                        panel: elevated,
                        hairline: hairline,
                        fg: fg,
                        muted: muted,
                        success: palette.success,
                      ),
                    ),
                    if (i < preview.previewRows.length - 1) const SizedBox(width: 12),
                  ],
                ],
              )
            else
              Column(
                children: <Widget>[
                  for (final row in preview.previewRows) ...<Widget>[
                    _MetricCard(
                      row: row,
                      panel: elevated,
                      hairline: hairline,
                      fg: fg,
                      muted: muted,
                      success: palette.success,
                    ),
                    const SizedBox(height: 10),
                  ],
                ],
              ),

            const SizedBox(height: 18),

            // Simulated live HTTP request / route table (shows off wide layout)
            Container(
              decoration: BoxDecoration(
                color: panel,
                borderRadius: BorderRadius.circular(TunnRadius.control),
                border: Border.all(color: hairline),
              ),
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: <Widget>[
                  Padding(
                    padding: const EdgeInsets.fromLTRB(14, 12, 14, 10),
                    child: Row(
                      children: <Widget>[
                        Text(
                          'RECENT REQUESTS',
                          style: TextStyle(
                            color: muted,
                            fontSize: 10.5,
                            fontWeight: FontWeight.w700,
                            letterSpacing: 1.0,
                          ),
                        ),
                        const Spacer(),
                        Text(
                          'GET /api/v1/workspaces',
                          style: TextStyle(
                            color: subtle,
                            fontSize: 11,
                            fontFamily: 'IoskeleyMonoTermNerdFontMono',
                          ),
                        ),
                      ],
                    ),
                  ),
                  Divider(height: 1, color: hairline),
                  _RequestLogRow(
                    method: 'GET',
                    path: '/dashboard',
                    status: '200',
                    latency: '14ms',
                    methodColor: accent,
                    statusColor: palette.success,
                    fg: fg,
                    muted: muted,
                  ),
                  Divider(height: 1, color: hairline),
                  _RequestLogRow(
                    method: 'GET',
                    path: '/api/v1/layout-prefs',
                    status: '200',
                    latency: '9ms',
                    methodColor: accent,
                    statusColor: palette.success,
                    fg: fg,
                    muted: muted,
                  ),
                  Divider(height: 1, color: hairline),
                  _RequestLogRow(
                    method: 'POST',
                    path: '/api/v1/migrations/check',
                    status: '202',
                    latency: '42ms',
                    methodColor: palette.warningFor(brightness),
                    statusColor: palette.success,
                    fg: fg,
                    muted: muted,
                  ),
                  Divider(height: 1, color: hairline),
                  _RequestLogRow(
                    method: 'WS',
                    path: '/_vite/hmr',
                    status: '101',
                    latency: 'live',
                    methodColor: palette.accentSecondary,
                    statusColor: palette.success,
                    fg: fg,
                    muted: muted,
                  ),
                ],
              ),
            ),
          ],
        );
      },
    );
  }
}

class _MetricCard extends StatelessWidget {
  const _MetricCard({
    required this.row,
    required this.panel,
    required this.hairline,
    required this.fg,
    required this.muted,
    required this.success,
  });

  final MockPreviewRow row;
  final Color panel;
  final Color hairline;
  final Color fg;
  final Color muted;
  final Color success;

  @override
  Widget build(BuildContext context) {
    return Container(
      padding: const EdgeInsets.all(14),
      decoration: BoxDecoration(
        color: panel,
        borderRadius: BorderRadius.circular(TunnRadius.control),
        border: Border.all(color: hairline),
      ),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: <Widget>[
          Row(
            children: <Widget>[
              Expanded(
                child: Text(
                  row.label,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(
                    color: muted,
                    fontSize: 11.5,
                    fontWeight: FontWeight.w500,
                  ),
                ),
              ),
              if (row.badge != null)
                TunnStatusPill(
                  label: row.badge!,
                  color: success,
                  compact: true,
                ),
            ],
          ),
          const SizedBox(height: 8),
          Text(
            row.value,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: TextStyle(
              color: fg,
              fontSize: 13.5,
              fontWeight: FontWeight.w600,
            ),
          ),
        ],
      ),
    );
  }
}

class _RequestLogRow extends StatelessWidget {
  const _RequestLogRow({
    required this.method,
    required this.path,
    required this.status,
    required this.latency,
    required this.methodColor,
    required this.statusColor,
    required this.fg,
    required this.muted,
  });

  final String method;
  final String path;
  final String status;
  final String latency;
  final Color methodColor;
  final Color statusColor;
  final Color fg;
  final Color muted;

  @override
  Widget build(BuildContext context) {
    return Padding(
      padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 10),
      child: Row(
        children: <Widget>[
          SizedBox(
            width: 44,
            child: Text(
              method,
              style: TextStyle(
                color: methodColor,
                fontSize: 11.5,
                fontWeight: FontWeight.w700,
                fontFamily: 'IoskeleyMonoTermNerdFontMono',
              ),
            ),
          ),
          Expanded(
            child: Text(
              path,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: fg,
                fontSize: 12,
                fontFamily: 'IoskeleyMonoTermNerdFontMono',
              ),
            ),
          ),
          const SizedBox(width: 10),
          Text(
            status,
            style: TextStyle(
              color: statusColor,
              fontSize: 11.5,
              fontWeight: FontWeight.w600,
              fontFamily: 'IoskeleyMonoTermNerdFontMono',
            ),
          ),
          const SizedBox(width: 12),
          SizedBox(
            width: 40,
            child: Text(
              latency,
              textAlign: TextAlign.right,
              style: TextStyle(
                color: muted,
                fontSize: 11.5,
                fontFamily: 'IoskeleyMonoTermNerdFontMono',
                fontFeatures: const <FontFeature>[FontFeature.tabularFigures()],
              ),
            ),
          ),
        ],
      ),
    );
  }
}

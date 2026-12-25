import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// Simulated iPadOS on-screen soft keyboard for the UI mock.
///
/// Matches realistic iPadOS touch-keyboard proportions (~284pt in landscape,
/// ~264pt in portrait) and spans the full window width at the bottom of the
/// workspace so reviewers can inspect how the sidebar, terminal, approval bar,
/// compose field, and key accessory bar adapt when the soft keyboard is up.
class IpadMockSoftKeyboard extends StatelessWidget {
  const IpadMockSoftKeyboard({
    required this.palette,
    required this.brightness,
    required this.onDismiss,
    this.onKeyTap,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onDismiss;
  final ValueChanged<String>? onKeyTap;

  static const List<String> _row1 = <String>[
    'Q',
    'W',
    'E',
    'R',
    'T',
    'Y',
    'U',
    'I',
    'O',
    'P',
  ];

  static const List<String> _row2 = <String>[
    'A',
    'S',
    'D',
    'F',
    'G',
    'H',
    'J',
    'K',
    'L',
  ];

  static const List<String> _row3 = <String>[
    'Z',
    'X',
    'C',
    'V',
    'B',
    'N',
    'M',
    ',',
    '.',
  ];

  @override
  Widget build(BuildContext context) {
    final isDark = brightness == Brightness.dark;
    final surface = Color.alphaBlend(
      (isDark ? Colors.black : Colors.black).withValues(
        alpha: isDark ? 0.28 : 0.05,
      ),
      palette.panelFor(brightness),
    );
    final hairline = palette.hairlineFor(brightness);
    final keyBg = palette.keyBackgroundFor(brightness);
    final specialKeyBg = palette.panelFor(brightness);
    final keyBorder = palette.keyEdgeFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);

    return LayoutBuilder(
      builder: (context, constraints) {
        final isLandscape = constraints.maxWidth >= 960;
        final keyHeight = isLandscape ? 50.0 : 46.0;
        final gap = isLandscape ? 8.0 : 6.0;

        Widget charKey(String label, {int flex = 10}) {
          return Expanded(
            flex: flex,
            child: _SoftKeyCap(
              height: keyHeight,
              background: keyBg,
              border: keyBorder,
              onTap: onKeyTap == null ? null : () => onKeyTap!(label),
              child: Text(
                label,
                style: TextStyle(
                  color: fg,
                  fontSize: isLandscape ? 16 : 15,
                  fontWeight: FontWeight.w500,
                ),
              ),
            ),
          );
        }

        Widget specialKey({
          Key? key,
          required Widget child,
          required int flex,
          VoidCallback? onTap,
        }) {
          return Expanded(
            flex: flex,
            child: _SoftKeyCap(
              key: key,
              height: keyHeight,
              background: specialKeyBg,
              border: keyBorder,
              onTap: onTap,
              child: child,
            ),
          );
        }

        return Container(
          key: const Key('ipad_mock_soft_keyboard'),
          width: double.infinity,
          padding: EdgeInsets.fromLTRB(
            isLandscape ? 14 : 10,
            10,
            isLandscape ? 14 : 10,
            14,
          ),
          decoration: BoxDecoration(
            color: surface,
            border: Border(top: BorderSide(color: hairline)),
          ),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: <Widget>[
              // Row 1: Q..P + Backspace
              Row(
                children: <Widget>[
                  for (final label in _row1) ...<Widget>[
                    charKey(label),
                    SizedBox(width: gap),
                  ],
                  specialKey(
                    flex: 14,
                    onTap: onKeyTap == null ? null : () => onKeyTap!('⌫'),
                    child: Icon(
                      Icons.backspace_outlined,
                      size: 18,
                      color: muted,
                    ),
                  ),
                ],
              ),
              SizedBox(height: gap),

              // Row 2: indent + A..L + return
              Row(
                children: <Widget>[
                  const Spacer(flex: 4),
                  for (final label in _row2) ...<Widget>[
                    charKey(label),
                    SizedBox(width: gap),
                  ],
                  specialKey(
                    flex: 18,
                    onTap: onKeyTap == null ? null : () => onKeyTap!('return'),
                    child: Text(
                      'return',
                      style: TextStyle(
                        color: muted,
                        fontSize: 13,
                        fontWeight: FontWeight.w600,
                      ),
                    ),
                  ),
                ],
              ),
              SizedBox(height: gap),

              // Row 3: Shift + Z..M , . + Shift
              Row(
                children: <Widget>[
                  specialKey(
                    flex: 13,
                    child: Icon(
                      Icons.keyboard_capslock_rounded,
                      size: 18,
                      color: muted,
                    ),
                  ),
                  SizedBox(width: gap),
                  for (final label in _row3) ...<Widget>[
                    charKey(label),
                    SizedBox(width: gap),
                  ],
                  specialKey(
                    flex: 13,
                    child: Icon(
                      Icons.keyboard_capslock_rounded,
                      size: 18,
                      color: muted,
                    ),
                  ),
                ],
              ),
              SizedBox(height: gap),

              // Row 4: .?123 + globe + space + .?123 + dismiss keyboard
              Row(
                children: <Widget>[
                  specialKey(
                    flex: 13,
                    child: Text(
                      '.?123',
                      style: TextStyle(
                        color: muted,
                        fontSize: 13,
                        fontWeight: FontWeight.w600,
                      ),
                    ),
                  ),
                  SizedBox(width: gap),
                  specialKey(
                    flex: 10,
                    child: Icon(Icons.language_rounded, size: 18, color: muted),
                  ),
                  SizedBox(width: gap),
                  Expanded(
                    flex: 58,
                    child: _SoftKeyCap(
                      height: keyHeight,
                      background: keyBg,
                      border: keyBorder,
                      onTap: onKeyTap == null ? null : () => onKeyTap!(' '),
                      child: Text(
                        'space',
                        style: TextStyle(
                          color: muted,
                          fontSize: 12.5,
                          fontWeight: FontWeight.w500,
                        ),
                      ),
                    ),
                  ),
                  SizedBox(width: gap),
                  specialKey(
                    flex: 13,
                    child: Text(
                      '.?123',
                      style: TextStyle(
                        color: muted,
                        fontSize: 13,
                        fontWeight: FontWeight.w600,
                      ),
                    ),
                  ),
                  SizedBox(width: gap),
                  specialKey(
                    key: const Key('soft_keyboard_dismiss_key'),
                    flex: 12,
                    onTap: onDismiss,
                    child: Icon(
                      Icons.keyboard_hide_rounded,
                      size: 19,
                      color: fg,
                    ),
                  ),
                ],
              ),
            ],
          ),
        );
      },
    );
  }
}

class _SoftKeyCap extends StatelessWidget {
  const _SoftKeyCap({
    required this.height,
    required this.background,
    required this.border,
    required this.child,
    this.onTap,
    super.key,
  });

  final double height;
  final Color background;
  final Color border;
  final Widget child;
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    return Material(
      color: background,
      borderRadius: BorderRadius.circular(7),
      child: InkWell(
        borderRadius: BorderRadius.circular(7),
        onTap: onTap,
        child: Container(
          height: height,
          alignment: Alignment.center,
          decoration: BoxDecoration(
            borderRadius: BorderRadius.circular(7),
            border: Border.all(color: border),
          ),
          child: child,
        ),
      ),
    );
  }
}

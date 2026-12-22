import 'package:flutter/material.dart';

/// Shared unread-count pill used by the sidebar Inbox row and the compact
/// workspace toolbar Inbox button.
class InboxUnreadPill extends StatelessWidget {
  const InboxUnreadPill({
    required this.count,
    required this.color,
    super.key,
  });

  final int count;
  final Color color;

  String get _label => count > 99 ? '99+' : '$count';

  @override
  Widget build(BuildContext context) {
    return Container(
      height: 17,
      constraints: const BoxConstraints(minWidth: 17),
      padding: const EdgeInsets.symmetric(horizontal: 5),
      alignment: Alignment.center,
      decoration: BoxDecoration(
        color: color,
        borderRadius: BorderRadius.circular(8.5),
      ),
      child: Text(
        _label,
        textAlign: TextAlign.center,
        style: const TextStyle(
          color: Colors.white,
          fontSize: 10,
          fontWeight: FontWeight.w700,
          height: 1.1,
          fontFeatures: [FontFeature.tabularFigures()],
        ),
      ),
    );
  }
}

import 'package:flutter/material.dart';
import 'package:tunn_app/features/browser/presentation/browser_proxy_state.dart';
import 'package:tunn_app/features/browser/presentation/widgets/network_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

export 'package:tunn_app/features/browser/presentation/widgets/network_sheet.dart';

/// Alias preserving backwards compatibility for callers and tests referencing
/// [BrowserExitSheet] after it was elevated to the shared [NetworkSheet].
typedef BrowserExitSheet = NetworkSheet;

/// Forwards to [showNetworkSheet] on the root navigator.
Future<BrowserExitSelection?> showBrowserExitSheet(
  BuildContext context, {
  required List<RoomNode> nodes,
  required String? selectedNodeName,
  required BrowserExitStatus status,
  String exitRoute = '',
  ValueChanged<String>? onExitRouteChanged,
  bool vpnModeEnabled = false,
  bool vpnProfileInstalled = false,
  bool vpnPermissionDenied = false,
  bool vpnBusy = false,
  Future<String?> Function(bool enabled)? onToggleVpnMode,
  ValueChanged<bool>? onVpnModeChanged,
  Map<String, bool> rewriteHostOrigins = const <String, bool>{},
  void Function(String origin, bool enabled)? onToggleRewriteHostOrigin,
  Listenable? refreshListenable,
  List<RoomNode> Function()? readNodes,
  String? Function()? readSelectedNodeName,
  BrowserExitStatus Function()? readStatus,
  String Function()? readExitRoute,
  bool Function()? readVpnModeEnabled,
  bool Function()? readVpnProfileInstalled,
  bool Function()? readVpnPermissionDenied,
  bool Function()? readVpnBusy,
  Map<String, bool> Function()? readRewriteHostOrigins,
}) => showNetworkSheet(
  context,
  nodes: nodes,
  selectedNodeName: selectedNodeName,
  status: status,
  exitRoute: exitRoute,
  onExitRouteChanged: onExitRouteChanged,
  vpnModeEnabled: vpnModeEnabled,
  vpnProfileInstalled: vpnProfileInstalled,
  vpnPermissionDenied: vpnPermissionDenied,
  vpnBusy: vpnBusy,
  onToggleVpnMode: onToggleVpnMode,
  onVpnModeChanged: onVpnModeChanged,
  rewriteHostOrigins: rewriteHostOrigins,
  onToggleRewriteHostOrigin: onToggleRewriteHostOrigin,
  refreshListenable: refreshListenable,
  readNodes: readNodes,
  readSelectedNodeName: readSelectedNodeName,
  readStatus: readStatus,
  readExitRoute: readExitRoute,
  readVpnModeEnabled: readVpnModeEnabled,
  readVpnProfileInstalled: readVpnProfileInstalled,
  readVpnPermissionDenied: readVpnPermissionDenied,
  readVpnBusy: readVpnBusy,
  readRewriteHostOrigins: readRewriteHostOrigins,
);

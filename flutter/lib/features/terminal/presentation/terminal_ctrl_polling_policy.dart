import 'package:flutter/foundation.dart';

/// Centralizes all `tunn.ctrl:0` polling & cadence timings for a terminal
/// session.
@immutable
class TerminalCtrlPollingPolicy {
  const TerminalCtrlPollingPolicy({
    this.focusedInterval = const Duration(milliseconds: 1500),
    this.focusedBlockedInterval = const Duration(seconds: 1),
    this.unfocusedInterval = const Duration(seconds: 8),
    this.cpuWarmupDelay = const Duration(milliseconds: 1200),
    this.gitBranchRefreshInterval = const Duration(seconds: 9),
    this.blockedReplyPollDelays = const [
      Duration(milliseconds: 250),
      Duration(milliseconds: 750),
    ],
  });

  /// Convenience constructor for tests that want a single uniform periodic
  /// interval (e.g. `Duration(hours: 1)` to disable background ticks).
  const TerminalCtrlPollingPolicy.fixed(
    Duration interval, {
    this.cpuWarmupDelay = const Duration(milliseconds: 1200),
    this.gitBranchRefreshInterval = const Duration(seconds: 9),
    this.blockedReplyPollDelays = const [
      Duration(milliseconds: 250),
      Duration(milliseconds: 750),
    ],
  }) : focusedInterval = interval,
       focusedBlockedInterval = interval,
       unfocusedInterval = interval;

  final Duration focusedInterval;
  final Duration focusedBlockedInterval;
  final Duration unfocusedInterval;
  final Duration cpuWarmupDelay;
  final Duration gitBranchRefreshInterval;
  final List<Duration> blockedReplyPollDelays;

  Duration intervalFor({
    required bool isFocused,
    required bool isActiveTabBlocked,
  }) {
    if (!isFocused) return unfocusedInterval;
    return isActiveTabBlocked ? focusedBlockedInterval : focusedInterval;
  }
}

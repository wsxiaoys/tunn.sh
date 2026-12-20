import Foundation

#if canImport(ActivityKit) && os(iOS)
import ActivityKit
#endif

/// Semantic urgency level for the Option A — Minimalist Numeric Pulse surface.
public enum TunnLiveActivityUrgency: String, Equatable, Sendable {
  case working
  case blocked
  case error
  case done
}

/// Pure Swift value type representing desensitized room-level agent counts.
/// Carries ONLY non-negative aggregate counts — never node names, paths,
/// commands, prompts, or terminal snippets.
public struct TunnLiveActivityCounts: Codable, Hashable, Sendable {
  public var working: Int
  public var blocked: Int
  public var error: Int
  public var done: Int

  public init(working: Int = 0, blocked: Int = 0, error: Int = 0, done: Int = 0) {
    self.working = max(0, working)
    self.blocked = max(0, blocked)
    self.error = max(0, error)
    self.done = max(0, done)
  }

  public var isActive: Bool {
    working + blocked + error > 0
  }
}

/// Pure Swift formatting output shared across the WidgetExtension and unit tests.
public struct TunnLiveActivityDisplay: Equatable, Sendable {
  public let urgency: TunnLiveActivityUrgency
  public let headline: String
  public let subtitle: String
  public let pillLabel: String?
  public let compactText: String
  public let minimalText: String

  /// Short semantic title for the Expanded Dynamic Island center region so
  /// counts shown in the bottom metric row are not duplicated.
  public var expandedTitle: String {
    switch urgency {
    case .error:
      return "Attention required"
    case .blocked:
      return "Input needed"
    case .working:
      return "Agents running"
    case .done:
      return "All done"
    }
  }

  public static func from(_ counts: TunnLiveActivityCounts) -> TunnLiveActivityDisplay {
    from(
      working: counts.working,
      blocked: counts.blocked,
      error: counts.error,
      done: counts.done
    )
  }

  public static func from(
    working rawWorking: Int,
    blocked rawBlocked: Int,
    error rawError: Int,
    done rawDone: Int
  ) -> TunnLiveActivityDisplay {
    let working = max(0, rawWorking)
    let blocked = max(0, rawBlocked)
    let error = max(0, rawError)
    let done = max(0, rawDone)

    if working == 0 && blocked == 0 && error == 0 {
      return TunnLiveActivityDisplay(
        urgency: .done,
        headline: "All done",
        subtitle: "No active agents",
        pillLabel: nil,
        compactText: "✓",
        minimalText: "✓"
      )
    }

    var parts: [String] = []
    if blocked > 0 { parts.append("\(blocked) blocked") }
    if error > 0 { parts.append("\(error) error") }
    if done > 0 { parts.append("\(done) done") }
    if working > 0 { parts.append("\(working) working") }
    let headline = parts.joined(separator: "  ")

    if error > 0 {
      return TunnLiveActivityDisplay(
        urgency: .error,
        headline: headline,
        subtitle: "Attention required, tap for Inbox",
        pillLabel: "Error",
        compactText: "\(error)×",
        minimalText: "!"
      )
    }

    if blocked > 0 {
      return TunnLiveActivityDisplay(
        urgency: .blocked,
        headline: headline,
        subtitle: "Input needed, tap for Inbox",
        pillLabel: "Blocked",
        compactText: "\(blocked)",
        minimalText: "\(blocked)"
      )
    }

    return TunnLiveActivityDisplay(
      urgency: .working,
      headline: headline,
      subtitle: "Agents running, tap for Inbox",
      pillLabel: nil,
      compactText: "\(working)",
      minimalText: "\(working)"
    )
  }
}

/// Pure Swift helper for calculating the remaining "All done" linger delay on
/// an active iOS Live Activity before dismissing it immediately.
public enum TunnLiveActivityLinger {
  public static let defaultInterval: TimeInterval = 90

  /// Returns the remaining linger delay in seconds, or `nil` when the activity
  /// is already stale or past its `staleDate` and should be dismissed immediately.
  public static func remainingDelay(
    staleDate: Date?,
    now: Date = Date(),
    isStale: Bool,
    maxInterval: TimeInterval = defaultInterval
  ) -> TimeInterval? {
    if isStale {
      return nil
    }
    let cappedMax = max(0, maxInterval)
    guard let staleDate = staleDate else {
      return cappedMax
    }
    let remaining = staleDate.timeIntervalSince(now)
    if remaining <= 0 {
      return nil
    }
    return min(cappedMax, remaining)
  }
}

/// Pure Swift mirror of ActivityKit's `ActivityState` so deduplication and
/// leftover cleanup decisions can be unit-tested without live ActivityKit handles.
public enum TunnLiveActivityLifecycleState: Equatable, Sendable {
  case active
  case stale
  case ended
  case dismissed

  public var isLive: Bool {
    self == .active || self == .stale
  }

  public var needsDismissal: Bool {
    self != .dismissed
  }
}

/// Pure Swift snapshot of a tracked Live Activity for deduplication planning.
public struct TunnLiveActivitySnapshot: Equatable, Sendable {
  public let id: String
  public let state: TunnLiveActivityLifecycleState
  public let isContentActive: Bool

  public init(
    id: String,
    state: TunnLiveActivityLifecycleState,
    isContentActive: Bool
  ) {
    self.id = id
    self.state = state
    self.isContentActive = isContentActive
  }
}

/// Output of deduplication planning: the single live primary activity to keep
/// (if any) and every non-dismissed activity ID that must be ended immediately
/// (both duplicate live activities and `.ended` leftovers).
public struct TunnLiveActivityDedupPlan: Equatable, Sendable {
  public let primaryID: String?
  public let dismissIDs: [String]

  public init(primaryID: String?, dismissIDs: [String]) {
    self.primaryID = primaryID
    self.dismissIDs = dismissIDs
  }
}

/// Pure Swift candidate descriptor and primary-activity selector used to
/// prefer live `.active` activities over `.stale` ones during deduplication.
public struct TunnLiveActivityCandidate: Equatable, Sendable {
  public let id: String
  public let isStale: Bool
  public let isContentActive: Bool

  public init(id: String, isStale: Bool, isContentActive: Bool) {
    self.id = id
    self.isStale = isStale
    self.isContentActive = isContentActive
  }

  /// Priority rank: active state with active content (2) > active state
  /// lingering/done (1) > stale state (0).
  public var rank: Int {
    if isStale {
      return 0
    }
    return isContentActive ? 2 : 1
  }
}

public enum TunnLiveActivitySelection {
  /// Picks the primary activity ID from `candidates` (ordered oldest to newest):
  /// keeps `preferredID` if it exists in `candidates` and has the highest rank
  /// present; otherwise selects the last candidate with the highest rank.
  public static func selectPrimaryID(
    from candidates: [TunnLiveActivityCandidate],
    preferredID: String?
  ) -> String? {
    guard let bestRank = candidates.map({ $0.rank }).max() else {
      return nil
    }
    let topCandidates = candidates.filter { $0.rank == bestRank }
    if let preferredID = preferredID,
       topCandidates.contains(where: { $0.id == preferredID }) {
      return preferredID
    }
    return topCandidates.last?.id
  }

  /// Plans deduplication across all tracked activities (including `.ended`
  /// leftovers that stay pinned on the Lock Screen for up to 4 hours).
  ///
  /// - Picks `primaryID` only from live (`.active` or `.stale`) snapshots.
  /// - Includes every other non-`.dismissed` snapshot (duplicate live activities
  ///   AND any `.ended` leftovers, even when `primaryID == nil`) in `dismissIDs`.
  public static func planDeduplication(
    from snapshots: [TunnLiveActivitySnapshot],
    preferredID: String?
  ) -> TunnLiveActivityDedupPlan {
    let liveCandidates = snapshots.compactMap { snapshot -> TunnLiveActivityCandidate? in
      guard snapshot.state.isLive else { return nil }
      return TunnLiveActivityCandidate(
        id: snapshot.id,
        isStale: snapshot.state == .stale,
        isContentActive: snapshot.isContentActive
      )
    }
    let primaryID = selectPrimaryID(from: liveCandidates, preferredID: preferredID)
    let dismissIDs = snapshots.compactMap { snapshot -> String? in
      guard snapshot.state.needsDismissal else { return nil }
      if let primaryID = primaryID, snapshot.id == primaryID {
        return nil
      }
      return snapshot.id
    }
    return TunnLiveActivityDedupPlan(primaryID: primaryID, dismissIDs: dismissIDs)
  }

  /// Returns true when startup should enqueue deduplication: either multiple
  /// live activities exist or any `.ended` leftover is still present.
  public static func needsStartupCleanup(
    _ snapshots: [TunnLiveActivitySnapshot]
  ) -> Bool {
    let liveCount = snapshots.filter { $0.state.isLive }.count
    if liveCount > 1 {
      return true
    }
    return snapshots.contains { $0.state == .ended }
  }
}

#if canImport(ActivityKit) && os(iOS)
/// ActivityKit attributes for tunn.sh room-level coding-agent counts.
///
/// Intentionally carries ZERO static PII fields (no room ID, node name,
/// path, command, or terminal text) because APNs `liveactivity` payloads are
/// not end-to-end encrypted.
@available(iOS 16.2, *)
public struct TunnAgentsAttributes: ActivityAttributes {
  public struct ContentState: Codable, Hashable, Sendable {
    public var working: Int
    public var blocked: Int
    public var error: Int
    public var done: Int

    public init(working: Int = 0, blocked: Int = 0, error: Int = 0, done: Int = 0) {
      self.working = max(0, working)
      self.blocked = max(0, blocked)
      self.error = max(0, error)
      self.done = max(0, done)
    }

    public var isActive: Bool {
      working + blocked + error > 0
    }

    public var display: TunnLiveActivityDisplay {
      TunnLiveActivityDisplay.from(
        working: working,
        blocked: blocked,
        error: error,
        done: done
      )
    }
  }

  public init() {}
}
#endif

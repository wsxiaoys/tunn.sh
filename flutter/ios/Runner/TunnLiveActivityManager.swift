import Foundation

#if canImport(ActivityKit)
import ActivityKit
#endif

/// Manages the iOS ActivityKit lifecycle (`TunnAgentsAttributes`), push-to-start
/// and per-activity update token observation, foreground sync, and clean
/// dismissal.
final class TunnLiveActivityManager {
  /// Called whenever ActivityKit produces a token update:
  /// - `kind == "start"`: iOS 17.2+ push-to-start token (lowercase hex)
  /// - `kind == "update"`: active Live Activity push token (lowercase hex)
  /// - `kind == "clear_update"`: active Live Activity ended/dismissed (`token == nil`)
  var onTokenEvent: ((_ kind: String, _ token: String?) -> Void)?

  private let lock = NSLock()
  private var enabled = false
  private var observing = false
  private var cachedStartToken: String?
  private var cachedUpdateToken: String?
  private var observedActivityIDs: Set<String> = []
  private var observerTasks: [Task<Void, Never>] = []

  var isSupported: Bool {
    #if canImport(ActivityKit)
    if #available(iOS 16.2, *) {
      return true
    }
    #endif
    return false
  }

  func startObserving() {
    lock.lock()
    if observing {
      lock.unlock()
      return
    }
    observing = true
    lock.unlock()

    #if canImport(ActivityKit)
    if #available(iOS 17.2, *) {
      let startTokenTask = Task { [weak self] in
        for await tokenData in Activity<TunnAgentsAttributes>.pushToStartTokenUpdates {
          let hex = Self.hexString(from: tokenData)
          guard !hex.isEmpty else { continue }
          self?.recordStartToken(hex)
        }
      }
      appendTask(startTokenTask)
    }

    if #available(iOS 16.2, *) {
      // Attach observers to any activities already running across app relaunch
      // (for example, started in the background via push-to-start).
      for activity in Activity<TunnAgentsAttributes>.activities {
        observeActivity(activity)
      }

      let updatesTask = Task { [weak self] in
        for await activity in Activity<TunnAgentsAttributes>.activityUpdates {
          self?.observeActivity(activity)
        }
      }
      appendTask(updatesTask)
    }
    #endif
  }

  func setEnabled(_ isEnabled: Bool) {
    var replayStart: String?
    var replayUpdate: String?

    lock.lock()
    enabled = isEnabled
    if isEnabled {
      replayStart = cachedStartToken
      replayUpdate = cachedUpdateToken
    }
    lock.unlock()

    startObserving()

    if isEnabled {
      if let start = replayStart {
        onTokenEvent?("start", start)
      }
      if let update = replayUpdate {
        onTokenEvent?("update", update)
      }
    } else {
      end(dismissImmediately: true)
    }
  }

  func sync(working: Int, blocked: Int, error: Int, done: Int) {
    #if canImport(ActivityKit)
    guard #available(iOS 16.2, *) else { return }
    let state = TunnAgentsAttributes.ContentState(
      working: working,
      blocked: blocked,
      error: error,
      done: done
    )
    let isEnabled = withLock { enabled }
    guard isEnabled else { return }

    if !state.isActive {
      end(dismissImmediately: false)
      return
    }

    Task { [weak self] in
      guard let self = self else { return }
      let staleDate = Date().addingTimeInterval(15 * 60)
      let content = ActivityContent(state: state, staleDate: staleDate)
      let activeList = Activity<TunnAgentsAttributes>.activities.filter {
        $0.activityState == .active || $0.activityState == .stale
      }

      if let primary = activeList.last {
        // Keep at most one active Live Activity by ending any older duplicates.
        if activeList.count > 1 {
          for duplicate in activeList.dropLast() {
            await duplicate.end(nil, dismissalPolicy: .immediate)
          }
        }
        await primary.update(content)
        self.observeActivity(primary)
        return
      }

      guard ActivityAuthorizationInfo().areActivitiesEnabled else {
        return
      }
      do {
        let created = try Activity.request(
          attributes: TunnAgentsAttributes(),
          content: content,
          pushType: .token
        )
        self.observeActivity(created)
      } catch {
        // Non-fatal: foreground activity creation can fail if Live Activities
        // are disabled or the app just moved to the background.
      }
    }
    #endif
  }

  func end(dismissImmediately: Bool) {
    #if canImport(ActivityKit)
    guard #available(iOS 16.2, *) else { return }
    Task { [weak self] in
      let activities = Activity<TunnAgentsAttributes>.activities
      let hadActive = !activities.isEmpty
      let finalContent = ActivityContent(
        state: TunnAgentsAttributes.ContentState(working: 0, blocked: 0, error: 0, done: 1),
        staleDate: nil
      )
      for activity in activities {
        if dismissImmediately {
          await activity.end(nil, dismissalPolicy: .immediate)
        } else {
          await activity.end(
            finalContent,
            dismissalPolicy: .after(Date().addingTimeInterval(90))
          )
        }
      }
      if hadActive {
        self?.clearUpdateTokenAndNotify()
      }
    }
    #endif
  }

  #if canImport(ActivityKit)
  @available(iOS 16.2, *)
  private func observeActivity(_ activity: Activity<TunnAgentsAttributes>) {
    let shouldObserve: Bool = withLock {
      if observedActivityIDs.contains(activity.id) {
        return false
      }
      observedActivityIDs.insert(activity.id)
      return true
    }
    guard shouldObserve else { return }

    if let existingToken = activity.pushToken {
      let hex = Self.hexString(from: existingToken)
      if !hex.isEmpty {
        recordUpdateToken(hex)
      }
    }

    let tokenTask = Task { [weak self] in
      for await tokenData in activity.pushTokenUpdates {
        let hex = Self.hexString(from: tokenData)
        guard !hex.isEmpty else { continue }
        self?.recordUpdateToken(hex)
      }
    }
    appendTask(tokenTask)

    let stateTask = Task { [weak self] in
      for await state in activity.activityStateUpdates {
        if state == .dismissed || state == .ended {
          self?.handleActivityEnded(id: activity.id)
          break
        }
      }
    }
    appendTask(stateTask)
  }

  @available(iOS 16.2, *)
  private func handleActivityEnded(id: String) {
    withLock {
      observedActivityIDs.remove(id)
    }
    let hasRemainingActive = Activity<TunnAgentsAttributes>.activities.contains {
      $0.id != id && ($0.activityState == .active || $0.activityState == .stale)
    }
    if !hasRemainingActive {
      clearUpdateTokenAndNotify()
    }
  }
  #endif

  private func recordStartToken(_ hex: String) {
    let changed: Bool = withLock {
      if cachedStartToken == hex { return false }
      cachedStartToken = hex
      return true
    }
    if changed {
      onTokenEvent?("start", hex)
    }
  }

  private func recordUpdateToken(_ hex: String) {
    let changed: Bool = withLock {
      if cachedUpdateToken == hex { return false }
      cachedUpdateToken = hex
      return true
    }
    if changed {
      onTokenEvent?("update", hex)
    }
  }

  private func clearUpdateTokenAndNotify() {
    let hadToken: Bool = withLock {
      let had = cachedUpdateToken != nil
      cachedUpdateToken = nil
      return had
    }
    if hadToken {
      onTokenEvent?("clear_update", nil)
    }
  }

  private func appendTask(_ task: Task<Void, Never>) {
    withLock {
      observerTasks.append(task)
    }
  }

  private func withLock<T>(_ body: () -> T) -> T {
    lock.lock()
    defer { lock.unlock() }
    return body()
  }

  private static func hexString(from data: Data) -> String {
    data.map { String(format: "%02x", $0) }.joined()
  }

  deinit {
    for task in observerTasks {
      task.cancel()
    }
  }
}

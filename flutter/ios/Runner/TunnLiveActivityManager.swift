import Foundation

#if canImport(ActivityKit)
import ActivityKit
#endif

/// Manages the iOS ActivityKit lifecycle (`TunnAgentsAttributes`), push-to-start
/// and per-activity update token observation, serialized foreground sync/end
/// operations, and clean dismissal.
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
  private var rootObserverTasks: [Task<Void, Never>] = []
  private var activityObserverTasks: [String: [Task<Void, Never>]] = [:]
  private var pendingOperation: Task<Void, Never>?

  /// Matches `IPHONEOS_DEPLOYMENT_TARGET = 17.0` for `Runner` and `TunnLiveActivity`.
  var isSupported: Bool {
    #if canImport(ActivityKit)
    if #available(iOS 17.0, *) {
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
      appendRootTask(startTokenTask)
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
      appendRootTask(updatesTask)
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
    guard withLock({ enabled }) else { return }

    if !state.isActive {
      end(dismissImmediately: false)
      return
    }

    enqueueOperation { [weak self] in
      guard let self = self else { return }
      await self.performSync(state: state)
    }
    #endif
  }

  func end(dismissImmediately: Bool) {
    #if canImport(ActivityKit)
    guard #available(iOS 16.2, *) else { return }
    enqueueOperation { [weak self] in
      guard let self = self else { return }
      await self.performEnd(dismissImmediately: dismissImmediately)
    }
    #endif
  }

  private func enqueueOperation(_ work: @escaping () async -> Void) {
    lock.lock()
    let previous = pendingOperation
    let next = Task {
      await previous?.value
      await work()
    }
    pendingOperation = next
    lock.unlock()
  }

  #if canImport(ActivityKit)
  @available(iOS 16.2, *)
  private func performSync(state: TunnAgentsAttributes.ContentState) async {
    // Re-check enabled inside the serialized queue so an intervening
    // `setEnabled(false)` never allows a stale queued sync to start an activity.
    guard withLock({ enabled }) else { return }

    let staleDate = Date().addingTimeInterval(15 * 60)
    let content = ActivityContent(state: state, staleDate: staleDate)
    let activeList = Activity<TunnAgentsAttributes>.activities.filter {
      $0.activityState == .active || $0.activityState == .stale
    }
    let emptyContent: ActivityContent<TunnAgentsAttributes.ContentState>? = nil

    if let primary = activeList.last {
      // Keep at most one active Live Activity by ending any older duplicates.
      if activeList.count > 1 {
        for duplicate in activeList.dropLast() {
          await duplicate.end(emptyContent, dismissalPolicy: .immediate)
        }
      }
      await primary.update(content)
      observeActivity(primary)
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
      observeActivity(created)
    } catch {
      // Non-fatal: foreground activity creation can fail if Live Activities
      // are disabled or the app just moved to the background.
    }
  }

  @available(iOS 16.2, *)
  private func performEnd(dismissImmediately: Bool) async {
    let activities = Activity<TunnAgentsAttributes>.activities
    let hadActivities = !activities.isEmpty
    let emptyContent: ActivityContent<TunnAgentsAttributes.ContentState>? = nil
    let finalContent = ActivityContent(
      state: TunnAgentsAttributes.ContentState(working: 0, blocked: 0, error: 0, done: 1),
      staleDate: nil
    )

    for activity in activities {
      if dismissImmediately {
        await activity.end(emptyContent, dismissalPolicy: .immediate)
      } else {
        await activity.end(
          finalContent,
          dismissalPolicy: .after(Date().addingTimeInterval(90))
        )
      }
    }

    guard hadActivities else { return }
    let hasRemainingActive = Activity<TunnAgentsAttributes>.activities.contains {
      $0.activityState == .active || $0.activityState == .stale
    }
    if !hasRemainingActive {
      clearUpdateTokenAndNotify()
    }
  }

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

    let stateTask = Task { [weak self] in
      for await state in activity.activityStateUpdates {
        if state == .dismissed || state == .ended {
          self?.handleActivityEnded(id: activity.id)
          break
        }
      }
    }

    withLock {
      if observedActivityIDs.contains(activity.id) {
        activityObserverTasks[activity.id] = [tokenTask, stateTask]
      } else {
        tokenTask.cancel()
        stateTask.cancel()
      }
    }
  }

  @available(iOS 16.2, *)
  private func handleActivityEnded(id: String) {
    let tasksToCancel: [Task<Void, Never>] = withLock {
      observedActivityIDs.remove(id)
      return activityObserverTasks.removeValue(forKey: id) ?? []
    }
    for task in tasksToCancel {
      task.cancel()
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

  private func appendRootTask(_ task: Task<Void, Never>) {
    withLock {
      rootObserverTasks.append(task)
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
    pendingOperation?.cancel()
    for task in rootObserverTasks {
      task.cancel()
    }
    for tasks in activityObserverTasks.values {
      for task in tasks {
        task.cancel()
      }
    }
  }
}

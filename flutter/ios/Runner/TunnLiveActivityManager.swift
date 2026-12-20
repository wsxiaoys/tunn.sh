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
  private var primaryActivityID: String?
  private var observedActivityIDs: Set<String> = []
  private var rootObserverTasks: [Task<Void, Never>] = []
  private var activityObserverTasks: [String: [Task<Void, Never>]] = [:]
  private var pendingOperation: Task<Void, Never>?
  private var lingerEndTask: Task<Void, Never>?
  private var lingerGeneration: UInt64 = 0
  private let endLingerInterval: TimeInterval = TunnLiveActivityLinger.defaultInterval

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
      let existing = Activity<TunnAgentsAttributes>.activities
      let existingSnapshots = existing.map(Self.snapshot(for:))
      let existingActive = existing.filter {
        $0.activityState == .active || $0.activityState == .stale
      }
      if let preferred = selectPrimaryActivity(from: existingActive, preferredID: nil) {
        withLock {
          primaryActivityID = preferred.id
        }
      }
      for activity in existingActive {
        observeActivity(activity, makePrimary: false)
      }
      if TunnLiveActivitySelection.needsStartupCleanup(existingSnapshots) {
        enqueueOperation { [weak self] in
          guard let self = self else { return }
          _ = await self.deduplicateActiveActivities()
        }
      }

      let updatesTask = Task { [weak self] in
        for await activity in Activity<TunnAgentsAttributes>.activityUpdates {
          self?.observeActivity(activity, makePrimary: false)
          self?.enqueueOperation { [weak self] in
            guard let self = self else { return }
            _ = await self.deduplicateActiveActivities()
          }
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

    cancelLingerEndTask()
    enqueueOperation { [weak self] in
      guard let self = self else { return }
      await self.performSync(state: state)
    }
    #endif
  }

  func end(dismissImmediately: Bool) {
    #if canImport(ActivityKit)
    guard #available(iOS 16.2, *) else { return }
    if dismissImmediately {
      cancelLingerEndTask()
      enqueueOperation { [weak self] in
        guard let self = self else { return }
        await self.performImmediateEnd()
      }
    } else {
      enqueueOperation { [weak self] in
        guard let self = self else { return }
        await self.performLingerEnd()
      }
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

  private func cancelLingerEndTask() {
    let task: Task<Void, Never>? = withLock {
      lingerGeneration &+= 1
      let existing = lingerEndTask
      lingerEndTask = nil
      return existing
    }
    task?.cancel()
  }

  private var hasActiveLingerTask: Bool {
    withLock { lingerEndTask != nil }
  }

  private func isPrimaryActivity(_ id: String) -> Bool {
    withLock { primaryActivityID == nil || primaryActivityID == id }
  }

  private func cancelObserverTasks(for id: String) {
    let tasksToCancel: [Task<Void, Never>] = withLock {
      observedActivityIDs.remove(id)
      return activityObserverTasks.removeValue(forKey: id) ?? []
    }
    for task in tasksToCancel {
      task.cancel()
    }
  }

  #if canImport(ActivityKit)
  @available(iOS 16.2, *)
  private static func lifecycleState(
    for state: ActivityState
  ) -> TunnLiveActivityLifecycleState {
    if state == .active {
      return .active
    }
    if state == .stale {
      return .stale
    }
    if state == .ended {
      return .ended
    }
    return .dismissed
  }

  @available(iOS 16.2, *)
  private static func snapshot(
    for activity: Activity<TunnAgentsAttributes>
  ) -> TunnLiveActivitySnapshot {
    TunnLiveActivitySnapshot(
      id: activity.id,
      state: lifecycleState(for: activity.activityState),
      isContentActive: activity.content.state.isActive
    )
  }

  @available(iOS 16.2, *)
  private func selectPrimaryActivity(
    from activities: [Activity<TunnAgentsAttributes>],
    preferredID: String?
  ) -> Activity<TunnAgentsAttributes>? {
    let candidates = activities.map { activity in
      TunnLiveActivityCandidate(
        id: activity.id,
        isStale: activity.activityState == .stale,
        isContentActive: activity.content.state.isActive
      )
    }
    guard let selectedID = TunnLiveActivitySelection.selectPrimaryID(
      from: candidates,
      preferredID: preferredID
    ) else {
      return nil
    }
    return activities.first(where: { $0.id == selectedID })
  }

  @available(iOS 16.2, *)
  @discardableResult
  private func deduplicateActiveActivities() async -> Activity<TunnAgentsAttributes>? {
    let allActivities = Activity<TunnAgentsAttributes>.activities
    let snapshots = allActivities.map(Self.snapshot(for:))
    let currentPrimaryID = withLock { primaryActivityID }
    let plan = TunnLiveActivitySelection.planDeduplication(
      from: snapshots,
      preferredID: currentPrimaryID
    )

    let primary = plan.primaryID.flatMap { id in
      allActivities.first(where: { $0.id == id })
    }
    withLock {
      primaryActivityID = primary?.id
    }

    let emptyContent: ActivityContent<TunnAgentsAttributes.ContentState>? = nil
    let dismissIDSet = Set(plan.dismissIDs)
    for activity in allActivities where dismissIDSet.contains(activity.id) {
      cancelObserverTasks(for: activity.id)
      await activity.end(emptyContent, dismissalPolicy: .immediate)
    }

    if let primary = primary, let tokenData = primary.pushToken {
      let hex = Self.hexString(from: tokenData)
      if !hex.isEmpty {
        recordUpdateToken(hex)
      }
    }

    return primary
  }

  @available(iOS 16.2, *)
  private func scheduleLingerEnd(delay: TimeInterval) {
    let clamped = max(0, delay)
    let (previousTask, generation): (Task<Void, Never>?, UInt64) = withLock {
      lingerGeneration &+= 1
      let prev = lingerEndTask
      lingerEndTask = nil
      return (prev, lingerGeneration)
    }
    previousTask?.cancel()

    let task = Task { [weak self] in
      if clamped > 0 {
        let nanos = UInt64(clamped * 1_000_000_000)
        try? await Task.sleep(nanoseconds: nanos)
      }
      guard !Task.isCancelled, let self = self else { return }
      let stillCurrent: Bool = self.withLock {
        guard self.lingerGeneration == generation else { return false }
        self.lingerEndTask = nil
        return true
      }
      guard stillCurrent else { return }
      self.enqueueOperation { [weak self] in
        guard let self = self else { return }
        let shouldEnd: Bool = self.withLock {
          self.lingerGeneration == generation
        }
        guard shouldEnd else { return }
        await self.performImmediateEnd()
      }
    }

    let cancelledBeforeStore: Bool = withLock {
      guard lingerGeneration == generation else { return true }
      lingerEndTask = task
      return false
    }
    if cancelledBeforeStore {
      task.cancel()
    }
  }

  @available(iOS 16.2, *)
  private func performSync(state: TunnAgentsAttributes.ContentState) async {
    // Re-check enabled inside the serialized queue so an intervening
    // `setEnabled(false)` never allows a stale queued sync to start an activity.
    guard withLock({ enabled }) else { return }

    cancelLingerEndTask()

    let staleDate = Date().addingTimeInterval(15 * 60)
    let content = ActivityContent(state: state, staleDate: staleDate)

    if let primary = await deduplicateActiveActivities() {
      await primary.update(content)
      observeActivity(primary, makePrimary: false)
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
      observeActivity(created, makePrimary: true)
    } catch {
      // Non-fatal: foreground activity creation can fail if Live Activities
      // are disabled or the app just moved to the background.
    }
  }

  @available(iOS 16.2, *)
  private func performImmediateEnd() async {
    cancelLingerEndTask()
    let activities = Activity<TunnAgentsAttributes>.activities
    let emptyContent: ActivityContent<TunnAgentsAttributes.ContentState>? = nil

    for activity in activities {
      cancelObserverTasks(for: activity.id)
      await activity.end(emptyContent, dismissalPolicy: .immediate)
    }

    withLock {
      primaryActivityID = nil
    }
    clearUpdateTokenAndNotify()
  }

  @available(iOS 16.2, *)
  private func performLingerEnd() async {
    guard withLock({ enabled }) else {
      await performImmediateEnd()
      return
    }

    guard let primary = await deduplicateActiveActivities() else {
      cancelLingerEndTask()
      clearUpdateTokenAndNotify()
      return
    }

    if !primary.content.state.isActive {
      guard let remaining = TunnLiveActivityLinger.remainingDelay(
        staleDate: primary.content.staleDate,
        now: Date(),
        isStale: primary.activityState == .stale,
        maxInterval: endLingerInterval
      ) else {
        await performImmediateEnd()
        return
      }
      if primary.content.staleDate == nil && hasActiveLingerTask {
        return
      }
      scheduleLingerEnd(delay: remaining)
      return
    }

    let doneContent = ActivityContent(
      state: TunnAgentsAttributes.ContentState(working: 0, blocked: 0, error: 0, done: 1),
      staleDate: Date().addingTimeInterval(endLingerInterval)
    )
    await primary.update(doneContent)
    scheduleLingerEnd(delay: endLingerInterval)
  }

  @available(iOS 16.2, *)
  private func observeActivity(
    _ activity: Activity<TunnAgentsAttributes>,
    makePrimary: Bool
  ) {
    let shouldObserve: Bool = withLock {
      if makePrimary && (activity.activityState == .active || activity.activityState == .stale) {
        primaryActivityID = activity.id
      }
      if observedActivityIDs.contains(activity.id) {
        return false
      }
      observedActivityIDs.insert(activity.id)
      return true
    }

    let isLive = activity.activityState == .active || activity.activityState == .stale
    if isLive, let existingToken = activity.pushToken, isPrimaryActivity(activity.id) {
      let hex = Self.hexString(from: existingToken)
      if !hex.isEmpty {
        recordUpdateToken(hex)
      }
    }

    guard shouldObserve else { return }

    let tokenTask = Task { [weak self] in
      for await tokenData in activity.pushTokenUpdates {
        guard let self = self,
              activity.activityState == .active || activity.activityState == .stale,
              self.isPrimaryActivity(activity.id) else { continue }
        let hex = Self.hexString(from: tokenData)
        guard !hex.isEmpty else { continue }
        self.recordUpdateToken(hex)
      }
    }

    let stateTask = Task { [weak self] in
      for await state in activity.activityStateUpdates {
        if state == .ended {
          guard let self = self else { break }
          self.handleActivityEnded(id: activity.id)
          self.enqueueOperation {
            let emptyContent: ActivityContent<TunnAgentsAttributes.ContentState>? = nil
            await activity.end(emptyContent, dismissalPolicy: .immediate)
          }
          break
        }
        if state == .dismissed {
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
    cancelObserverTasks(for: id)

    let remaining = Activity<TunnAgentsAttributes>.activities.filter {
      $0.id != id && ($0.activityState == .active || $0.activityState == .stale)
    }
    let currentPrimaryID = withLock { primaryActivityID }
    let preferredID = currentPrimaryID == id ? nil : currentPrimaryID
    if let replacement = selectPrimaryActivity(from: remaining, preferredID: preferredID) {
      let promoted: Bool = withLock {
        if primaryActivityID != replacement.id {
          primaryActivityID = replacement.id
          return true
        }
        return false
      }
      if promoted, let tokenData = replacement.pushToken {
        let hex = Self.hexString(from: tokenData)
        if !hex.isEmpty {
          recordUpdateToken(hex)
        }
      }
      return
    }

    cancelLingerEndTask()
    withLock {
      primaryActivityID = nil
    }
    clearUpdateTokenAndNotify()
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
    lingerEndTask?.cancel()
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

import UIKit

/// Manages a single bounded `UIBackgroundTaskIdentifier` with automatic
/// timeout cancellation and safe replacement when re-armed.
///
/// Safe to begin, end, and expire from any thread (`UIApplication.endBackgroundTask(_:)`
/// is thread-safe).
final class BackgroundGraceTask {
  private final class TaskSlot {
    var taskID: UIBackgroundTaskIdentifier = .invalid
    var expiredEarly = false
    var workItem: DispatchWorkItem?
    let stop: (UIBackgroundTaskIdentifier) -> Void

    init(stop: @escaping (UIBackgroundTaskIdentifier) -> Void) {
      self.stop = stop
    }
  }

  private typealias EndedTask = (
    taskID: UIBackgroundTaskIdentifier,
    workItem: DispatchWorkItem?,
    stop: (UIBackgroundTaskIdentifier) -> Void
  )

  private let name: String
  private let duration: TimeInterval
  private let timerQueue: DispatchQueue
  private let lock = NSLock()
  private var activeSlot: TaskSlot?

  init(
    name: String,
    duration: TimeInterval,
    timerQueue: DispatchQueue = .main
  ) {
    self.name = name
    self.duration = duration
    self.timerQueue = timerQueue
  }

  deinit {
    end()
  }

  func begin(on application: UIApplication = .shared) {
    begin(
      start: { name, expirationHandler in
        application.beginBackgroundTask(withName: name, expirationHandler: expirationHandler)
      },
      stop: { taskID in
        application.endBackgroundTask(taskID)
      }
    )
  }

  func begin(
    start: (String, @escaping () -> Void) -> UIBackgroundTaskIdentifier,
    stop: @escaping (UIBackgroundTaskIdentifier) -> Void
  ) {
    let slot = TaskSlot(stop: stop)
    let newID = start(name) { [weak self] in
      self?.handleExpiration(for: slot)
    }
    guard newID != .invalid else {
      return
    }

    var previous: EndedTask?
    var expiredEarly = false
    var workItemToSchedule: DispatchWorkItem?

    lock.lock()
    if slot.expiredEarly {
      expiredEarly = true
    } else {
      slot.taskID = newID
      if let current = activeSlot {
        previous = takeLocked(current)
      }
      let workItem = DispatchWorkItem { [weak self, weak slot] in
        guard let self = self, let slot = slot else { return }
        self.endSlot(slot)
      }
      slot.workItem = workItem
      activeSlot = slot
      workItemToSchedule = workItem
    }
    lock.unlock()

    if expiredEarly {
      stop(newID)
      return
    }
    if let workItem = workItemToSchedule {
      timerQueue.asyncAfter(deadline: .now() + max(0, duration), execute: workItem)
    }
    finish(previous)
  }

  func end(matching expectedID: UIBackgroundTaskIdentifier? = nil) {
    lock.lock()
    let ended: EndedTask?
    if let current = activeSlot, expectedID == nil || expectedID == current.taskID {
      activeSlot = nil
      ended = takeLocked(current)
    } else {
      ended = nil
    }
    lock.unlock()
    finish(ended)
  }

  func end(
    on _: UIApplication,
    matching expectedID: UIBackgroundTaskIdentifier? = nil
  ) {
    end(matching: expectedID)
  }

  private func handleExpiration(for slot: TaskSlot) {
    lock.lock()
    let ended: EndedTask?
    if slot.taskID == .invalid {
      slot.expiredEarly = true
      ended = nil
    } else if activeSlot === slot {
      activeSlot = nil
      ended = takeLocked(slot)
    } else {
      ended = nil
    }
    lock.unlock()
    finish(ended)
  }

  private func endSlot(_ slot: TaskSlot) {
    lock.lock()
    let ended: EndedTask?
    if activeSlot === slot {
      activeSlot = nil
      ended = takeLocked(slot)
    } else {
      ended = nil
    }
    lock.unlock()
    finish(ended)
  }

  private func takeLocked(_ slot: TaskSlot) -> EndedTask {
    let workItem = slot.workItem
    slot.workItem = nil
    return (slot.taskID, workItem, slot.stop)
  }

  private func finish(_ ended: EndedTask?) {
    guard let ended = ended else { return }
    ended.workItem?.cancel()
    ended.stop(ended.taskID)
  }
}

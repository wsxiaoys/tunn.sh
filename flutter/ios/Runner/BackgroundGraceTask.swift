import UIKit

/// Manages a single bounded `UIBackgroundTaskIdentifier` with automatic
/// timeout cancellation and safe replacement when re-armed.
///
/// Must be called on the main thread.
final class BackgroundGraceTask {
  private let name: String
  private let duration: TimeInterval
  private var taskID: UIBackgroundTaskIdentifier = .invalid
  private var endWorkItem: DispatchWorkItem?

  init(name: String, duration: TimeInterval) {
    self.name = name
    self.duration = duration
  }

  func begin(on application: UIApplication = .shared) {
    var newTaskID: UIBackgroundTaskIdentifier = .invalid
    newTaskID = application.beginBackgroundTask(withName: name) { [weak self] in
      let expiredID = newTaskID
      if Thread.isMainThread {
        self?.end(on: application, matching: expiredID)
      } else {
        DispatchQueue.main.sync {
          self?.end(on: application, matching: expiredID)
        }
      }
    }
    guard newTaskID != .invalid else {
      return
    }
    let oldTaskID = taskID
    endWorkItem?.cancel()
    taskID = newTaskID
    let workItem = DispatchWorkItem { [weak self] in
      self?.end(on: application, matching: newTaskID)
    }
    endWorkItem = workItem
    DispatchQueue.main.asyncAfter(deadline: .now() + duration, execute: workItem)
    if oldTaskID != .invalid {
      application.endBackgroundTask(oldTaskID)
    }
  }

  func end(
    on application: UIApplication = .shared,
    matching expectedID: UIBackgroundTaskIdentifier? = nil
  ) {
    let currentID = taskID
    guard currentID != .invalid else {
      endWorkItem?.cancel()
      endWorkItem = nil
      return
    }
    if let expectedID = expectedID, expectedID != currentID {
      return
    }
    endWorkItem?.cancel()
    endWorkItem = nil
    taskID = .invalid
    application.endBackgroundTask(currentID)
  }
}

import Foundation
import UserNotifications

final class NotificationService: UNNotificationServiceExtension {
  private let stateLock = NSLock()
  private var contentHandler: ((UNNotificationContent) -> Void)?
  private var originalContent: UNNotificationContent?

  override func didReceive(
    _ request: UNNotificationRequest,
    withContentHandler contentHandler: @escaping (UNNotificationContent) -> Void
  ) {
    stateLock.lock()
    self.contentHandler = contentHandler
    self.originalContent = request.content
    stateLock.unlock()

    guard let bestAttempt = request.content.mutableCopy() as? UNMutableNotificationContent,
          let envelope = PushAlertEnvelope.from(userInfo: request.content.userInfo),
          let keychainData = PushKeychainStore.readData(),
          let keychain = SharedPushKeychain.decode(from: keychainData),
          let presentation = openAlert(envelope: envelope, keychain: keychain)
    else {
      finish(with: request.content)
      return
    }

    if !PushDismissedQueueStore.contains(
      id: envelope.id,
      node: envelope.node,
      room: envelope.room
    ) {
      _ = PushInboxQueueStore.enqueue(
        DeliveredPushAlert.from(
          envelope: envelope,
          agent: presentation.agent,
          snippet: presentation.snippet ?? "",
          receivedAt: Date()
        )
      )
    }

    bestAttempt.title = presentation.title
    bestAttempt.subtitle = presentation.subtitle
    bestAttempt.body = presentation.body
    bestAttempt.threadIdentifier = presentation.threadIdentifier
    var userInfo = bestAttempt.userInfo
    userInfo["tunn_target"] = presentation.target
    bestAttempt.userInfo = userInfo

    finish(with: bestAttempt)
  }

  override func serviceExtensionTimeWillExpire() {
    finish(with: nil)
  }

  private func finish(with content: UNNotificationContent?) {
    stateLock.lock()
    let handler = contentHandler
    let resolvedContent = content ?? originalContent
    contentHandler = nil
    originalContent = nil
    stateLock.unlock()

    if let handler = handler, let resolvedContent = resolvedContent {
      handler(resolvedContent)
    }
  }
}

import Foundation
import UserNotifications

final class NotificationService: UNNotificationServiceExtension {
  private var contentHandler: ((UNNotificationContent) -> Void)?
  private var originalContent: UNNotificationContent?

  override func didReceive(
    _ request: UNNotificationRequest,
    withContentHandler contentHandler: @escaping (UNNotificationContent) -> Void
  ) {
    self.contentHandler = contentHandler
    self.originalContent = request.content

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
    if let originalContent = originalContent {
      finish(with: originalContent)
    }
  }

  private func finish(with content: UNNotificationContent) {
    guard let handler = contentHandler else { return }
    contentHandler = nil
    handler(content)
  }
}

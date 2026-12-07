package sh.tunn.app

import com.google.firebase.messaging.FirebaseMessagingService
import com.google.firebase.messaging.RemoteMessage

/**
 * Receives FCM token refreshes, host-signed silent alert dismissals, and
 * data-only encrypted alert envelopes in the background, verifies/decrypts
 * them with the locally stored [SharedPushKeychain], updates [PushKeyStore],
 * and posts or cancels system notifications accordingly.
 */
class TunnFirebaseMessagingService : FirebaseMessagingService() {

    override fun onNewToken(token: String) {
        super.onNewToken(token)
        if (token.isNotEmpty()) {
            TunnPushBridge.handleNewToken(token)
        }
    }

    override fun onMessageReceived(message: RemoteMessage) {
        super.onMessageReceived(message)

        val dismiss = PushAlertDismiss.fromFcmData(message.data)
        if (dismiss != null) {
            val store = PushKeyStore(applicationContext)
            val keychain = store.readKeychain() ?: return
            if (!verifyAlertDismiss(dismiss, keychain)) return

            // Write the tombstone before deleting from the inbox queue so a
            // concurrent alert message cannot re-enqueue the alert between steps.
            val record = DismissedPushAlert.from(dismiss)
            store.enqueueDismissed(record)
            store.removeAlert(id = dismiss.id, node = dismiss.node, room = dismiss.room)
            TunnNotificationHelper.removeDeliveredNotificationsForDismiss(
                applicationContext,
                dismiss,
            )
            if (TunnPushBridge.isAppForeground) {
                TunnPushBridge.emitAlertDismiss(record)
            }
            return
        }

        val envelope = PushAlertEnvelope.fromFcmData(message.data) ?: return
        val store = PushKeyStore(applicationContext)
        val keychain = store.readKeychain()
        val presentation = keychain?.let { openAlert(envelope, it) }

        if (presentation != null) {
            if (store.containsDismissed(
                    id = envelope.id,
                    node = envelope.node,
                    room = envelope.room,
                )
            ) {
                return
            }
            store.enqueueAlert(
                DeliveredPushAlert.from(
                    envelope = envelope,
                    agent = presentation.agent,
                    snippet = presentation.snippet ?: "",
                )
            )
            if (!TunnPushBridge.isAppForeground) {
                TunnNotificationHelper.showAlertNotification(
                    context = applicationContext,
                    envelope = envelope,
                    presentation = presentation,
                )
            }
        } else {
            if (!store.containsDismissed(
                    id = envelope.id,
                    node = envelope.node,
                    room = envelope.room,
                ) &&
                !TunnPushBridge.isAppForeground
            ) {
                TunnNotificationHelper.showAlertNotification(
                    context = applicationContext,
                    envelope = envelope,
                    presentation = null,
                )
            }
        }
    }
}

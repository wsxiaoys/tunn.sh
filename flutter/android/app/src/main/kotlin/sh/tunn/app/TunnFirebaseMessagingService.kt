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

        val liveSummary = PushLiveSummary.fromFcmData(message.data)
        if (liveSummary != null) {
            val store = PushKeyStore(applicationContext)
            if (store.isLiveActivityEnabled()) {
                TunnNotificationHelper.showLiveSummaryNotification(
                    context = applicationContext,
                    working = liveSummary.working,
                    blocked = liveSummary.blocked,
                    error = liveSummary.error,
                    done = liveSummary.done,
                    isEnd = liveSummary.isEnd,
                )
            } else {
                TunnNotificationHelper.cancelLiveSummaryNotification(applicationContext)
            }
            return
        }

        val dismiss = PushAlertDismiss.fromFcmData(message.data)
        if (dismiss != null) {
            val store = PushKeyStore(applicationContext)
            val keychain = store.readKeychain() ?: return
            if (!verifyAlertDismiss(dismiss, keychain)) return

            // Atomically record the tombstone and remove any queued inbox entry
            // so a concurrent alert delivery cannot race between steps.
            val record = DismissedPushAlert.from(dismiss)
            store.recordDismissAndRemoveAlert(record)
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
            val delivered = DeliveredPushAlert.from(
                envelope = envelope,
                agent = presentation.agent,
                snippet = presentation.snippet ?: "",
            )
            if (!store.enqueueAlertIfNotDismissed(delivered)) {
                return
            }
            if (TunnPushBridge.isAppForeground) {
                TunnPushBridge.emitDeliveredAlert()
            } else {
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

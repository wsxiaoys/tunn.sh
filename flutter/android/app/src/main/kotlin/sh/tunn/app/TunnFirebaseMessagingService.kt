package sh.tunn.app

import com.google.firebase.messaging.FirebaseMessagingService
import com.google.firebase.messaging.RemoteMessage

/**
 * Receives FCM token refreshes and data-only encrypted alert envelopes in the
 * background, decrypts them with the locally stored [SharedPushKeychain],
 * enqueues decrypted alerts into [PushKeyStore], and posts a system
 * notification whenever the app is not foregrounded.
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
        val envelope = PushAlertEnvelope.fromFcmData(message.data) ?: return
        val store = PushKeyStore(applicationContext)
        val keychain = store.readKeychain()
        val presentation = keychain?.let { openAlert(envelope, it) }

        if (presentation != null) {
            store.enqueueAlert(
                DeliveredPushAlert.from(
                    envelope = envelope,
                    agent = presentation.agent,
                )
            )
            if (!TunnPushBridge.isAppForeground) {
                TunnNotificationHelper.showAlertNotification(
                    context = applicationContext,
                    envelope = envelope,
                    presentation = presentation,
                )
            }
        } else if (!TunnPushBridge.isAppForeground) {
            TunnNotificationHelper.showAlertNotification(
                context = applicationContext,
                envelope = envelope,
                presentation = null,
            )
        }
    }
}

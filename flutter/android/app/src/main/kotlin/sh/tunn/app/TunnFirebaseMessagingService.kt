package sh.tunn.app

import com.google.firebase.messaging.FirebaseMessagingService
import com.google.firebase.messaging.RemoteMessage

/**
 * Receives FCM token refreshes, host-signed silent alert dismissals, and
 * data-only encrypted alert envelopes in the background, verifies/decrypts
 * them with the locally stored [SharedPushKeychain] (software X25519 and/or
 * hardware-backed P-256 ECDH via [HardwareKeyStore]), updates [PushKeyStore],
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

        if (handleLiveSummaryMessage(
                data = message.data,
                store = PushKeyStore(applicationContext),
                show = { summary ->
                    TunnNotificationHelper.showLiveSummaryNotification(
                        context = applicationContext,
                        working = summary.working,
                        blocked = summary.blocked,
                        error = summary.error,
                        done = summary.done,
                        isEnd = summary.isEnd,
                    )
                },
                cancel = {
                    TunnNotificationHelper.cancelLiveSummaryNotification(applicationContext)
                },
            )
        ) {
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

        handleAlertMessage(
            data = message.data,
            store = PushKeyStore(applicationContext),
            isAppForeground = TunnPushBridge.isAppForeground,
            onDeliveredInForeground = { TunnPushBridge.emitDeliveredAlert() },
            showNotification = { envelope, presentation ->
                TunnNotificationHelper.showAlertNotification(
                    context = applicationContext,
                    envelope = envelope,
                    presentation = presentation,
                )
            },
        )
    }

    internal companion object {
        /**
         * Processes an incoming FCM data map as a `live_summary` update.
         * Returns `true` if [data] parsed as a [PushLiveSummary] (whether
         * applied, cancelled because Live Activity is disabled, or dropped due
         * to out-of-order `tunn_ts`), or `false` if [data] is not a live
         * summary message.
         */
        internal fun handleLiveSummaryMessage(
            data: Map<String, String>,
            store: PushKeyStore,
            show: (PushLiveSummary) -> Unit,
            cancel: () -> Unit,
        ): Boolean {
            val liveSummary = PushLiveSummary.fromFcmData(data) ?: return false
            if (!store.isLiveActivityEnabled()) {
                cancel()
                return true
            }
            if (!store.acceptLiveSummaryTimestamp(liveSummary.timestamp)) {
                return true
            }
            show(liveSummary)
            return true
        }

        /**
         * Processes an incoming FCM data map as an encrypted alert envelope
         * using [store] (supporting both hardware-backed P-256 `hwKeyId` and
         * software X25519 keychains). Returns `true` if [data] parsed as a
         * [PushAlertEnvelope].
         */
        internal fun handleAlertMessage(
            data: Map<String, String>,
            store: PushKeyStore,
            isAppForeground: Boolean,
            onDeliveredInForeground: () -> Unit,
            showNotification: (PushAlertEnvelope, PushAlertPresentation?) -> Unit,
            p256DecryptorProvider: ((String) -> P256AlertDecryptor?)? = null,
        ): Boolean {
            val envelope = PushAlertEnvelope.fromFcmData(data) ?: return false
            val keychain = store.readKeychain()
            val presentation = keychain?.let {
                openAlert(
                    envelope = envelope,
                    keychain = it,
                    p256DecryptorProvider = p256DecryptorProvider,
                )
            }

            if (presentation != null) {
                val delivered = DeliveredPushAlert.from(
                    envelope = envelope,
                    agent = presentation.agent,
                    snippet = presentation.snippet ?: "",
                )
                if (!store.enqueueAlertIfNotDismissed(delivered)) {
                    return true
                }
                if (isAppForeground) {
                    onDeliveredInForeground()
                } else {
                    showNotification(envelope, presentation)
                }
            } else {
                if (!store.containsDismissed(
                        id = envelope.id,
                        node = envelope.node,
                        room = envelope.room,
                    ) &&
                    !isAppForeground
                ) {
                    showNotification(envelope, null)
                }
            }
            return true
        }
    }
}

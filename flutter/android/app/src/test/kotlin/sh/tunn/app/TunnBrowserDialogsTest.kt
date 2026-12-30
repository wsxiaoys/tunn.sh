package sh.tunn.app

import android.app.Activity
import android.app.AlertDialog
import android.content.DialogInterface
import android.webkit.JsPromptResult
import android.webkit.JsResult
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.Answers
import org.mockito.ArgumentCaptor
import org.mockito.ArgumentMatchers.anyString
import org.mockito.Mockito.clearInvocations
import org.mockito.Mockito.doThrow
import org.mockito.Mockito.mock
import org.mockito.Mockito.never
import org.mockito.Mockito.times
import org.mockito.Mockito.verify
import org.mockito.Mockito.`when` as whenever

class TunnBrowserDialogsTest {

    private fun liveActivity(): Activity {
        val activity = mock(Activity::class.java)
        whenever(activity.isFinishing).thenReturn(false)
        whenever(activity.isDestroyed).thenReturn(false)
        return activity
    }

    private fun mockDialogBuilder(dialog: AlertDialog): AlertDialog.Builder {
        lateinit var builder: AlertDialog.Builder
        builder = mock(AlertDialog.Builder::class.java) { invocation ->
            when {
                invocation.method.name == "create" -> dialog
                invocation.method.returnType == AlertDialog.Builder::class.java -> builder
                else -> Answers.RETURNS_DEFAULTS.answer(invocation)
            }
        }
        return builder
    }

    @Test
    fun showJsAlertResolvesOnceAndClearsActiveDialogWhenShowThrows() {
        val activity = liveActivity()
        val dialog = mock(AlertDialog::class.java)
        doThrow(RuntimeException("BadTokenException")).`when`(dialog).show()
        val result = mock(JsResult::class.java)

        val dialogs = TunnBrowserDialogs(
            context = activity,
            isDisposed = { false },
            onOpenNewTab = {},
            dialogBuilderFactory = { mockDialogBuilder(dialog) },
        )

        assertTrue(dialogs.showJsAlert("https://example.test/page", "Alert!", result))
        verify(result, times(1)).confirm()
        verify(result, never()).cancel()
        verify(dialog, times(1)).dismiss()

        // Active dialog must be cleared on show() failure so a subsequent dismissActive() is a no-op.
        clearInvocations(dialog)
        dialogs.dismissActive()
        verify(dialog, never()).dismiss()
        verify(result, times(1)).confirm()
    }

    @Test
    fun showJsConfirmResolvesCancelOnceAndClearsActiveDialogWhenShowThrows() {
        val activity = liveActivity()
        val dialog = mock(AlertDialog::class.java)
        doThrow(RuntimeException("BadTokenException")).`when`(dialog).show()
        val result = mock(JsResult::class.java)

        val dialogs = TunnBrowserDialogs(
            context = activity,
            isDisposed = { false },
            onOpenNewTab = {},
            dialogBuilderFactory = { mockDialogBuilder(dialog) },
        )

        assertTrue(dialogs.showJsConfirm("https://example.test/page", "Continue?", result))
        verify(result, times(1)).cancel()
        verify(result, never()).confirm()
        verify(dialog, times(1)).dismiss()

        clearInvocations(dialog)
        dialogs.dismissActive()
        verify(dialog, never()).dismiss()
        verify(result, times(1)).cancel()
    }

    @Test
    fun dismissActiveSwallowsWindowDetachExceptionAndResolvesJsResultOnce() {
        val activity = liveActivity()
        val dialog = mock(AlertDialog::class.java)
        doThrow(IllegalArgumentException("View not attached to window manager"))
            .`when`(dialog)
            .dismiss()
        val result = mock(JsResult::class.java)

        val dialogs = TunnBrowserDialogs(
            context = activity,
            isDisposed = { false },
            onOpenNewTab = {},
            dialogBuilderFactory = { mockDialogBuilder(dialog) },
        )

        assertTrue(dialogs.showJsConfirm("https://example.test/", "Proceed?", result))
        val dismissCaptor = ArgumentCaptor.forClass(DialogInterface.OnDismissListener::class.java)
        verify(dialog).setOnDismissListener(dismissCaptor.capture())
        verify(result, never()).cancel()
        verify(result, never()).confirm()

        // dismiss() throws IllegalArgumentException; dismissActive() must swallow it and synchronously resolve.
        dialogs.dismissActive()
        verify(dialog, times(1)).dismiss()
        verify(result, times(1)).cancel()
        verify(result, never()).confirm()

        // Even if OnDismissListener fires later, JsResult must remain resolved exactly once.
        dismissCaptor.value.onDismiss(dialog)
        dialogs.dismissActive()
        verify(dialog, times(1)).dismiss()
        verify(result, times(1)).cancel()
    }

    @Test
    fun showLinkContextMenuReturnsFalseWhenShowThrowsOrDisposed() {
        val activity = liveActivity()
        var disposed = true
        var builderCalls = 0
        val throwingDialog = mock(AlertDialog::class.java)
        doThrow(RuntimeException("BadTokenException")).`when`(throwingDialog).show()
        val okDialog = mock(AlertDialog::class.java)
        var nextDialog = throwingDialog

        val dialogs = TunnBrowserDialogs(
            context = activity,
            isDisposed = { disposed },
            onOpenNewTab = {},
            dialogBuilderFactory = {
                builderCalls++
                mockDialogBuilder(nextDialog)
            },
        )

        // Disposed view returns false without constructing a dialog.
        assertFalse(dialogs.showLinkContextMenu("https://example.test/disposed"))
        assertEquals(0, builderCalls)

        // Active view returns false and clears activeDialog when show() throws.
        disposed = false
        assertFalse(dialogs.showLinkContextMenu("https://example.test/fail"))
        assertEquals(1, builderCalls)
        clearInvocations(throwingDialog)
        dialogs.dismissActive()
        verify(throwingDialog, never()).dismiss()

        // Normal path still succeeds.
        nextDialog = okDialog
        assertTrue(dialogs.showLinkContextMenu("https://example.test/ok"))
        assertEquals(2, builderCalls)
        verify(okDialog, times(1)).show()
    }

    @Test
    fun showJsPromptOnFinishingOrDestroyedActivityCancelsWithoutBuildingDialog() {
        val finishingActivity = mock(Activity::class.java)
        whenever(finishingActivity.isFinishing).thenReturn(true)
        whenever(finishingActivity.isDestroyed).thenReturn(false)

        var builderCalls = 0
        val finishingDialogs = TunnBrowserDialogs(
            context = finishingActivity,
            isDisposed = { false },
            onOpenNewTab = {},
            dialogBuilderFactory = {
                builderCalls++
                mockDialogBuilder(mock(AlertDialog::class.java))
            },
        )
        val finishingResult = mock(JsPromptResult::class.java)
        assertTrue(finishingDialogs.showJsPrompt("https://example.test/", "Name?", "abc", finishingResult))
        verify(finishingResult, times(1)).cancel()
        verify(finishingResult, never()).confirm(anyString())
        assertEquals(0, builderCalls)

        val destroyedActivity = mock(Activity::class.java)
        whenever(destroyedActivity.isFinishing).thenReturn(false)
        whenever(destroyedActivity.isDestroyed).thenReturn(true)

        val destroyedDialogs = TunnBrowserDialogs(
            context = destroyedActivity,
            isDisposed = { false },
            onOpenNewTab = {},
            dialogBuilderFactory = {
                builderCalls++
                mockDialogBuilder(mock(AlertDialog::class.java))
            },
        )
        val destroyedResult = mock(JsPromptResult::class.java)
        assertTrue(destroyedDialogs.showJsPrompt("https://example.test/", "Name?", "abc", destroyedResult))
        verify(destroyedResult, times(1)).cancel()
        verify(destroyedResult, never()).confirm(anyString())
        assertEquals(0, builderCalls)
    }

    @Test
    fun showJsPromptResolvesCancelOnceWhenShowThrows() {
        val activity = liveActivity()
        val dialog = mock(AlertDialog::class.java)
        doThrow(RuntimeException("BadTokenException")).`when`(dialog).show()
        val result = mock(JsPromptResult::class.java)

        val dialogs = TunnBrowserDialogs(
            context = activity,
            isDisposed = { false },
            onOpenNewTab = {},
            dialogBuilderFactory = { mockDialogBuilder(dialog) },
        )

        assertTrue(dialogs.showJsPrompt("https://example.test/", "Prompt?", "default", result))
        verify(result, times(1)).cancel()
        verify(result, never()).confirm(anyString())
        verify(dialog, times(1)).dismiss()
    }
}

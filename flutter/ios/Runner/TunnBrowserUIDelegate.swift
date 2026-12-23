import UIKit
import WebKit

extension TunnBrowserPlatformView: WKUIDelegate {
  /// Routes a `target="_blank"` request through `BrowserNavigationPolicy` so
  /// web schemes open a real new tab, allowlisted external schemes hand off to
  /// `UIApplication.shared.open`, and disallowed schemes are dropped. A request
  /// carrying no URL falls back to loading in place.
  func webView(
    _ webView: WKWebView,
    createWebViewWith configuration: WKWebViewConfiguration,
    for navigationAction: WKNavigationAction,
    windowFeatures: WKWindowFeatures
  ) -> WKWebView? {
    if navigationAction.targetFrame == nil {
      if let url = navigationAction.request.url {
        handleNewTabRequest(url: url)
      } else {
        webView.load(navigationAction.request)
      }
    }
    return nil
  }

  func handleNewTabRequest(url: URL) {
    switch BrowserNavigationPolicy.schemeDecision(forScheme: url.scheme) {
    case .allowInWebView:
      emitOpenNewTab(url.absoluteString)
    case .openExternally:
      DispatchQueue.main.async {
        UIApplication.shared.open(url, options: [:], completionHandler: nil)
      }
    case .block:
      break
    }
  }

  /// Shows the standard iOS link long-press menu for a link element: open it in
  /// a new tab through the Dart side, or copy its URL to the pasteboard. Any
  /// element that is not a link keeps WebKit's default menu (text selection,
  /// image actions) by returning `nil`.
  func webView(
    _ webView: WKWebView,
    contextMenuConfigurationForElement elementInfo: WKContextMenuElementInfo,
    completionHandler: @escaping (UIContextMenuConfiguration?) -> Void
  ) {
    guard let url = elementInfo.linkURL else {
      completionHandler(nil)
      return
    }
    let configuration = UIContextMenuConfiguration(
      identifier: nil,
      previewProvider: nil
    ) { [weak self] _ in
      let openInNewTab = UIAction(
        title: "Open in New Tab",
        image: UIImage(systemName: "plus.square.on.square")
      ) { _ in
        self?.handleNewTabRequest(url: url)
      }
      let copyLink = UIAction(
        title: "Copy Link",
        image: UIImage(systemName: "doc.on.doc")
      ) { _ in
        UIPasteboard.general.string = url.absoluteString
      }
      return UIMenu(children: [openInNewTab, copyLink])
    }
    completionHandler(configuration)
  }

  /// Shows `window.alert(message)` as a native alert. Without this WebKit
  /// silently dismisses the dialog and `alert()` returns immediately.
  func webView(
    _ webView: WKWebView,
    runJavaScriptAlertPanelWithMessage message: String,
    initiatedByFrame frame: WKFrameInfo,
    completionHandler: @escaping () -> Void
  ) {
    presentJavaScriptDialog(
      message: message,
      frame: frame,
      defaultValue: (),
      completionHandler: { _ in completionHandler() }
    ) { alert, completion in
      alert.addAction(UIAlertAction(title: "OK", style: .default) { _ in
        completion.resolve(())
      })
    }
  }

  /// Shows `window.confirm(message)` as a native alert with Cancel/OK, so a
  /// destructive button guarded by `confirm()` no longer gets a silent `false`.
  func webView(
    _ webView: WKWebView,
    runJavaScriptConfirmPanelWithMessage message: String,
    initiatedByFrame frame: WKFrameInfo,
    completionHandler: @escaping (Bool) -> Void
  ) {
    presentJavaScriptDialog(
      message: message,
      frame: frame,
      defaultValue: false,
      completionHandler: completionHandler
    ) { alert, completion in
      alert.addAction(UIAlertAction(title: "Cancel", style: .cancel) { _ in
        completion.resolve(false)
      })
      alert.addAction(UIAlertAction(title: "OK", style: .default) { _ in
        completion.resolve(true)
      })
    }
  }

  /// Shows `window.prompt(prompt, defaultText)` as a native alert with a text
  /// field, so interactive admin panels that ask for a value keep working.
  func webView(
    _ webView: WKWebView,
    runJavaScriptTextInputPanelWithPrompt prompt: String,
    defaultText: String?,
    initiatedByFrame frame: WKFrameInfo,
    completionHandler: @escaping (String?) -> Void
  ) {
    presentJavaScriptDialog(
      message: prompt,
      frame: frame,
      defaultValue: nil as String?,
      completionHandler: completionHandler
    ) { alert, completion in
      alert.addTextField { textField in
        textField.text = defaultText
      }
      alert.addAction(UIAlertAction(title: "Cancel", style: .cancel) { _ in
        completion.resolve(nil)
      })
      alert.addAction(UIAlertAction(title: "OK", style: .default) { [weak alert] _ in
        completion.resolve(alert?.textFields?.first?.text)
      })
    }
  }

  /// The origin to show as the dialog title: the frame's host, or a generic
  /// label when the frame has no URL yet (e.g. `about:blank`).
  static func dialogTitle(for frame: WKFrameInfo) -> String {
    dialogTitle(forHost: frame.request.url?.host)
  }

  static func dialogTitle(forHost host: String?) -> String {
    host ?? "Page"
  }

  /// Shared presentation flow for `alert`, `confirm`, and `prompt`: wraps the
  /// WebKit completion in a resolve-once guard with a safe `defaultValue`,
  /// builds the `UIAlertController` with the frame's host title, lets the
  /// caller attach actions/fields, and presents it — or resolves with
  /// `defaultValue` immediately if no controller can present.
  ///
  /// WebKit raises an uncatchable `NSInternalInconsistencyException` if a JS
  /// dialog's completion handler is never called, so every path — including
  /// "the web view is not in a window" or a silently dropped `present` — must
  /// resolve it exactly once.
  private func presentJavaScriptDialog<Value>(
    message: String,
    frame: WKFrameInfo,
    defaultValue: Value,
    completionHandler: @escaping (Value) -> Void,
    configure: (UIAlertController, JavaScriptDialogCompletion<Value>) -> Void
  ) {
    let completion = JavaScriptDialogCompletion(defaultValue: defaultValue, completionHandler)
    let alert = UIAlertController(
      title: Self.dialogTitle(for: frame),
      message: message,
      preferredStyle: .alert
    )
    configure(alert, completion)
    guard let presenter = topmostViewController() else {
      completion.resolve(defaultValue)
      return
    }
    presenter.present(alert, animated: true)
  }

  /// The topmost controller that can present an alert, walking any controllers
  /// already presented on the web view's window.
  private func topmostViewController() -> UIViewController? {
    var controller = webView.window?.rootViewController
    while let presented = controller?.presentedViewController {
      controller = presented
    }
    return controller
  }
}

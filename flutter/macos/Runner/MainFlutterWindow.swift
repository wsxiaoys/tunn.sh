import Cocoa
import FlutterMacOS

class MainFlutterWindow: NSWindow {
  private let networkPathMonitor = TunnNetworkPathMonitor()

  override func awakeFromNib() {
    let flutterViewController = FlutterViewController()
    let windowFrame = self.frame
    self.contentViewController = flutterViewController
    self.setFrame(windowFrame, display: true)

    RegisterGeneratedPlugins(registry: flutterViewController)
    networkPathMonitor.register(binaryMessenger: flutterViewController.engine.binaryMessenger)

    // `sh.tunn/external_url` (`lib/core/platform/external_url_opener.dart`):
    // hands a tapped terminal link to the default browser. Only http/https.
    let externalUrlChannel = FlutterMethodChannel(
      name: "sh.tunn/external_url",
      binaryMessenger: flutterViewController.engine.binaryMessenger
    )
    externalUrlChannel.setMethodCallHandler { call, result in
      guard call.method == "open" else {
        result(FlutterMethodNotImplemented)
        return
      }
      guard let args = call.arguments as? [String: Any],
        let raw = args["url"] as? String,
        let url = URL(string: raw),
        let scheme = url.scheme?.lowercased(),
        scheme == "http" || scheme == "https"
      else {
        result(false)
        return
      }
      result(NSWorkspace.shared.open(url))
    }

    super.awakeFromNib()
  }
}

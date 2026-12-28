import Cocoa
import FlutterMacOS

class MainFlutterWindow: NSWindow {
  private let networkPathMonitor = TunnNetworkPathMonitor()
  private let externalUrlBridge = TunnExternalUrlBridge()
  private let keyBridge = TunnKeyBridge()

  override func awakeFromNib() {
    let flutterViewController = FlutterViewController()
    let windowFrame = self.frame
    self.contentViewController = flutterViewController
    self.setFrame(windowFrame, display: true)

    RegisterGeneratedPlugins(registry: flutterViewController)
    networkPathMonitor.register(binaryMessenger: flutterViewController.engine.binaryMessenger)
    TunnExternalUrlHostApiSetup.setUp(
      binaryMessenger: flutterViewController.engine.binaryMessenger,
      api: externalUrlBridge
    )
    keyBridge.register(binaryMessenger: flutterViewController.engine.binaryMessenger)
    TunnHardwareLibtunnCallbacks.register()

    super.awakeFromNib()
  }
}

private final class TunnExternalUrlBridge: TunnExternalUrlHostApi {
  func open(url raw: String) async throws -> Bool {
    guard let url = URL(string: raw),
      let scheme = url.scheme?.lowercased(),
      scheme == "http" || scheme == "https"
    else {
      return false
    }
    return NSWorkspace.shared.open(url)
  }
}

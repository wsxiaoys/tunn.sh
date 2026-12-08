import Cocoa
import FlutterMacOS

class MainFlutterWindow: NSWindow {
  private var hasPositioned = false
  private let networkPathMonitor = TunnNetworkPathMonitor()

  override func awakeFromNib() {
    let flutterViewController = FlutterViewController()
    self.contentViewController = flutterViewController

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

    // Scratch desktop target: present the app at an iPhone's logical size so
    // the mobile layout is what gets tested. (iPhone 15/16: 393 x 852 pt.)
    self.isRestorable = false
    _ = self.setFrameAutosaveName("")
    self.styleMask.remove(.resizable)
    applyPhoneSize()

    // macOS restores the saved frame during ordering, after awakeFromNib, so
    // pin it again the first time the window becomes key.
    NotificationCenter.default.addObserver(
      forName: NSWindow.didBecomeKeyNotification,
      object: self,
      queue: .main
    ) { [weak self] _ in
      guard let self, !self.hasPositioned else { return }
      self.hasPositioned = true
      self.applyPhoneSize()
    }
  }

  /// The primary display is the one whose frame origin is (0, 0); fall back to
  /// the first screen. (`NSScreen.main` follows the active screen instead.)
  private var primaryScreen: NSScreen? {
    NSScreen.screens.first { $0.frame.origin == .zero } ?? NSScreen.screens.first
  }

  private func applyPhoneSize() {
    let phoneContentSize = NSSize(width: 393, height: 852)
    self.setContentSize(phoneContentSize)
    let phoneFrameSize = self.frameRect(
      forContentRect: NSRect(origin: .zero, size: phoneContentSize)
    ).size
    self.minSize = phoneFrameSize
    self.maxSize = phoneFrameSize
    self.title = "tunn.sh · iPhone 15 (393 x 852)"

    if let visible = primaryScreen?.visibleFrame {
      let frameSize = self.frame.size
      self.setFrame(
        NSRect(
          x: visible.midX - frameSize.width / 2,
          y: visible.midY - frameSize.height / 2,
          width: frameSize.width,
          height: frameSize.height
        ),
        display: true
      )
    } else {
      self.center()
    }
  }
}

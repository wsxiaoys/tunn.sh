import Flutter
import UIKit

/// Native iOS 16+ `UIPasteControl` exposed to Flutter as a lightweight
/// platform view for the terminal keyboard toolbar's Paste key.
///
/// Tapping `UIPasteControl` grants iOS's user-initiated paste entitlement
/// directly, bypassing the system "Allow Paste" confirmation dialog without
/// eagerly touching `UIPasteboard.general`.
enum TunnPasteControl {
  /// The factory id requested by Flutter's `UiKitView`.
  static let viewType = "sh.tunn/paste_control"

  /// Per-view method channel name for paste delivery and live style sync.
  static func channelName(for viewId: Int64) -> String {
    "\(viewType)/\(viewId)"
  }

  /// Registers the platform view factory on the engine behind `registry`.
  static func register(with registry: FlutterPluginRegistry) {
    guard let registrar = registry.registrar(forPlugin: "TunnPasteControl") else {
      return
    }
    registrar.register(
      TunnPasteControlFactory(messenger: registrar.messenger()),
      withId: viewType
    )
  }
}

/// Visual tokens mirrored from Flutter's `TerminalKeyboardBar` keycap styling.
struct TunnPasteControlStyle: Equatable {
  static let defaultForegroundARGB: UInt32 = 0xFFE4E4E4
  static let defaultBackgroundARGB: UInt32 = 0xFF262626
  static let defaultCornerRadius: CGFloat = 7.0

  let foregroundARGB: UInt32
  let backgroundARGB: UInt32
  let cornerRadius: CGFloat
  let isDark: Bool

  var foregroundColor: UIColor {
    Self.color(fromARGB: foregroundARGB)
  }

  var backgroundColor: UIColor {
    Self.color(fromARGB: backgroundARGB)
  }

  static func parse(from arguments: Any?) -> TunnPasteControlStyle {
    let params = arguments as? [String: Any] ?? [:]
    let fg = (params["foregroundColor"] as? NSNumber)?.uint32Value ?? defaultForegroundARGB
    let bg = (params["backgroundColor"] as? NSNumber)?.uint32Value ?? defaultBackgroundARGB
    let rawRadius = (params["cornerRadius"] as? NSNumber)?.doubleValue
    let radius = CGFloat(max(0.0, rawRadius ?? Double(defaultCornerRadius)))
    let isDark = (params["isDark"] as? Bool) ?? true
    return TunnPasteControlStyle(
      foregroundARGB: fg,
      backgroundARGB: bg,
      cornerRadius: radius,
      isDark: isDark
    )
  }

  static func color(fromARGB argb: UInt32) -> UIColor {
    let a = CGFloat((argb >> 24) & 0xFF) / 255.0
    let r = CGFloat((argb >> 16) & 0xFF) / 255.0
    let g = CGFloat((argb >> 8) & 0xFF) / 255.0
    let b = CGFloat(argb & 0xFF) / 255.0
    return UIColor(red: r, green: g, blue: b, alpha: a)
  }
}

/// Extracts plain text exclusively from `NSItemProvider`s handed to
/// `paste(itemProviders:)` so `UIPasteboard.general` is never polled eagerly.
enum TunnPasteItemExtractor {
  static func extractPlainText(
    from itemProviders: [NSItemProvider],
    completion: @escaping (String?) -> Void
  ) {
    let deliverOnMain: (String?) -> Void = { value in
      if Thread.isMainThread {
        completion(value)
      } else {
        DispatchQueue.main.async {
          completion(value)
        }
      }
    }

    guard let provider = itemProviders.first(where: { $0.canLoadObject(ofClass: NSString.self) }) else {
      deliverOnMain(nil)
      return
    }

    _ = provider.loadObject(ofClass: NSString.self) { object, error in
      guard error == nil else {
        DispatchQueue.main.async {
          completion(nil)
        }
        return
      }
      let rawText: String?
      if let text = object as? String {
        rawText = text
      } else if let nsText = object as? NSString {
        rawText = nsText as String
      } else {
        rawText = nil
      }
      let result = (rawText?.isEmpty == false) ? rawText : nil
      DispatchQueue.main.async {
        completion(result)
      }
    }
  }
}

/// Container `UIView` hosting `UIPasteControl` (iOS 16+) and acting as its
/// `UIPasteConfigurationSupporting` target.
///
/// Explicitly refuses first responder so tapping Paste never steals focus from
/// Flutter's terminal text input or dismisses the iOS soft keyboard.
final class TunnPasteControlContainerView: UIView {
  override var canBecomeFirstResponder: Bool { false }

  var onPasteText: ((String?) -> Void)?
  var onFallbackPasteRequested: (() -> Void)?

  private(set) var style: TunnPasteControlStyle
  private(set) var controlView: UIView?

  init(frame: CGRect, style: TunnPasteControlStyle) {
    self.style = style
    super.init(frame: frame)
    isOpaque = false
    backgroundColor = .clear
    autoresizingMask = [.flexibleWidth, .flexibleHeight]
    pasteConfiguration = UIPasteConfiguration(forAccepting: NSString.self)
    applyStyle(style, forceRebuild: true)
  }

  @available(*, unavailable)
  required init?(coder: NSCoder) {
    fatalError("init(coder:) has not been implemented")
  }

  func applyStyle(_ newStyle: TunnPasteControlStyle, forceRebuild: Bool = false) {
    guard forceRebuild || newStyle != style else {
      return
    }
    style = newStyle
    overrideUserInterfaceStyle = newStyle.isDark ? .dark : .light

    clearCurrentControl()

    if #available(iOS 16.0, *) {
      let config = UIPasteControl.Configuration()
      config.displayMode = .iconOnly
      config.cornerStyle = .fixed
      config.cornerRadius = newStyle.cornerRadius
      config.baseForegroundColor = newStyle.foregroundColor
      config.baseBackgroundColor = newStyle.backgroundColor

      let control = UIPasteControl(configuration: config)
      control.target = self
      control.frame = bounds
      control.autoresizingMask = [.flexibleWidth, .flexibleHeight]
      addSubview(control)
      controlView = control
    } else {
      let button = UIButton(type: .system)
      button.setImage(UIImage(systemName: "doc.on.clipboard"), for: .normal)
      button.accessibilityLabel = "Paste"
      button.tintColor = newStyle.foregroundColor
      button.backgroundColor = newStyle.backgroundColor
      button.layer.cornerRadius = newStyle.cornerRadius
      button.clipsToBounds = true
      button.frame = bounds
      button.autoresizingMask = [.flexibleWidth, .flexibleHeight]
      button.addTarget(self, action: #selector(handleFallbackTap), for: .touchUpInside)
      addSubview(button)
      controlView = button
    }
  }

  override func layoutSubviews() {
    super.layoutSubviews()
    controlView?.frame = bounds
  }

  override func paste(itemProviders: [NSItemProvider]) {
    TunnPasteItemExtractor.extractPlainText(from: itemProviders) { [weak self] text in
      self?.onPasteText?(text)
    }
  }

  func detach() {
    onPasteText = nil
    onFallbackPasteRequested = nil
    clearCurrentControl()
  }

  private func clearCurrentControl() {
    if let existing = controlView {
      if #available(iOS 16.0, *), let pasteControl = existing as? UIPasteControl {
        pasteControl.target = nil
      }
      existing.removeFromSuperview()
      controlView = nil
    }
  }

  @objc private func handleFallbackTap() {
    onFallbackPasteRequested?()
  }
}

/// Creates one `TunnPasteControlPlatformView` per Flutter `UiKitView` mount.
final class TunnPasteControlFactory: NSObject, FlutterPlatformViewFactory {
  private let messenger: FlutterBinaryMessenger

  init(messenger: FlutterBinaryMessenger) {
    self.messenger = messenger
    super.init()
  }

  func create(
    withFrame frame: CGRect,
    viewIdentifier viewId: Int64,
    arguments args: Any?
  ) -> FlutterPlatformView {
    TunnPasteControlPlatformView(
      frame: frame,
      viewId: viewId,
      arguments: args,
      messenger: messenger
    )
  }

  func createArgsCodec() -> FlutterMessageCodec & NSObjectProtocol {
    FlutterStandardMessageCodec.sharedInstance()
  }
}

/// Owns the `TunnPasteControlContainerView` and its per-view method channel.
final class TunnPasteControlPlatformView: NSObject, FlutterPlatformView {
  private let containerView: TunnPasteControlContainerView
  private let channel: FlutterMethodChannel

  init(
    frame: CGRect,
    viewId: Int64,
    arguments: Any?,
    messenger: FlutterBinaryMessenger
  ) {
    let style = TunnPasteControlStyle.parse(from: arguments)
    containerView = TunnPasteControlContainerView(frame: frame, style: style)
    channel = FlutterMethodChannel(
      name: TunnPasteControl.channelName(for: viewId),
      binaryMessenger: messenger
    )
    super.init()

    containerView.onPasteText = { [weak self] text in
      self?.channel.invokeMethod("onPaste", arguments: text)
    }
    containerView.onFallbackPasteRequested = { [weak self] in
      self?.channel.invokeMethod("onFallbackPaste", arguments: nil)
    }
    channel.setMethodCallHandler { [weak self] call, result in
      guard let self else {
        result(nil)
        return
      }
      switch call.method {
      case "updateStyle":
        let updated = TunnPasteControlStyle.parse(from: call.arguments)
        self.containerView.applyStyle(updated)
        result(nil)
      default:
        result(FlutterMethodNotImplemented)
      }
    }
  }

  deinit {
    channel.setMethodCallHandler(nil)
    containerView.detach()
  }

  func view() -> UIView {
    containerView
  }
}

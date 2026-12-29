import UIKit
import XCTest

@MainActor
final class TunnPasteControlViewTests: XCTestCase {
  func testStyleParseDecodesARGBRadiusAndDarkMode() {
    let style = TunnPasteControlStyle.parse(from: [
      "foregroundColor": NSNumber(value: UInt32(0xFFCDD6F4)),
      "backgroundColor": NSNumber(value: UInt32(0xFF313244)),
      "cornerRadius": NSNumber(value: 7.0),
      "isDark": false,
    ])

    XCTAssertEqual(style.foregroundARGB, 0xFFCDD6F4)
    XCTAssertEqual(style.backgroundARGB, 0xFF313244)
    XCTAssertEqual(style.cornerRadius, 7.0, accuracy: 0.001)
    XCTAssertFalse(style.isDark)

    var r: CGFloat = 0
    var g: CGFloat = 0
    var b: CGFloat = 0
    var a: CGFloat = 0
    XCTAssertTrue(style.foregroundColor.getRed(&r, green: &g, blue: &b, alpha: &a))
    XCTAssertEqual(r, 0xCD / 255.0, accuracy: 0.001)
    XCTAssertEqual(g, 0xD6 / 255.0, accuracy: 0.001)
    XCTAssertEqual(b, 0xF4 / 255.0, accuracy: 0.001)
    XCTAssertEqual(a, 1.0, accuracy: 0.001)
  }

  func testStyleParseFallsBackCleanlyOnMissingOrNegativeValues() {
    let style = TunnPasteControlStyle.parse(from: [
      "cornerRadius": NSNumber(value: -4.0),
    ])
    XCTAssertEqual(style.foregroundARGB, TunnPasteControlStyle.defaultForegroundARGB)
    XCTAssertEqual(style.backgroundARGB, TunnPasteControlStyle.defaultBackgroundARGB)
    XCTAssertEqual(style.cornerRadius, 0.0, accuracy: 0.001)
    XCTAssertTrue(style.isDark)
  }

  func testContainerRefusesFirstResponderAndConfiguresPasteControl() {
    let initialStyle = TunnPasteControlStyle(
      foregroundARGB: 0xFFE4E4E4,
      backgroundARGB: 0xFF262626,
      cornerRadius: 7.0,
      isDark: true
    )
    let container = TunnPasteControlContainerView(
      frame: CGRect(x: 0, y: 0, width: 42, height: 34),
      style: initialStyle
    )

    XCTAssertFalse(container.canBecomeFirstResponder)
    XCTAssertEqual(container.overrideUserInterfaceStyle, .dark)
    XCTAssertNotNil(container.pasteConfiguration)
    XCTAssertTrue(container.canPaste([NSItemProvider(object: "hello" as NSString)]))

    if #available(iOS 16.0, *) {
      let pasteControl = container.controlView as? UIPasteControl
      XCTAssertNotNil(pasteControl)
      XCTAssertEqual(pasteControl?.configuration.displayMode, .iconOnly)
      XCTAssertEqual(pasteControl?.configuration.cornerStyle, .fixed)
      XCTAssertEqual(pasteControl?.configuration.cornerRadius ?? -1, 7.0, accuracy: 0.001)
      XCTAssertTrue(pasteControl?.target === container)
      XCTAssertEqual(pasteControl?.frame, container.bounds)
    }
  }

  func testApplyStyleRebuildsPasteControlWhenThemeChanges() {
    let darkStyle = TunnPasteControlStyle(
      foregroundARGB: 0xFFE4E4E4,
      backgroundARGB: 0xFF262626,
      cornerRadius: 7.0,
      isDark: true
    )
    let lightStyle = TunnPasteControlStyle(
      foregroundARGB: 0xFF1F1F1F,
      backgroundARGB: 0xFFFFFFFF,
      cornerRadius: 7.0,
      isDark: false
    )
    let container = TunnPasteControlContainerView(
      frame: CGRect(x: 0, y: 0, width: 42, height: 34),
      style: darkStyle
    )
    let firstControl = container.controlView

    // Identical style is a no-op (no unnecessary UIPasteControl churn).
    container.applyStyle(darkStyle)
    XCTAssertTrue(container.controlView === firstControl)

    // Switching brightness/palette rebuilds UIPasteControl with new tokens.
    container.applyStyle(lightStyle)
    XCTAssertFalse(container.controlView === firstControl)
    XCTAssertEqual(container.overrideUserInterfaceStyle, .light)
    XCTAssertEqual(container.subviews.count, 1)
    if #available(iOS 16.0, *) {
      let pasteControl = container.controlView as? UIPasteControl
      XCTAssertNotNil(pasteControl)
      XCTAssertTrue(pasteControl?.target === container)
    }
  }

  func testPasteItemProvidersDeliversPlainTextPreservingWhitespace() {
    let container = TunnPasteControlContainerView(
      frame: CGRect(x: 0, y: 0, width: 42, height: 34),
      style: TunnPasteControlStyle.parse(from: nil)
    )
    let exp = expectation(description: "delivers pasted text")
    var received: String?
    container.onPasteText = { text in
      received = text
      exp.fulfill()
    }

    container.paste(itemProviders: [NSItemProvider(object: "  echo hello\n" as NSString)])
    wait(for: [exp], timeout: 2.0)
    XCTAssertEqual(received, "  echo hello\n")
  }

  func testPasteItemProvidersEmptyAndNonTextDeliverNilWithoutCrashing() {
    let container = TunnPasteControlContainerView(
      frame: CGRect(x: 0, y: 0, width: 42, height: 34),
      style: TunnPasteControlStyle.parse(from: nil)
    )

    // Empty itemProviders list
    let emptyExp = expectation(description: "empty providers")
    var emptyResult: String? = "sentinel"
    container.onPasteText = { text in
      emptyResult = text
      emptyExp.fulfill()
    }
    container.paste(itemProviders: [])
    wait(for: [emptyExp], timeout: 2.0)
    XCTAssertNil(emptyResult)

    // Non-text itemProvider (UIImage)
    let imageExp = expectation(description: "non-text provider")
    var imageResult: String? = "sentinel"
    container.onPasteText = { text in
      imageResult = text
      imageExp.fulfill()
    }
    let renderer = UIGraphicsImageRenderer(size: CGSize(width: 2, height: 2))
    let image = renderer.image { ctx in
      UIColor.red.setFill()
      ctx.fill(CGRect(x: 0, y: 0, width: 2, height: 2))
    }
    container.paste(itemProviders: [NSItemProvider(object: image)])
    wait(for: [imageExp], timeout: 2.0)
    XCTAssertNil(imageResult)

    // Empty string provider
    let blankExp = expectation(description: "empty string provider")
    var blankResult: String? = "sentinel"
    container.onPasteText = { text in
      blankResult = text
      blankExp.fulfill()
    }
    container.paste(itemProviders: [NSItemProvider(object: "" as NSString)])
    wait(for: [blankExp], timeout: 2.0)
    XCTAssertNil(blankResult)
  }

  func testDetachClearsCallbacksAndControlTarget() {
    let container = TunnPasteControlContainerView(
      frame: CGRect(x: 0, y: 0, width: 42, height: 34),
      style: TunnPasteControlStyle.parse(from: nil)
    )
    container.onPasteText = { _ in XCTFail("Should not fire after detach") }
    container.detach()
    XCTAssertNil(container.controlView)
    XCTAssertNil(container.onPasteText)
    XCTAssertTrue(container.subviews.isEmpty)
  }

  func testChannelNameIncludesViewId() {
    XCTAssertEqual(TunnPasteControl.channelName(for: 42), "sh.tunn/paste_control/42")
  }

  func testLayoutSubviewsResizesControlFromZeroFrame() {
    let container = TunnPasteControlContainerView(
      frame: .zero,
      style: TunnPasteControlStyle.parse(from: nil)
    )
    container.frame = CGRect(x: 0, y: 0, width: 42, height: 34)
    container.layoutSubviews()
    XCTAssertEqual(container.controlView?.frame, CGRect(x: 0, y: 0, width: 42, height: 34))
  }

  func testPasteItemProvidersSkipsNonTextToFindFirstPlainTextProvider() {
    let container = TunnPasteControlContainerView(
      frame: CGRect(x: 0, y: 0, width: 42, height: 34),
      style: TunnPasteControlStyle.parse(from: nil)
    )
    let renderer = UIGraphicsImageRenderer(size: CGSize(width: 2, height: 2))
    let image = renderer.image { ctx in
      UIColor.blue.setFill()
      ctx.fill(CGRect(x: 0, y: 0, width: 2, height: 2))
    }
    let exp = expectation(description: "finds text after non-text provider")
    var received: String?
    container.onPasteText = { text in
      received = text
      exp.fulfill()
    }
    container.paste(itemProviders: [
      NSItemProvider(object: image),
      NSItemProvider(object: "git status" as NSString),
    ])
    wait(for: [exp], timeout: 2.0)
    XCTAssertEqual(received, "git status")
  }
}

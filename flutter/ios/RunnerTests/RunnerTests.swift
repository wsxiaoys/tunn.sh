import Flutter
import UIKit
import XCTest

@testable import Runner

class RunnerTests: XCTestCase {
  func testBrowserSchemeDecisionAllowsWebSchemes() {
    for scheme in ["http", "https", "HTTP", "HTTPS", "about", "data", "blob", "javascript"] {
      XCTAssertEqual(
        TunnBrowserPlatformView.schemeDecision(forScheme: scheme),
        .allowInWebView,
        "Expected \(scheme) to load in WebView"
      )
    }
    XCTAssertEqual(
      TunnBrowserPlatformView.schemeDecision(forScheme: nil),
      .allowInWebView,
      "Expected nil scheme to let WebKit decide"
    )
  }

  func testBrowserSchemeDecisionOpensAllowlistedExternalSchemes() {
    for scheme in ["mailto", "tel", "sms", "MAILTO", "Tel", "SMS"] {
      XCTAssertEqual(
        TunnBrowserPlatformView.schemeDecision(forScheme: scheme),
        .openExternally,
        "Expected \(scheme) to open externally"
      )
    }
  }

  func testBrowserSchemeDecisionBlocksOtherSchemes() {
    for scheme in ["file", "facetime", "itms-apps", "intent", "custom", ""] {
      XCTAssertEqual(
        TunnBrowserPlatformView.schemeDecision(forScheme: scheme),
        .block,
        "Expected \(scheme) to be blocked"
      )
    }
  }

  func testJavaScriptDialogCompletionResolvesAtMostOnce() {
    var received: [Bool] = []
    var completion: JavaScriptDialogCompletion<Bool>? = JavaScriptDialogCompletion(
      defaultValue: false
    ) { value in
      received.append(value)
    }
    completion?.resolve(true)
    completion?.resolve(false)
    completion = nil
    XCTAssertEqual(received, [true])
  }

  func testJavaScriptDialogCompletionResolvesDefaultOnDeinit() {
    var received: [String?] = []
    var completion: JavaScriptDialogCompletion<String?>? = JavaScriptDialogCompletion(
      defaultValue: nil
    ) { value in
      received.append(value)
    }
    XCTAssertNotNil(completion)
    XCTAssertTrue(received.isEmpty)
    completion = nil
    XCTAssertEqual(received.count, 1)
    XCTAssertNil(received[0])
  }
}

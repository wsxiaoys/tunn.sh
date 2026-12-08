import Foundation
import XCTest

final class LiveActivityTests: XCTestCase {
  func testDisplayPriorityAndCopyForEveryUrgencyState() {
    let working = TunnLiveActivityDisplay.from(working: 2, blocked: 0, error: 0, done: 0)
    XCTAssertEqual(working.urgency, .working)
    XCTAssertEqual(working.headline, "2 working")
    XCTAssertEqual(working.subtitle, "Agents running · Tap for Inbox")
    XCTAssertNil(working.pillLabel)
    XCTAssertEqual(working.compactText, "2")
    XCTAssertEqual(working.minimalText, "2")

    let blocked = TunnLiveActivityDisplay.from(working: 2, blocked: 1, error: 0, done: 0)
    XCTAssertEqual(blocked.urgency, .blocked)
    XCTAssertEqual(blocked.headline, "1 blocked · 2 working")
    XCTAssertEqual(blocked.subtitle, "Input needed · Tap to open Inbox")
    XCTAssertEqual(blocked.pillLabel, "Blocked")
    XCTAssertEqual(blocked.compactText, "1!")
    XCTAssertEqual(blocked.minimalText, "1!")

    let blockedOnly = TunnLiveActivityDisplay.from(working: 0, blocked: 3, error: 0, done: 1)
    XCTAssertEqual(blockedOnly.urgency, .blocked)
    XCTAssertEqual(blockedOnly.headline, "3 blocked")
    XCTAssertEqual(blockedOnly.compactText, "3!")
    XCTAssertEqual(blockedOnly.minimalText, "3!")

    let errorAll = TunnLiveActivityDisplay.from(working: 2, blocked: 1, error: 1, done: 0)
    XCTAssertEqual(errorAll.urgency, .error)
    XCTAssertEqual(errorAll.headline, "1 error · 1 blocked · 2 working")
    XCTAssertEqual(errorAll.subtitle, "Attention required · Tap for Inbox")
    XCTAssertEqual(errorAll.pillLabel, "Error")
    XCTAssertEqual(errorAll.compactText, "1×")
    XCTAssertEqual(errorAll.minimalText, "!")

    let done = TunnLiveActivityDisplay.from(working: 0, blocked: 0, error: 0, done: 1)
    XCTAssertEqual(done.urgency, .done)
    XCTAssertEqual(done.headline, "All done")
    XCTAssertEqual(done.subtitle, "No active agents")
    XCTAssertNil(done.pillLabel)
    XCTAssertEqual(done.compactText, "✓")
    XCTAssertEqual(done.minimalText, "✓")
  }

  func testCountsClampNegativesAndReportActiveState() {
    let clamped = TunnLiveActivityCounts(working: -2, blocked: -1, error: 0, done: -5)
    XCTAssertEqual(clamped, TunnLiveActivityCounts(working: 0, blocked: 0, error: 0, done: 0))
    XCTAssertFalse(clamped.isActive)

    let active = TunnLiveActivityCounts(working: 0, blocked: 1, error: 0, done: 0)
    XCTAssertTrue(active.isActive)
    XCTAssertEqual(TunnLiveActivityDisplay.from(active).urgency, .blocked)
  }

  func testLingerRemainingDelayCalculations() {
    let now = Date(timeIntervalSince1970: 1_770_000_000)

    // Already stale -> dismiss immediately (nil).
    XCTAssertNil(
      TunnLiveActivityLinger.remainingDelay(
        staleDate: now.addingTimeInterval(60),
        now: now,
        isStale: true
      )
    )

    // Past or exact staleDate -> dismiss immediately (nil).
    XCTAssertNil(
      TunnLiveActivityLinger.remainingDelay(
        staleDate: now.addingTimeInterval(-1),
        now: now,
        isStale: false
      )
    )
    XCTAssertNil(
      TunnLiveActivityLinger.remainingDelay(
        staleDate: now,
        now: now,
        isStale: false
      )
    )

    // Nil staleDate -> full default linger interval.
    XCTAssertEqual(
      TunnLiveActivityLinger.remainingDelay(
        staleDate: nil,
        now: now,
        isStale: false
      ),
      TunnLiveActivityLinger.defaultInterval
    )

    // Future staleDate within maxInterval -> exact remaining seconds.
    XCTAssertEqual(
      TunnLiveActivityLinger.remainingDelay(
        staleDate: now.addingTimeInterval(35),
        now: now,
        isStale: false
      ),
      35
    )

    // Future staleDate beyond maxInterval -> capped at maxInterval.
    XCTAssertEqual(
      TunnLiveActivityLinger.remainingDelay(
        staleDate: now.addingTimeInterval(900),
        now: now,
        isStale: false
      ),
      TunnLiveActivityLinger.defaultInterval
    )
  }

  func testPrimaryActivitySelectionPrefersActiveOverStale() {
    XCTAssertNil(TunnLiveActivitySelection.selectPrimaryID(from: [], preferredID: nil))

    let stale = TunnLiveActivityCandidate(id: "stale-1", isStale: true, isContentActive: false)
    let activeDone = TunnLiveActivityCandidate(id: "done-1", isStale: false, isContentActive: false)
    let activeWorking1 = TunnLiveActivityCandidate(id: "work-1", isStale: false, isContentActive: true)
    let activeWorking2 = TunnLiveActivityCandidate(id: "work-2", isStale: false, isContentActive: true)

    // Never keep a stale preferredID when an active activity exists.
    XCTAssertEqual(
      TunnLiveActivitySelection.selectPrimaryID(from: [activeDone, stale], preferredID: "stale-1"),
      "done-1"
    )
    // Prefer active+working (rank 2) over active+done (rank 1) and stale (rank 0).
    XCTAssertEqual(
      TunnLiveActivitySelection.selectPrimaryID(
        from: [activeWorking1, activeDone, stale],
        preferredID: "done-1"
      ),
      "work-1"
    )
    // Keep preferredID when it matches the highest rank present.
    XCTAssertEqual(
      TunnLiveActivitySelection.selectPrimaryID(
        from: [activeWorking1, activeWorking2],
        preferredID: "work-1"
      ),
      "work-1"
    )
    // Without a matching top-rank preferredID, pick the newest (last) top-rank candidate.
    XCTAssertEqual(
      TunnLiveActivitySelection.selectPrimaryID(
        from: [activeWorking1, activeWorking2],
        preferredID: nil
      ),
      "work-2"
    )
  }

  #if canImport(ActivityKit) && os(iOS)
  @available(iOS 16.2, *)
  func testContentStateCodableMatchesApnsContract() throws {
    let json = #"{"working":2,"blocked":1,"error":0,"done":3}"#
    let decoded = try JSONDecoder().decode(
      TunnAgentsAttributes.ContentState.self,
      from: Data(json.utf8)
    )
    XCTAssertEqual(
      decoded,
      TunnAgentsAttributes.ContentState(working: 2, blocked: 1, error: 0, done: 3)
    )
    XCTAssertTrue(decoded.isActive)
    XCTAssertEqual(decoded.display.headline, "1 blocked · 2 working")
  }
  #endif
}

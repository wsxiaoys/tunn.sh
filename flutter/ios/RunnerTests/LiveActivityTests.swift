import Foundation
import XCTest

final class LiveActivityTests: XCTestCase {
  func testDynamicIslandCompactMinimalAndPillLabels() {
    let working = TunnLiveActivityDisplay.from(working: 2, blocked: 0, error: 0, done: 0)
    XCTAssertNil(working.pillLabel)
    XCTAssertEqual(working.compactText, "2")
    XCTAssertEqual(working.minimalText, "2")
    XCTAssertEqual(working.expandedTitle, "Agents running")

    let blocked = TunnLiveActivityDisplay.from(working: 2, blocked: 1, error: 0, done: 0)
    XCTAssertEqual(blocked.pillLabel, "Blocked")
    XCTAssertEqual(blocked.compactText, "1")
    XCTAssertEqual(blocked.minimalText, "1")
    XCTAssertEqual(blocked.expandedTitle, "Input needed")

    let errorAll = TunnLiveActivityDisplay.from(working: 2, blocked: 1, error: 1, done: 0)
    XCTAssertEqual(errorAll.pillLabel, "Error")
    XCTAssertEqual(errorAll.compactText, "1×")
    XCTAssertEqual(errorAll.minimalText, "!")
    XCTAssertEqual(errorAll.expandedTitle, "Attention required")

    let done = TunnLiveActivityDisplay.from(working: 0, blocked: 0, error: 0, done: 1)
    XCTAssertNil(done.pillLabel)
    XCTAssertEqual(done.compactText, "✓")
    XCTAssertEqual(done.minimalText, "✓")
    XCTAssertEqual(done.expandedTitle, "All done")
  }

  func testDisplayIncludesDoneAcrossUrgenciesWithoutMiddleDots() {
    let workingWithDone = TunnLiveActivityDisplay.from(working: 2, blocked: 0, error: 0, done: 3)
    XCTAssertEqual(workingWithDone.urgency, .working)
    XCTAssertEqual(workingWithDone.headline, "3 done  2 working")
    XCTAssertEqual(workingWithDone.subtitle, "Agents running, tap for Inbox")

    let blockedWithDone = TunnLiveActivityDisplay.from(working: 2, blocked: 1, error: 0, done: 3)
    XCTAssertEqual(blockedWithDone.urgency, .blocked)
    XCTAssertEqual(blockedWithDone.headline, "1 blocked  3 done  2 working")
    XCTAssertEqual(blockedWithDone.subtitle, "Input needed, tap for Inbox")

    let errorWithDone = TunnLiveActivityDisplay.from(working: 2, blocked: 1, error: 4, done: 3)
    XCTAssertEqual(errorWithDone.urgency, .error)
    XCTAssertEqual(errorWithDone.headline, "1 blocked  4 error  3 done  2 working")
    XCTAssertEqual(errorWithDone.subtitle, "Attention required, tap for Inbox")

    let allDone = TunnLiveActivityDisplay.from(working: 0, blocked: 0, error: 0, done: 3)
    XCTAssertEqual(allDone.urgency, .done)
    XCTAssertEqual(allDone.headline, "All done")
    XCTAssertEqual(allDone.subtitle, "No active agents")

    for display in [workingWithDone, blockedWithDone, errorWithDone, allDone] {
      XCTAssertFalse(display.headline.contains("·"), "headline must not contain middle dot: \(display.headline)")
      XCTAssertFalse(display.subtitle.contains("·"), "subtitle must not contain middle dot: \(display.subtitle)")
    }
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

  func testDeduplicationPlanDismissesEndedLeftoversAndDuplicates() {
    let endedOld = TunnLiveActivitySnapshot(id: "ended-1", state: .ended, isContentActive: true)
    let endedDone = TunnLiveActivitySnapshot(id: "ended-2", state: .ended, isContentActive: false)
    let dismissed = TunnLiveActivitySnapshot(id: "dismissed-1", state: .dismissed, isContentActive: false)
    let stale = TunnLiveActivitySnapshot(id: "stale-1", state: .stale, isContentActive: true)
    let activePrimary = TunnLiveActivitySnapshot(id: "active-1", state: .active, isContentActive: true)
    let activePushToStart = TunnLiveActivitySnapshot(id: "active-2", state: .active, isContentActive: true)

    // Only `.ended` and `.dismissed` activities: primary is nil, all `.ended`
    // leftovers must be dismissed, already `.dismissed` are skipped.
    let endedOnlyPlan = TunnLiveActivitySelection.planDeduplication(
      from: [endedOld, endedDone, dismissed],
      preferredID: "ended-1"
    )
    XCTAssertNil(endedOnlyPlan.primaryID)
    XCTAssertEqual(endedOnlyPlan.dismissIDs, ["ended-1", "ended-2"])

    // Mixed live + `.ended` + `.dismissed`: existing foreground primary is kept,
    // stray push-to-start, stale duplicate, and `.ended` leftover are all dismissed.
    let mixedPlan = TunnLiveActivitySelection.planDeduplication(
      from: [endedOld, stale, activePrimary, activePushToStart, dismissed],
      preferredID: "active-1"
    )
    XCTAssertEqual(mixedPlan.primaryID, "active-1")
    XCTAssertEqual(mixedPlan.dismissIDs, ["ended-1", "stale-1", "active-2"])

    // Without an existing primary (e.g. started in background), promote the newest
    // top-rank live activity and dismiss `.ended` leftovers.
    let backgroundPlan = TunnLiveActivitySelection.planDeduplication(
      from: [endedOld, activePushToStart],
      preferredID: nil
    )
    XCTAssertEqual(backgroundPlan.primaryID, "active-2")
    XCTAssertEqual(backgroundPlan.dismissIDs, ["ended-1"])
  }

  func testNeedsStartupCleanupDetectsEndedLeftoversAndDuplicateLiveActivities() {
    let active1 = TunnLiveActivitySnapshot(id: "active-1", state: .active, isContentActive: true)
    let active2 = TunnLiveActivitySnapshot(id: "active-2", state: .active, isContentActive: true)
    let stale1 = TunnLiveActivitySnapshot(id: "stale-1", state: .stale, isContentActive: false)
    let ended1 = TunnLiveActivitySnapshot(id: "ended-1", state: .ended, isContentActive: true)
    let dismissed1 = TunnLiveActivitySnapshot(id: "dismissed-1", state: .dismissed, isContentActive: false)

    XCTAssertFalse(TunnLiveActivitySelection.needsStartupCleanup([]))
    XCTAssertFalse(TunnLiveActivitySelection.needsStartupCleanup([active1]))
    XCTAssertFalse(TunnLiveActivitySelection.needsStartupCleanup([active1, dismissed1]))

    XCTAssertTrue(TunnLiveActivitySelection.needsStartupCleanup([ended1]))
    XCTAssertTrue(TunnLiveActivitySelection.needsStartupCleanup([active1, ended1]))
    XCTAssertTrue(TunnLiveActivitySelection.needsStartupCleanup([active1, active2]))
    XCTAssertTrue(TunnLiveActivitySelection.needsStartupCleanup([active1, stale1]))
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
    XCTAssertEqual(decoded.display.headline, "1 blocked  3 done  2 working")
  }
  #endif
}

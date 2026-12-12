import Cocoa
import FlutterMacOS
import Network
import Testing
@testable import tunn_sh

struct RunnerTests {
  @Test func networkPathMonitorMakeSnapshotPreservesRawFieldsAndPrimaryInterface() {
    let satisfied = TunnNetworkPathMonitor.makeSnapshot(
      isSatisfied: true,
      interfaces: [
        (name: "en0", type: .wifi),
        (name: "en1", type: .wiredEthernet),
      ],
      gateways: ["fe80::1%en0", "192.168.1.1"],
      isExpensive: false,
      isConstrained: true,
      isInitial: true
    )
    #expect(satisfied.status == .satisfied)
    #expect(satisfied.isInitial == true)
    #expect(satisfied.primaryInterface == "en0:wifi")
    #expect(satisfied.interfaces == ["en0:wifi", "en1:ethernet"])
    #expect(satisfied.gateways == ["fe80::1%en0", "192.168.1.1"])
    #expect(satisfied.isExpensive == false)
    #expect(satisfied.isConstrained == true)

    let unsatisfied = TunnNetworkPathMonitor.makeSnapshot(
      isSatisfied: false,
      interfaces: [(name: "en0", type: .wifi)],
      gateways: ["192.168.1.1"],
      isExpensive: true,
      isConstrained: true,
      isInitial: false
    )
    #expect(unsatisfied.status == .unsatisfied)
    #expect(unsatisfied.isInitial == false)
    #expect(unsatisfied.primaryInterface == nil)
    #expect(unsatisfied.interfaces.isEmpty)
    #expect(unsatisfied.gateways.isEmpty)
    #expect(unsatisfied.isExpensive == nil)
    #expect(unsatisfied.isConstrained == nil)
  }

  @Test func networkPathMonitorNextEmittableSnapshotMarksFirstInitialAndDedupsIdenticalRaw() {
    let monitor = TunnNetworkPathMonitor()
    let wifi = TunnNetworkPathMonitor.makeSnapshot(
      isSatisfied: true,
      interfaces: [(name: "en0", type: .wifi)],
      gateways: ["192.168.1.1"],
      isExpensive: false,
      isConstrained: false,
      isInitial: false
    )
    let ethernet = TunnNetworkPathMonitor.makeSnapshot(
      isSatisfied: true,
      interfaces: [(name: "en1", type: .wiredEthernet)],
      gateways: ["10.0.0.1"],
      isExpensive: false,
      isConstrained: false,
      isInitial: false
    )

    let first = monitor.nextEmittableSnapshot(for: wifi)
    #expect(first != nil)
    #expect(first?.isInitial == true)
    #expect(first?.primaryInterface == "en0:wifi")

    #expect(monitor.nextEmittableSnapshot(for: wifi) == nil)

    let second = monitor.nextEmittableSnapshot(for: ethernet)
    #expect(second != nil)
    #expect(second?.isInitial == false)
    #expect(second?.primaryInterface == "en1:ethernet")

    #expect(monitor.nextEmittableSnapshot(for: ethernet) == nil)
  }
}

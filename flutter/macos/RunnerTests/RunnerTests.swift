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
      isConstrained: true
    )
    #expect(satisfied.status == .satisfied)
    #expect(satisfied.primaryInterface == "en0:wifi")
    #expect(satisfied.interfaces == ["en0:wifi", "en1:ethernet"])
    #expect(satisfied.gateways == ["fe80::1%en0", "192.168.1.1"])
    #expect(satisfied.isExpensive == false)
    #expect(satisfied.isConstrained == true)
    #expect(satisfied.interfacesSnapshot == nil)

    let unsatisfied = TunnNetworkPathMonitor.makeSnapshot(
      isSatisfied: false,
      interfaces: [(name: "en0", type: .wifi)],
      gateways: ["192.168.1.1"],
      isExpensive: true,
      isConstrained: true
    )
    #expect(unsatisfied.status == .unsatisfied)
    #expect(unsatisfied.primaryInterface == nil)
    #expect(unsatisfied.interfaces.isEmpty)
    #expect(unsatisfied.gateways.isEmpty)
    #expect(unsatisfied.isExpensive == nil)
    #expect(unsatisfied.isConstrained == nil)
    #expect(unsatisfied.interfacesSnapshot == nil)
  }

  @Test func networkPathMonitorGenerationInvalidatesStaleCallbacks() {
    let monitor = TunnNetworkPathMonitor()
    let gen1 = monitor.advanceGeneration()
    #expect(monitor.isCurrentGeneration(gen1))

    let gen2 = monitor.advanceGeneration()
    #expect(!monitor.isCurrentGeneration(gen1))
    #expect(monitor.isCurrentGeneration(gen2))
  }
}

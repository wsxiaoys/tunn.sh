import CoreFoundation
import Darwin
import Foundation
import Network
import NetworkExtension
import os

// MARK: - libresolv helpers (linked via -lresolv)

@_silgen_name("res_9_ninit")
private func darwin_res_9_ninit(_ statp: UnsafeMutableRawPointer) -> Int32

@_silgen_name("res_9_getservers")
private func darwin_res_9_getservers(
  _ statp: UnsafeMutableRawPointer,
  _ set: UnsafeMutableRawPointer,
  _ cnt: Int32
) -> Int32

@_silgen_name("res_9_ndestroy")
private func darwin_res_9_ndestroy(_ statp: UnsafeMutableRawPointer)

// MARK: - C FFI helpers (declarations generated in TunnFfiBindings.g.swift)

private func consumeCString(_ ptr: UnsafeMutablePointer<CChar>?) -> String {
  guard let ptr = ptr else {
    return ""
  }
  defer { c_tunn_dial_free(ptr) }
  return String(cString: ptr)
}

private let tunnStatusCallbackTrampoline: TunnTunStatusCallback = { rawID, rawNode, rawStatus in
  let tunID = rawID.map { String(cString: $0) } ?? ""
  let node = rawNode.map { String(cString: $0) } ?? ""
  let status = rawStatus.map { String(cString: $0) } ?? ""
  PacketTunnelProvider.enqueueLiveStatus(tunID: tunID, node: node, status: status)
}

private struct CFFIPacketTunnelEngine: TunnPacketTunnelEngine {
  func networkConfig() -> String {
    consumeCString(c_tunn_tun_network_config())
  }

  func startJSON(fd: Int32, keyPEM: String, configJSON: String) -> String {
    consumeCString(c_tunn_tun_start_json(fd, keyPEM, configJSON))
  }

  func setExit(tunID: String, nodeName: String) -> String {
    consumeCString(c_tunn_tun_set_exit(tunID, nodeName))
  }

  func setRoutePolicy(tunID: String, policy: String) -> String {
    consumeCString(c_tunn_tun_set_route_policy(tunID, policy))
  }

  func setRewriteHosts(tunID: String, originsJSON: String) -> String {
    consumeCString(c_tunn_tun_set_rewrite_hosts(tunID, originsJSON))
  }

  func updateNodes(tunID: String, nodesJSON: String) -> String {
    consumeCString(c_tunn_tun_update_nodes(tunID, nodesJSON))
  }

  func status(tunID: String) -> String {
    consumeCString(c_tunn_tun_status(tunID))
  }

  func setUpstreamDNS(tunID: String, upstreamDNS: String) -> String {
    consumeCString(c_tunn_tun_set_upstream_dns(tunID, upstreamDNS))
  }

  func setDefaultInterface(tunID: String, ifIndex: UInt32) -> String {
    consumeCString(c_tunn_tun_set_default_interface(tunID, ifIndex))
  }

  func notifyNetworkChange(tunID: String) -> String {
    consumeCString(c_tunn_tun_notify_network_change(tunID))
  }

  func setPlatformInterfaces(json: String) -> String {
    consumeCString(c_tunn_netiface_set(json))
  }

  func setPlatformNAT64Prefix(prefix: String) -> String {
    consumeCString(c_tunn_netiface_set_nat64_prefix(prefix))
  }

  func configureDebugLog(dirPath: String, enabled: Bool) -> String {
    consumeCString(c_tunn_debug_log_configure(dirPath, enabled ? 1 : 0))
  }

  func clearDebugLog() -> String {
    consumeCString(c_tunn_debug_log_clear())
  }
}

// MARK: - PacketTunnelProvider

final class PacketTunnelProvider: NEPacketTunnelProvider {
  private static let memLogIntervalSeconds: Int = 60
  private static let pathPrimeTimeoutMilliseconds: Int = 250
  private static let nat64ProbeTimeoutMilliseconds: Int = 3000
  private static let afSysControl: UInt16 = 2 // AF_SYS_CONTROL (<sys/sys_domain.h>)
  private static let sysprotoControl: Int32 = 2 // SYSPROTO_CONTROL (<sys/sys_domain.h>)
  private static let utunOptIfname: Int32 = 2 // UTUN_OPT_IFNAME (<net/if_utun.h>)

  /// Mirrors Darwin's `struct sockaddr_ctl` (`<sys/kern_control.h>`), which is
  /// not exposed in the iOS SDK's Darwin Swift module.
  private struct SockaddrCtl {
    var sc_len: UInt8 = 0
    var sc_family: UInt8 = 0
    var ss_sysaddr: UInt16 = 0
    var sc_id: UInt32 = 0
    var sc_unit: UInt32 = 0
    var sc_reserved: (UInt32, UInt32, UInt32, UInt32, UInt32) = (0, 0, 0, 0, 0)
  }

  private static let activeProviderLock = NSLock()
  private static weak var activeProvider: PacketTunnelProvider?

  private let workQueue = DispatchQueue(label: "sh.tunn.packet-tunnel.work")
  private let engine = CFFIPacketTunnelEngine()
  private lazy var controller: TunnPacketTunnelController = {
    let ctrl = TunnPacketTunnelController(engine: engine)
    ctrl.onDebugLogStateChanged = { [weak self] _ in
      self?.syncMemLogTimer()
    }
    ctrl.onRegisterLiveStatusCallback = { [weak self] in
      self?.registerLiveStatusCallback()
    }
    ctrl.onClearLiveStatusCallback = { [weak self] in
      self?.clearLiveStatusCallback()
    }
    ctrl.onBeforePlatformInterfacesMutate = { [weak self] in
      self?.nat64ProbeStartedForCurrentSnapshot = false
      self?.stopNAT64Probe()
    }
    return ctrl
  }()
  private let nat64ProbeQueue = DispatchQueue(label: "sh.tunn.packet-tunnel.nat64-probe")
  private let nat64ProbeLock = NSLock()
  private var nat64ProbeGen: UInt64 = 0
  private var nat64ProbeActive: Bool = false
  private var nat64ProbeConnection: NWConnection?
  private var nat64ProbeTimeoutItem: DispatchWorkItem?
  private var nat64ProbeStartedForCurrentSnapshot: Bool = false
  private var pathMonitor: NWPathMonitor?
  private var pathPrimeSession: TunnPathPrimeSession<Network.NWPath>?
  private var memLogTimer: DispatchSourceTimer?
  private var activeLaunchID: String?
  private var liveStatusSeq: UInt64 = 0

  deinit {
    stopNAT64Probe()
    let prime = pathPrimeSession
    let monitor = pathMonitor
    workQueue.async {
      monitor?.pathUpdateHandler = nil
      monitor?.cancel()
      prime?.cancel()
    }
  }

  fileprivate static func enqueueLiveStatus(tunID: String, node: String, status: String) {
    activeProviderLock.lock()
    let provider = activeProvider
    activeProviderLock.unlock()
    provider?.handleLiveStatusCallback(tunID: tunID, node: node, status: status)
  }

  private func registerLiveStatusCallback() {
    liveStatusSeq = 0
    Self.activeProviderLock.lock()
    Self.activeProvider = self
    Self.activeProviderLock.unlock()
    c_tunn_tun_set_status_callback(tunnStatusCallbackTrampoline)
  }

  private func clearLiveStatusCallback() {
    c_tunn_tun_set_status_callback(nil)
    Self.activeProviderLock.lock()
    if Self.activeProvider === self {
      Self.activeProvider = nil
    }
    Self.activeProviderLock.unlock()
  }

  private func handleLiveStatusCallback(tunID: String, node: String, status: String) {
    workQueue.async { [weak self] in
      guard let self = self,
            self.controller.tunID == tunID
      else {
        return
      }
      let launchID = self.activeLaunchID ?? tunID
      self.liveStatusSeq &+= 1
      let payload = TunnVpnLiveStatus(
        launchID: launchID,
        tunID: tunID,
        seq: self.liveStatusSeq,
        node: node,
        status: status
      )
      TunnVpnShared.writeLiveStatus(payload)
      let name = CFNotificationName(TunnVpnShared.liveStatusNotificationName as CFString)
      CFNotificationCenterPostNotification(
        CFNotificationCenterGetDarwinNotifyCenter(),
        name,
        nil,
        nil,
        true
      )
    }
  }

  override func startTunnel(
    options: [String: NSObject]?,
    completionHandler: @escaping (Error?) -> Void
  ) {
    workQueue.async { [weak self] in
      guard let self = self else {
        completionHandler(nil)
        return
      }
      let startGen = self.controller.beginStart()
      self.stopPathMonitor()
      self.activeLaunchID = nil
      TunnVpnShared.clearLastError()
      TunnVpnShared.removeLiveStatus()
      self.controller.configureDebugLog(enabled: TunnVpnShared.readDebugLogEnabled())

      guard let config = self.loadStartConfig() else {
        self.failStart(
          self.makeError(code: 1001, message: "Missing tunn.sh VPN start configuration."),
          completionHandler: completionHandler
        )
        return
      }
      let launchID = config.launchID
      self.activeLaunchID = launchID.isEmpty ? nil : launchID
      guard let keyPEM = TunnVpnKeychainStore.readKeyPEM(launchID: launchID), !keyPEM.isEmpty else {
        self.failStart(
          self.makeError(code: 1007, message: "Missing tunn.sh VPN key in shared keychain."),
          completionHandler: completionHandler
        )
        return
      }

      // Read physical-network DNS servers BEFORE applying tunnel DNS settings
      // so libresolv returns the underlying Wi-Fi/Cellular resolvers (including
      // IPv6 DNS64 servers on IPv6-only cellular networks). Go sanitizes and
      // filters the raw CSV inside tunn_tun_start_json.
      let upstreamDNS = Self.detectSystemUpstreamDNS()
      TunnVpnShared.appendDebugLog(
        "startTunnel exit=\(config.exitNode) policy=\(config.routePolicy) dns=\(upstreamDNS.isEmpty ? "default" : upstreamDNS) \(Self.formatMemorySummary())"
      )

      guard let netConfig = self.controller.networkConfig() else {
        self.failStart(
          self.makeError(code: 1005, message: "tunn_tun_network_config returned invalid configuration."),
          completionHandler: completionHandler
        )
        return
      }
      let settings = TunnPacketTunnelController.buildNetworkSettings(from: netConfig)
      self.setTunnelNetworkSettings(settings) { [weak self] settingsError in
        guard let self = self else {
          completionHandler(nil)
          return
        }
        self.workQueue.async {
          guard self.controller.isStartGenerationCurrent(startGen) else {
            TunnVpnShared.appendDebugLog("startTunnel cancelled while applying network settings")
            completionHandler(self.makeError(code: 1008, message: "Tunnel start was cancelled."))
            return
          }
          if let settingsError = settingsError {
            self.failStart(settingsError, completionHandler: completionHandler)
            return
          }
          self.primePathMonitorAndStart(
            startGen: startGen,
            config: config,
            keyPEM: keyPEM,
            netConfig: netConfig,
            upstreamDNS: upstreamDNS,
            completionHandler: completionHandler
          )
        }
      }
    }
  }

  override func stopTunnel(
    with reason: NEProviderStopReason,
    completionHandler: @escaping () -> Void
  ) {
    workQueue.async { [weak self] in
      guard let self = self else {
        completionHandler()
        return
      }
      TunnVpnShared.appendDebugLog(
        "stopTunnel reason=\(Self.describeStopReason(reason)) (\(reason.rawValue)) \(Self.formatMemorySummary())"
      )
      self.teardownActiveTunnel()
      if reason != .superceded, let launchID = self.activeLaunchID {
        TunnVpnShared.clearStartState(matchingLaunchID: launchID)
        TunnVpnShared.clearLiveStatus(matchingLaunchID: launchID)
      }
      self.activeLaunchID = nil
      completionHandler()
    }
  }

  private func teardownActiveTunnel() {
    clearLiveStatusCallback()
    stopMemLogTimer()
    stopPathMonitor()
    if let id = controller.deactivateTunnel() {
      _ = consumeCString(c_tunn_tun_stop(id))
    }
  }

  override func sleep(completionHandler: @escaping () -> Void) {
    TunnVpnShared.appendDebugLog("sleep \(Self.formatMemorySummary())")
    super.sleep(completionHandler: completionHandler)
  }

  override func wake() {
    TunnVpnShared.appendDebugLog("wake \(Self.formatMemorySummary())")
    super.wake()
  }

  override func handleAppMessage(
    _ messageData: Data,
    completionHandler: ((Data?) -> Void)?
  ) {
    workQueue.async { [weak self] in
      guard let self = self else {
        completionHandler?(nil)
        return
      }
      let response = self.controller.handleAppMessageData(messageData)
      self.reply(response, to: completionHandler)
    }
  }

  // MARK: - System upstream DNS discovery

  /// Queries Darwin's `libresolv` (`res_9_ninit` / `res_9_getservers`) for the
  /// active physical network's raw DNS resolvers (IPv4 and IPv6) and returns
  /// them comma-joined for Go's `sanitizeOSUpstreamDNS`.
  private static func detectSystemUpstreamDNS() -> String {
    // sizeof(struct __res_9_state) is 552 bytes on 64-bit Darwin; allocate a
    // generously padded zeroed 16-byte-aligned buffer.
    let stateSize = 4096
    let stateBuf = UnsafeMutableRawPointer.allocate(byteCount: stateSize, alignment: 16)
    defer { stateBuf.deallocate() }
    stateBuf.initializeMemory(as: UInt8.self, repeating: 0, count: stateSize)

    guard darwin_res_9_ninit(stateBuf) == 0 else {
      return ""
    }
    defer { darwin_res_9_ndestroy(stateBuf) }

    // union res_9_sockaddr_union has char __space[128] (128 bytes per entry).
    let maxServers = 16
    let unionStride = 128
    let serversBuf = UnsafeMutableRawPointer.allocate(
      byteCount: maxServers * unionStride,
      alignment: 16
    )
    defer { serversBuf.deallocate() }
    serversBuf.initializeMemory(as: UInt8.self, repeating: 0, count: maxServers * unionStride)

    let rawCount = Int(darwin_res_9_getservers(stateBuf, serversBuf, Int32(maxServers)))
    guard rawCount > 0 else {
      return ""
    }
    let count = min(rawCount, maxServers)
    var rawServers: [String] = []
    rawServers.reserveCapacity(count)

    for i in 0..<count {
      let slot = serversBuf.advanced(by: i * unionStride)
      let saLen = slot.load(fromByteOffset: 0, as: UInt8.self)
      let saFamily = slot.load(fromByteOffset: 1, as: UInt8.self)
      guard saLen > 0 else {
        continue
      }
      if saFamily == UInt8(AF_INET) {
        let sin = slot.load(as: sockaddr_in.self)
        var addr = sin.sin_addr
        var buf = [CChar](repeating: 0, count: Int(INET_ADDRSTRLEN))
        let ip: String? = withUnsafePointer(to: &addr) { ptr in
          guard inet_ntop(AF_INET, ptr, &buf, socklen_t(buf.count)) != nil else {
            return nil
          }
          return String(cString: buf)
        }
        if let ip = ip, !ip.isEmpty {
          let port = UInt16(bigEndian: sin.sin_port)
          rawServers.append("\(ip):\(port > 0 ? port : 53)")
        }
      } else if saFamily == UInt8(AF_INET6) {
        let sin6 = slot.load(as: sockaddr_in6.self)
        var addr6 = sin6.sin6_addr
        var buf = [CChar](repeating: 0, count: Int(INET6_ADDRSTRLEN))
        let ip: String? = withUnsafePointer(to: &addr6) { ptr in
          guard inet_ntop(AF_INET6, ptr, &buf, socklen_t(buf.count)) != nil else {
            return nil
          }
          return String(cString: buf)
        }
        if let ip = ip, !ip.isEmpty {
          let port = UInt16(bigEndian: sin6.sin6_port)
          rawServers.append("[\(ip)]:\(port > 0 ? port : 53)")
        }
      }
    }

    return rawServers.joined(separator: ",")
  }

  // MARK: - Start configuration loading

  private func loadStartConfig() -> TunnVpnStartConfig? {
    TunnVpnShared.readStartConfig()
  }

  // MARK: - utun file descriptor discovery

  private func resolveUtunFileDescriptor() -> Int32? {
    if let scanned = scanForUtunFileDescriptor() {
      return scanned
    }
    if let fdNumber = packetFlow.value(forKeyPath: "socket.fileDescriptor") as? NSNumber {
      let fd = fdNumber.int32Value
      if fd >= 0 {
        return fd
      }
    }
    return nil
  }

  private func scanForUtunFileDescriptor() -> Int32? {
    var matchedFd: Int32?
    for fd: Int32 in 0..<1024 {
      var addr = SockaddrCtl()
      var addrLen = socklen_t(MemoryLayout<SockaddrCtl>.size)
      let peerRC = withUnsafeMutablePointer(to: &addr) { ptr in
        ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { saPtr in
          getpeername(fd, saPtr, &addrLen)
        }
      }
      if peerRC != 0 || addr.sc_family != UInt8(AF_SYSTEM) || addr.ss_sysaddr != Self.afSysControl {
        continue
      }
      var ifName = [CChar](repeating: 0, count: Int(IFNAMSIZ))
      var ifNameLen = socklen_t(ifName.count)
      let optRC = getsockopt(fd, Self.sysprotoControl, Self.utunOptIfname, &ifName, &ifNameLen)
      if optRC == 0 {
        let name = String(cString: ifName)
        if name.hasPrefix("utun") {
          matchedFd = fd
        }
      }
    }
    return matchedFd
  }

  // MARK: - Physical interface monitor (IP_BOUND_IF priming & roam handling)

  /// Starts `NWPathMonitor` asynchronously on `workQueue` BEFORE calling
  /// `controller.startJSON(...)`, advancing `startTunnel` on the first path
  /// callback (typically <5ms on Darwin) or after a bounded 250ms fallback
  /// timer without ever blocking serial `workQueue`.
  private func primePathMonitorAndStart(
    startGen: UInt64,
    config: TunnVpnStartConfig,
    keyPEM: String,
    netConfig: TunnNetworkConfig,
    upstreamDNS: String,
    completionHandler: @escaping (Error?) -> Void
  ) {
    stopPathMonitor()
    let monitor = NWPathMonitor()
    let session = TunnPathPrimeSession<Network.NWPath>(
      queue: workQueue,
      timeout: .milliseconds(Self.pathPrimeTimeoutMilliseconds)
    ) { [weak self, weak monitor] result in
      guard let self = self else {
        completionHandler(nil)
        return
      }
      switch result {
      case .cancelled:
        TunnVpnShared.appendDebugLog("startTunnel cancelled while priming path monitor")
        completionHandler(self.makeError(code: 1008, message: "Tunnel start was cancelled."))
      case .primed(let path):
        if let monitor = monitor, self.pathMonitor === monitor {
          self.pathPrimeSession = nil
        }
        guard self.controller.isStartGenerationCurrent(startGen) else {
          if let monitor = monitor, self.pathMonitor === monitor {
            self.stopPathMonitor()
          }
          TunnVpnShared.appendDebugLog("startTunnel cancelled while priming path monitor")
          completionHandler(self.makeError(code: 1008, message: "Tunnel start was cancelled."))
          return
        }
        self.completeStartTunnel(
          config: config,
          keyPEM: keyPEM,
          netConfig: netConfig,
          upstreamDNS: upstreamDNS,
          primedPath: path,
          completionHandler: completionHandler
        )
      case .timedOut:
        if let monitor = monitor, self.pathMonitor === monitor {
          self.pathPrimeSession = nil
        }
        guard self.controller.isStartGenerationCurrent(startGen) else {
          if let monitor = monitor, self.pathMonitor === monitor {
            self.stopPathMonitor()
          }
          TunnVpnShared.appendDebugLog("startTunnel cancelled while priming path monitor")
          completionHandler(self.makeError(code: 1008, message: "Tunnel start was cancelled."))
          return
        }
        self.completeStartTunnel(
          config: config,
          keyPEM: keyPEM,
          netConfig: netConfig,
          upstreamDNS: upstreamDNS,
          primedPath: nil,
          completionHandler: completionHandler
        )
      }
    }
    monitor.pathUpdateHandler = { [weak self, weak monitor, weak session] path in
      guard let self = self, let monitor = monitor, self.pathMonitor === monitor else {
        return
      }
      if session?.receivePath(path) == true {
        return
      }
      self.handlePathUpdate(path)
    }
    pathMonitor = monitor
    pathPrimeSession = session
    monitor.start(queue: workQueue)
  }

  private func completeStartTunnel(
    config: TunnVpnStartConfig,
    keyPEM: String,
    netConfig: TunnNetworkConfig,
    upstreamDNS: String,
    primedPath: Network.NWPath?,
    completionHandler: @escaping (Error?) -> Void
  ) {
    let initial = resolveInitialPhysicalInterface(from: primedPath)
    let platformSnapshots = Self.collectPlatformInterfaces(named: initial.name)
    let syncResult = self.controller.syncPlatformInterfaces(platformSnapshots)
    if self.controller.lastPlatformHasIPv4 == false,
       self.controller.lastPlatformInterfacesJSON != "[]",
       !self.nat64ProbeStartedForCurrentSnapshot,
       let nwInterface = initial.nwInterface
    {
      self.nat64ProbeStartedForCurrentSnapshot = true
      self.startNAT64Probe(on: nwInterface)
    }
    TunnVpnShared.appendDebugLog(
      "startTunnel path=\(initial.source) initialIfIndex=\(initial.ifIndex?.description ?? "0") platformSync=\(syncResult) \(Self.formatMemorySummary())"
    )
    guard let configJSON = TunnPacketTunnelController.encodeStartConfigJSON(
      config: config,
      mtu: netConfig.mtu,
      upstreamDNS: upstreamDNS,
      initialInterfaceIndex: initial.ifIndex
    ) else {
      self.failStart(
        self.makeError(code: 1005, message: "Failed to encode TUN start configuration JSON."),
        completionHandler: completionHandler
      )
      return
    }
    guard let rawFd = self.resolveUtunFileDescriptor() else {
      self.failStart(
        self.makeError(code: 1002, message: "Could not locate utun file descriptor."),
        completionHandler: completionHandler
      )
      return
    }

    // Duplicate the utun descriptor and transfer ownership unconditionally
    // to tunn_tun_start_json: Go closes dupFd on every error path as well
    // as on tunn_tun_stop, leaving NEPacketTunnelFlow's original fd untouched.
    let dupFd = dup(rawFd)
    guard dupFd >= 0 else {
      self.failStart(
        self.makeError(code: 1003, message: "dup(utun) failed with errno \(errno)."),
        completionHandler: completionHandler
      )
      return
    }

    // Register Apple Secure Enclave callbacks before tunn_tun_start_json
    // parses any hardware key specifier.
    TunnHardwareLibtunnCallbacks.register()

    // Atomic single-shot start: controller registers live status callback
    // BEFORE tunn_tun_start_json (and clears it on error), binds
    // initial_if_index / rewrite_hosts / exit_node inside Go, and seeds
    // lastBoundInterfaceIndex + initialLinkSignature without a redundant
    // setDefaultInterface / notifyNetworkChange call.
    let startResp = self.controller.startJSON(
      fd: dupFd,
      keyPEM: keyPEM,
      configJSON: configJSON,
      initialInterfaceIndex: initial.ifIndex,
      initialLinkSignature: initial.linkSignature
    )
    guard startResp.ok else {
      self.failStart(
        self.makeError(
          code: 1004,
          message: startResp.error ?? "tunn_tun_start_json failed."
        ),
        completionHandler: completionHandler
      )
      return
    }

    completionHandler(nil)
  }

  private func resolveInitialPhysicalInterface(
    from primedPath: Network.NWPath?
  ) -> (
    ifIndex: UInt32?,
    name: String?,
    nwInterface: NWInterface?,
    linkSignature: String?,
    source: String
  ) {
    if let path = primedPath,
       path.status == .satisfied,
       let physical = Self.pickPhysicalInterface(from: path)
    {
      let addresses = Self.physicalInterfaceAddresses(named: physical.name)
      let gateways = Self.extractGateways(from: path)
      let signature = TunnPacketTunnelController.buildLinkSignature(
        ifIndex: physical.index,
        addresses: addresses,
        gateways: gateways
      )
      let nwIface = path.availableInterfaces.first(where: { $0.name == physical.name })
      return (physical.index, physical.name, nwIface, signature, "primed:\(physical.name)")
    }
    // Note: self.defaultPath is legacy NetworkExtension.NWPath (only exposes
    // status/isExpensive/isConstrained, not availableInterfaces); use
    // isExpensive strictly as a cellular-preference hint for getifaddrs().
    let preferCellular = self.defaultPath?.isExpensive == true
    let fallback = Self.detectInitialPhysicalInterface(preferCellular: preferCellular)
    let source: String
    if let path = primedPath {
      source = "fallback(status=\(path.status),expensive=\(preferCellular))"
    } else {
      source = "fallback(timeout,expensive=\(preferCellular))"
    }
    return (fallback?.index, fallback?.name, nil, nil, source)
  }

  private func stopPathMonitor() {
    let pendingPrime = pathPrimeSession
    pathPrimeSession = nil
    pathMonitor?.pathUpdateHandler = nil
    pathMonitor?.cancel()
    pathMonitor = nil
    pendingPrime?.cancel()
  }

  private func handlePathUpdate(_ path: Network.NWPath) {
    guard controller.tunID != nil else {
      return
    }
    let isSatisfied = path.status == .satisfied
    let physical = isSatisfied ? Self.pickPhysicalInterface(from: path) : nil
    let platformSnapshots = Self.collectPlatformInterfaces(named: physical?.name)
    let syncResult = controller.syncPlatformInterfaces(platformSnapshots)
    if controller.lastPlatformHasIPv4 == false,
       controller.lastPlatformInterfacesJSON != "[]",
       !nat64ProbeStartedForCurrentSnapshot,
       let physical = physical,
       let nwInterface = path.availableInterfaces.first(where: { $0.name == physical.name })
    {
      nat64ProbeStartedForCurrentSnapshot = true
      startNAT64Probe(on: nwInterface)
    }
    let linkSignature: String?
    if let physical = physical {
      let addresses = Self.physicalInterfaceAddresses(named: physical.name)
      let gateways = Self.extractGateways(from: path)
      linkSignature = TunnPacketTunnelController.buildLinkSignature(
        ifIndex: physical.index,
        addresses: addresses,
        gateways: gateways
      )
    } else {
      linkSignature = nil
    }
    let prevIndex = controller.lastBoundInterfaceIndex
    let action = controller.handleNetworkPathUpdate(
      isSatisfied: isSatisfied,
      ifIndex: physical?.index,
      linkSignature: linkSignature
    )
    TunnVpnShared.appendDebugLog(
      "pathUpdate status=\(path.status) ifIndex=\(physical?.index.description ?? "nil") prev=\(prevIndex) action=\(action) platformSync=\(syncResult) \(Self.formatMemorySummary())"
    )
  }

  // MARK: - Native NAT64 prefix discovery (zero-packet UDP NWConnection)

  /// Probes the physical interface's native NAT64 prefix using Apple's
  /// `Network` framework with a zero-packet UDP `NWConnection` targeting
  /// RFC 7050's well-known `192.0.0.170:53` pinned to `interface`. On `.ready`,
  /// Darwin's path synthesizer exposes the IPv6 address generated from either
  /// RFC 8781 RA `PREF64` or the interface's carrier DNS64 (including custom
  /// prefixes such as App Store Review's `2001:2:0:aab1::/96`), which is
  /// forwarded to Go via `tunn_netiface_set_nat64_prefix`.
  private func startNAT64Probe(on interface: NWInterface) {
    stopNAT64Probe()
    guard let targetV4 = IPv4Address("192.0.0.170") else {
      return
    }
    let params = NWParameters.udp
    params.requiredInterface = interface
    let conn = NWConnection(
      to: .hostPort(host: .ipv4(targetV4), port: 53),
      using: params
    )

    nat64ProbeLock.lock()
    nat64ProbeGen &+= 1
    let gen = nat64ProbeGen
    nat64ProbeActive = true
    nat64ProbeConnection = conn
    let timeoutItem = DispatchWorkItem { [weak self] in
      guard let self = self else { return }
      self.nat64ProbeLock.lock()
      let expiredConn: NWConnection?
      if self.nat64ProbeActive && self.nat64ProbeGen == gen {
        self.nat64ProbeActive = false
        expiredConn = self.nat64ProbeConnection
        self.nat64ProbeConnection = nil
        self.nat64ProbeTimeoutItem = nil
      } else {
        expiredConn = nil
      }
      self.nat64ProbeLock.unlock()
      if let expiredConn = expiredConn {
        expiredConn.stateUpdateHandler = nil
        expiredConn.cancel()
        TunnVpnShared.appendDebugLog("nat64Probe timeout iface=\(interface.name)")
      }
    }
    nat64ProbeTimeoutItem = timeoutItem
    nat64ProbeLock.unlock()

    conn.stateUpdateHandler = { [weak self] state in
      guard let self = self else {
        conn.stateUpdateHandler = nil
        conn.cancel()
        return
      }
      switch state {
      case .ready:
        let synthesized = Self.extractSynthesizedNAT64IPv6(from: conn.currentPath?.remoteEndpoint)
        var appliedReply: String?
        var timeoutToCancel: DispatchWorkItem?
        self.nat64ProbeLock.lock()
        if self.nat64ProbeActive && self.nat64ProbeGen == gen {
          self.nat64ProbeActive = false
          self.nat64ProbeConnection = nil
          timeoutToCancel = self.nat64ProbeTimeoutItem
          self.nat64ProbeTimeoutItem = nil
          if let synthesized = synthesized {
            appliedReply = self.engine.setPlatformNAT64Prefix(prefix: synthesized)
          }
        }
        self.nat64ProbeLock.unlock()
        timeoutToCancel?.cancel()
        conn.stateUpdateHandler = nil
        conn.cancel()
        if let appliedReply = appliedReply {
          TunnVpnShared.appendDebugLog(
            "nat64Probe ready iface=\(interface.name) synthesized=\(synthesized ?? "") reply=\(appliedReply)"
          )
        }
      case .failed(let err):
        var timeoutToCancel: DispatchWorkItem?
        var wasCurrent = false
        self.nat64ProbeLock.lock()
        if self.nat64ProbeGen == gen {
          wasCurrent = self.nat64ProbeActive
          self.nat64ProbeActive = false
          self.nat64ProbeConnection = nil
          timeoutToCancel = self.nat64ProbeTimeoutItem
          self.nat64ProbeTimeoutItem = nil
        }
        self.nat64ProbeLock.unlock()
        timeoutToCancel?.cancel()
        conn.stateUpdateHandler = nil
        conn.cancel()
        if wasCurrent {
          TunnVpnShared.appendDebugLog("nat64Probe failed iface=\(interface.name) err=\(err)")
        }
      case .cancelled:
        var timeoutToCancel: DispatchWorkItem?
        self.nat64ProbeLock.lock()
        if self.nat64ProbeGen == gen {
          self.nat64ProbeActive = false
          self.nat64ProbeConnection = nil
          timeoutToCancel = self.nat64ProbeTimeoutItem
          self.nat64ProbeTimeoutItem = nil
        }
        self.nat64ProbeLock.unlock()
        timeoutToCancel?.cancel()
      default:
        break
      }
    }

    nat64ProbeQueue.asyncAfter(
      deadline: .now() + .milliseconds(Self.nat64ProbeTimeoutMilliseconds),
      execute: timeoutItem
    )
    conn.start(queue: nat64ProbeQueue)
  }

  private func stopNAT64Probe() {
    nat64ProbeLock.lock()
    nat64ProbeGen &+= 1
    nat64ProbeActive = false
    let conn = nat64ProbeConnection
    nat64ProbeConnection = nil
    let timeout = nat64ProbeTimeoutItem
    nat64ProbeTimeoutItem = nil
    nat64ProbeLock.unlock()

    timeout?.cancel()
    conn?.stateUpdateHandler = nil
    conn?.cancel()
  }

  private static func extractSynthesizedNAT64IPv6(from endpoint: Network.NWEndpoint?) -> String? {
    guard case .hostPort(let host, _) = endpoint,
          case .ipv6(let ipv6) = host
    else {
      return nil
    }
    let raw = ipv6.rawValue
    guard raw.count == MemoryLayout<in6_addr>.size else {
      return nil
    }
    var addr6 = in6_addr()
    _ = withUnsafeMutableBytes(of: &addr6) { dst in
      raw.copyBytes(to: dst)
    }
    var buf = [CChar](repeating: 0, count: Int(INET6_ADDRSTRLEN))
    guard inet_ntop(AF_INET6, &addr6, &buf, socklen_t(buf.count)) != nil else {
      return nil
    }
    return String(cString: buf)
  }

  private static func mapInterfaceKind(
    _ type: NWInterface.InterfaceType
  ) -> TunnPacketTunnelController.PhysicalInterfaceKind {
    switch type {
    case .wifi:
      return .wifi
    case .wiredEthernet:
      return .wiredEthernet
    case .cellular:
      return .cellular
    case .loopback:
      return .loopback
    case .other:
      return .other
    @unknown default:
      return .other
    }
  }

  private static func pickPhysicalInterface(from path: Network.NWPath) -> (index: UInt32, name: String)? {
    let candidates = path.availableInterfaces.map { iface in
      TunnPacketTunnelController.PathInterfaceCandidate(
        name: iface.name,
        kind: mapInterfaceKind(iface.type)
      )
    }
    return TunnPacketTunnelController.selectPhysicalInterface(from: candidates) {
      if_nametoindex($0)
    }
  }

  private static func extractGateways(from path: Network.NWPath) -> [String] {
    path.gateways.map { endpoint in
      switch endpoint {
      case .hostPort(let host, _):
        return host.debugDescription
      default:
        return endpoint.debugDescription
      }
    }
  }

  private static func extractIPLiteral(from sa: UnsafeMutablePointer<sockaddr>) -> String? {
    let family = Int32(sa.pointee.sa_family)
    if family == AF_INET, Int(sa.pointee.sa_len) >= MemoryLayout<sockaddr_in>.size {
      var sin = sockaddr_in()
      memcpy(&sin, sa, MemoryLayout<sockaddr_in>.size)
      var addr = sin.sin_addr
      var buf = [CChar](repeating: 0, count: Int(INET_ADDRSTRLEN))
      if inet_ntop(AF_INET, &addr, &buf, socklen_t(buf.count)) != nil {
        return String(cString: buf)
      }
    } else if family == AF_INET6, Int(sa.pointee.sa_len) >= MemoryLayout<sockaddr_in6>.size {
      var sin6 = sockaddr_in6()
      memcpy(&sin6, sa, MemoryLayout<sockaddr_in6>.size)
      var addr6 = sin6.sin6_addr
      var buf = [CChar](repeating: 0, count: Int(INET6_ADDRSTRLEN))
      if inet_ntop(AF_INET6, &addr6, &buf, socklen_t(buf.count)) != nil {
        return String(cString: buf)
      }
    }
    return nil
  }

  private static func physicalInterfaceAddresses(named targetName: String) -> [String] {
    guard !TunnPacketTunnelController.isIgnoredPhysicalInterfaceName(targetName) else {
      return []
    }
    var ifaddrPtr: UnsafeMutablePointer<ifaddrs>?
    guard getifaddrs(&ifaddrPtr) == 0, let firstAddr = ifaddrPtr else {
      return []
    }
    defer { freeifaddrs(ifaddrPtr) }

    var results: [String] = []
    var cursor: UnsafeMutablePointer<ifaddrs>? = firstAddr
    while let entry = cursor?.pointee {
      cursor = entry.ifa_next
      let flags = Int32(entry.ifa_flags)
      guard (flags & IFF_UP) != 0,
            (flags & IFF_RUNNING) != 0,
            (flags & IFF_LOOPBACK) == 0,
            let sa = entry.ifa_addr,
            let ifaName = entry.ifa_name
      else {
        continue
      }
      let name = String(cString: ifaName)
      guard name == targetName else {
        continue
      }
      if let ip = extractIPLiteral(from: sa) {
        results.append(ip)
      }
    }
    return results
  }

  private static func extractCIDR(
    addr sa: UnsafeMutablePointer<sockaddr>,
    netmask maskSA: UnsafeMutablePointer<sockaddr>?
  ) -> String? {
    guard let ip = extractIPLiteral(from: sa) else {
      return nil
    }
    guard let maskSA = maskSA else {
      return ip
    }
    let family = Int32(sa.pointee.sa_family)
    let maskLen = Int(maskSA.pointee.sa_len)
    if family == AF_INET {
      let offset = MemoryLayout<sockaddr_in>.offset(of: \.sin_addr) ?? 4
      guard maskLen > offset else {
        return ip
      }
      var maskBytes = [UInt8](repeating: 0, count: 4)
      let copyCount = min(4, maskLen - offset)
      let rawPtr = UnsafeRawPointer(maskSA).advanced(by: offset)
      for i in 0..<copyCount {
        maskBytes[i] = rawPtr.load(fromByteOffset: i, as: UInt8.self)
      }
      if let prefixLen = countPrefixBits(maskBytes) {
        return "\(ip)/\(prefixLen)"
      }
      return ip
    }
    if family == AF_INET6 {
      let offset = MemoryLayout<sockaddr_in6>.offset(of: \.sin6_addr) ?? 8
      guard maskLen > offset else {
        return ip
      }
      var maskBytes = [UInt8](repeating: 0, count: 16)
      let copyCount = min(16, maskLen - offset)
      let rawPtr = UnsafeRawPointer(maskSA).advanced(by: offset)
      for i in 0..<copyCount {
        maskBytes[i] = rawPtr.load(fromByteOffset: i, as: UInt8.self)
      }
      if let prefixLen = countPrefixBits(maskBytes) {
        return "\(ip)/\(prefixLen)"
      }
      return ip
    }
    return ip
  }

  private static func countPrefixBits(_ bytes: [UInt8]) -> Int? {
    var bits = 0
    var seenZero = false
    for b in bytes {
      for shift in stride(from: 7, through: 0, by: -1) {
        let isOne = ((b >> shift) & 1) == 1
        if isOne {
          if seenZero {
            return nil
          }
          bits += 1
        } else {
          seenZero = true
        }
      }
    }
    return bits
  }

  /// Collects the active physical interface's `getifaddrs` snapshot for Go's
  /// `tunn_netiface_set` so `HasIPv4Route()` reflects the exact address
  /// families of the physical interface our sockets are bound to (never
  /// falling through to `utunN`'s `198.18.0.2`).
  private static func collectPlatformInterfaces(
    named targetName: String?
  ) -> [TunnPacketTunnelController.PlatformInterfaceSnapshot] {
    guard let targetName = targetName,
          !TunnPacketTunnelController.isIgnoredPhysicalInterfaceName(targetName)
    else {
      return []
    }
    var ifaddrPtr: UnsafeMutablePointer<ifaddrs>?
    guard getifaddrs(&ifaddrPtr) == 0, let firstAddr = ifaddrPtr else {
      return []
    }
    defer { freeifaddrs(ifaddrPtr) }

    var addrs: [String] = []
    var isPointToPoint = false
    var cursor: UnsafeMutablePointer<ifaddrs>? = firstAddr
    while let entry = cursor?.pointee {
      cursor = entry.ifa_next
      let flags = Int32(entry.ifa_flags)
      guard (flags & IFF_UP) != 0,
            (flags & IFF_RUNNING) != 0,
            (flags & IFF_LOOPBACK) == 0,
            let sa = entry.ifa_addr,
            let ifaName = entry.ifa_name
      else {
        continue
      }
      let name = String(cString: ifaName)
      guard name == targetName else {
        continue
      }
      if (flags & IFF_POINTOPOINT) != 0 {
        isPointToPoint = true
      }
      if let cidr = extractCIDR(addr: sa, netmask: entry.ifa_netmask) {
        addrs.append(cidr)
      }
    }
    guard !addrs.isEmpty else {
      return []
    }
    return [
      TunnPacketTunnelController.PlatformInterfaceSnapshot(
        name: targetName,
        addrs: addrs,
        isDefault: true,
        isUp: true,
        isLoopback: false,
        isPointToPoint: isPointToPoint
      )
    ]
  }

  /// Synchronously inspects active non-tunnel, non-loopback interfaces via
  /// `getifaddrs` as a fallback when `NWPathMonitor` priming times out or is
  /// not yet satisfied. Filters non-actionable link-local/unspecified/multicast
  /// addresses and prefers `pdp_ip*` when `preferCellular` is true.
  private static func detectInitialPhysicalInterface(
    preferCellular: Bool
  ) -> (index: UInt32, name: String)? {
    var ifaddrPtr: UnsafeMutablePointer<ifaddrs>?
    guard getifaddrs(&ifaddrPtr) == 0, let firstAddr = ifaddrPtr else {
      return nil
    }
    defer { freeifaddrs(ifaddrPtr) }

    var entries: [TunnPacketTunnelController.InterfaceAddressEntry] = []
    var cursor: UnsafeMutablePointer<ifaddrs>? = firstAddr
    while let entry = cursor?.pointee {
      cursor = entry.ifa_next
      let flags = Int32(entry.ifa_flags)
      guard (flags & IFF_UP) != 0,
            (flags & IFF_RUNNING) != 0,
            (flags & IFF_LOOPBACK) == 0,
            let sa = entry.ifa_addr,
            let ifaName = entry.ifa_name,
            let ip = extractIPLiteral(from: sa)
      else {
        continue
      }
      entries.append(
        TunnPacketTunnelController.InterfaceAddressEntry(
          name: String(cString: ifaName),
          address: ip
        )
      )
    }
    return TunnPacketTunnelController.selectFallbackPhysicalInterface(
      from: entries,
      preferCellular: preferCellular,
      resolveIfIndex: { if_nametoindex($0) }
    )
  }

  // MARK: - Memory watermark logging

  private func syncMemLogTimer() {
    if controller.debugLogEnabled && controller.tunID != nil {
      if memLogTimer == nil {
        startMemLogTimer()
      }
    } else {
      stopMemLogTimer()
    }
  }

  private func startMemLogTimer() {
    stopMemLogTimer()
    let timer = DispatchSource.makeTimerSource(queue: workQueue)
    timer.schedule(
      deadline: .now() + .seconds(Self.memLogIntervalSeconds),
      repeating: .seconds(Self.memLogIntervalSeconds),
      leeway: .seconds(5)
    )
    timer.setEventHandler { [weak self] in
      guard let self = self, self.controller.debugLogEnabled, self.controller.tunID != nil else {
        return
      }
      TunnVpnShared.appendDebugLog("mem \(Self.formatMemorySummary())")
    }
    memLogTimer = timer
    timer.resume()
  }

  private func stopMemLogTimer() {
    memLogTimer?.cancel()
    memLogTimer = nil
  }

  private static func formatMemorySummary() -> String {
    let physStr: String
    if let physBytes = currentPhysicalFootprintBytes() {
      physStr = String(format: "%.1fMiB", Double(physBytes) / 1_048_576.0)
    } else {
      physStr = "?"
    }

    let availBytes = os_proc_available_memory()
    let availStr: String
    if availBytes > 0 {
      availStr = String(format: "%.1fMiB", Double(availBytes) / 1_048_576.0)
    } else {
      availStr = "?"
    }

    return "phys=\(physStr) avail=\(availStr)"
  }

  private static func currentPhysicalFootprintBytes() -> UInt64? {
    var info = task_vm_info_data_t()
    var count = mach_msg_type_number_t(
      MemoryLayout<task_vm_info_data_t>.size / MemoryLayout<natural_t>.size
    )
    let kr = withUnsafeMutablePointer(to: &info) { infoPtr in
      infoPtr.withMemoryRebound(to: integer_t.self, capacity: Int(count)) { intPtr in
        task_info(mach_task_self_, task_flavor_t(TASK_VM_INFO), intPtr, &count)
      }
    }
    guard kr == KERN_SUCCESS else {
      return nil
    }
    return info.phys_footprint
  }

  // MARK: - Helpers

  private static func describeStopReason(_ reason: NEProviderStopReason) -> String {
    switch reason {
    case .none:
      return "none"
    case .userInitiated:
      return "userInitiated"
    case .providerFailed:
      return "providerFailed"
    case .noNetworkAvailable:
      return "noNetworkAvailable"
    case .unrecoverableNetworkChange:
      return "unrecoverableNetworkChange"
    case .providerDisabled:
      return "providerDisabled"
    case .authenticationCanceled:
      return "authenticationCanceled"
    case .configurationFailed:
      return "configurationFailed"
    case .idleTimeout:
      return "idleTimeout"
    case .configurationDisabled:
      return "configurationDisabled"
    case .configurationRemoved:
      return "configurationRemoved"
    case .superceded:
      return "superceded"
    case .userLogout:
      return "userLogout"
    case .userSwitch:
      return "userSwitch"
    case .connectionFailed:
      return "connectionFailed"
    case .sleep:
      return "sleep"
    case .appUpdate:
      return "appUpdate"
    @unknown default:
      return "unknown"
    }
  }

  private func reply(
    _ response: TunnVpnIpcResponse,
    to completionHandler: ((Data?) -> Void)?
  ) {
    guard let completionHandler = completionHandler else {
      return
    }
    let data = try? JSONEncoder().encode(response)
    completionHandler(data)
  }

  private func failStart(_ error: Error, completionHandler: (Error?) -> Void) {
    stopPathMonitor()
    controller.clearPlatformNetworkState()
    TunnVpnShared.appendDebugLog("startTunnel failed: \(error.localizedDescription)")
    if let launchID = activeLaunchID {
      TunnVpnShared.clearStartState(matchingLaunchID: launchID)
      activeLaunchID = nil
    }
    TunnVpnShared.writeLastError(error.localizedDescription)
    completionHandler(error)
  }

  private func makeError(code: Int, message: String) -> NSError {
    NSError(
      domain: "sh.tunn.packet-tunnel",
      code: code,
      userInfo: [NSLocalizedDescriptionKey: message]
    )
  }
}

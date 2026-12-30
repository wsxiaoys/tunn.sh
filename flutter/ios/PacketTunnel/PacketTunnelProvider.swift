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

  func setDefaultInterface(tunID: String, ifIndex: UInt32) -> String {
    consumeCString(c_tunn_tun_set_default_interface(tunID, ifIndex))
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
  // Local utun MTU between the iOS kernel and in-process gVisor netstack.
  // Traffic is terminated at L4 and re-originated over QUIC/TCP (never
  // forwarded as raw IP), so 4064 cuts utun syscalls and packet allocs by ~3x.
  private static let tunnelMTU: Int32 = 4064
  private static let memLogIntervalSeconds: Int = 60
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
    return ctrl
  }()
  private var pathMonitor: NWPathMonitor?
  private var memLogTimer: DispatchSourceTimer?
  private var activeLaunchID: String?
  private var liveStatusSeq: UInt64 = 0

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
      // (198.18.0.1) so libresolv returns the underlying Wi-Fi/Cellular resolvers
      // (including IPv6 DNS64 servers on IPv6-only cellular networks).
      let upstreamDNS = Self.detectSystemUpstreamDNS()
      TunnVpnShared.appendDebugLog(
        "startTunnel exit=\(config.exitNode) policy=\(config.routePolicy) dns=\(upstreamDNS.isEmpty ? "default" : upstreamDNS) \(Self.formatMemorySummary())"
      )

      let settings = self.buildNetworkSettings()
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
          guard let rawFd = self.resolveUtunFileDescriptor() else {
            self.failStart(
              self.makeError(code: 1002, message: "Could not locate utun file descriptor."),
              completionHandler: completionHandler
            )
            return
          }

          // Duplicate the utun descriptor and transfer ownership unconditionally
          // to tunn_tun_start: Go closes dupFd on every error path as well as on
          // tunn_tun_stop, leaving NEPacketTunnelFlow's original fd untouched.
          let dupFd = dup(rawFd)
          guard dupFd >= 0 else {
            self.failStart(
              self.makeError(code: 1003, message: "dup(utun) failed with errno \(errno)."),
              completionHandler: completionHandler
            )
            return
          }

          // Register Apple Secure Enclave callbacks before tunn_tun_start
          // parses any hardware key specifier.
          TunnHardwareLibtunnCallbacks.register()

          // Start the engine with exitNode="" first so we can bind Darwin's
          // physical interface (IP_BOUND_IF) BEFORE dialing the initial exit node
          // over QUIC.
          let startReply = consumeCString(
            c_tunn_tun_start(
              dupFd,
              Self.tunnelMTU,
              config.relay,
              keyPEM,
              config.hostKeyLine,
              config.nodesJSON,
              "",
              config.routePolicy,
              upstreamDNS
            )
          )
          guard let dict = TunnPacketTunnelController.parseJSONDict(startReply) else {
            self.failStart(
              self.makeError(code: 1005, message: "tunn_tun_start returned invalid JSON."),
              completionHandler: completionHandler
            )
            return
          }
          if let errMsg = dict["error"] as? String, !errMsg.isEmpty {
            self.failStart(
              self.makeError(code: 1004, message: errMsg),
              completionHandler: completionHandler
            )
            return
          }
          guard let id = dict["id"] as? String, !id.isEmpty else {
            self.failStart(
              self.makeError(code: 1005, message: "tunn_tun_start returned no tunnel id."),
              completionHandler: completionHandler
            )
            return
          }

          if !config.rewriteHosts.isEmpty,
             let rewriteData = try? JSONEncoder().encode(config.rewriteHosts),
             let rewriteJSON = String(data: rewriteData, encoding: .utf8)
          {
            _ = self.engine.setRewriteHosts(tunID: id, originsJSON: rewriteJSON)
          }
          self.controller.activateTunnel(
            id: id,
            initialInterfaceIndex: Self.detectInitialPhysicalInterfaceIndex()
          )
          self.registerLiveStatusCallback()
          self.startPathMonitor()

          let trimmedExit = config.exitNode.trimmingCharacters(in: .whitespacesAndNewlines)
          if !trimmedExit.isEmpty {
            let exitReply = self.engine.setExit(tunID: id, nodeName: trimmedExit)
            let exitResp = TunnPacketTunnelController.decodeEngineResponse(exitReply)
            if !exitResp.ok {
              self.teardownActiveTunnel()
              if let launchID = self.activeLaunchID {
                TunnVpnShared.clearLiveStatus(matchingLaunchID: launchID)
              }
              self.failStart(
                self.makeError(
                  code: 1006,
                  message: exitResp.error ?? "Failed to select exit node."
                ),
                completionHandler: completionHandler
              )
              return
            }
          }
          completionHandler(nil)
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
  /// active physical network's DNS resolvers (both IPv4 and IPv6), filtering
  /// out the TUN virtual DNS IP (`198.18.0.1`), loopback, link-local, and
  /// unspecified addresses.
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

    return TunnPacketTunnelController.formatUpstreamDNS(rawServers, tunnelDNSIP: "198.18.0.1")
  }

  // MARK: - Network settings

  private func buildNetworkSettings() -> NEPacketTunnelNetworkSettings {
    let settings = NEPacketTunnelNetworkSettings(tunnelRemoteAddress: "127.0.0.1")

    let ipv4 = NEIPv4Settings(addresses: ["198.18.0.2"], subnetMasks: ["255.254.0.0"])
    ipv4.includedRoutes = [NEIPv4Route.default()]
    ipv4.excludedRoutes = [
      NEIPv4Route(destinationAddress: "10.0.0.0", subnetMask: "255.0.0.0"),
      NEIPv4Route(destinationAddress: "172.16.0.0", subnetMask: "255.240.0.0"),
      NEIPv4Route(destinationAddress: "192.168.0.0", subnetMask: "255.255.0.0"),
      NEIPv4Route(destinationAddress: "127.0.0.0", subnetMask: "255.0.0.0"),
      NEIPv4Route(destinationAddress: "169.254.0.0", subnetMask: "255.255.0.0"),
    ]
    settings.ipv4Settings = ipv4

    let dns = NEDNSSettings(servers: ["198.18.0.1"])
    dns.matchDomains = [""]
    settings.dnsSettings = dns

    settings.mtu = NSNumber(value: Self.tunnelMTU)
    return settings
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

  // MARK: - Physical interface monitor (IP_BOUND_IF roam handling)

  private func startPathMonitor() {
    stopPathMonitor()
    let monitor = NWPathMonitor()
    monitor.pathUpdateHandler = { [weak self] path in
      self?.handlePathUpdate(path)
    }
    pathMonitor = monitor
    monitor.start(queue: workQueue)
  }

  private func stopPathMonitor() {
    pathMonitor?.cancel()
    pathMonitor = nil
  }

  private func handlePathUpdate(_ path: Network.NWPath) {
    guard controller.tunID != nil else {
      return
    }
    let ifIndex = Self.pickPhysicalInterfaceIndex(from: path)
    TunnVpnShared.appendDebugLog(
      "pathUpdate status=\(path.status) ifIndex=\(ifIndex?.description ?? "nil") prev=\(controller.lastBoundInterfaceIndex) \(Self.formatMemorySummary())"
    )
    controller.handleInterfaceChange(ifIndex)
  }

  private static func pickPhysicalInterfaceIndex(from path: Network.NWPath) -> UInt32? {
    let preferredTypes: [NWInterface.InterfaceType] = [.wifi, .wiredEthernet, .cellular, .other]
    for type in preferredTypes {
      for iface in path.availableInterfaces where iface.type == type {
        if iface.name.hasPrefix("utun") || iface.name.hasPrefix("lo") {
          continue
        }
        let idx = if_nametoindex(iface.name)
        if idx > 0 {
          return idx
        }
      }
    }
    return nil
  }

  /// Synchronously inspects active non-tunnel, non-loopback interfaces via
  /// `getifaddrs` so `IP_BOUND_IF` is bound before the first exit QUIC dial
  /// (without waiting for `NWPathMonitor`'s asynchronous first callback).
  private static func detectInitialPhysicalInterfaceIndex() -> UInt32? {
    var ifaddrPtr: UnsafeMutablePointer<ifaddrs>?
    guard getifaddrs(&ifaddrPtr) == 0, let firstAddr = ifaddrPtr else {
      return nil
    }
    defer { freeifaddrs(ifaddrPtr) }

    var fallbackIdx: UInt32?
    var cursor: UnsafeMutablePointer<ifaddrs>? = firstAddr
    while let entry = cursor?.pointee {
      cursor = entry.ifa_next
      let flags = Int32(entry.ifa_flags)
      guard (flags & IFF_UP) != 0,
            (flags & IFF_RUNNING) != 0,
            (flags & IFF_LOOPBACK) == 0,
            let sa = entry.ifa_addr
      else {
        continue
      }
      let family = Int32(sa.pointee.sa_family)
      guard family == AF_INET || family == AF_INET6 else {
        continue
      }
      let name = String(cString: entry.ifa_name)
      if name.hasPrefix("utun") || name.hasPrefix("lo") || name.hasPrefix("awdl") || name.hasPrefix("llw") {
        continue
      }
      let idx = if_nametoindex(name)
      guard idx > 0 else { continue }
      // Prefer Wi-Fi / Ethernet (`en*`) over cellular (`pdp_ip*`) when both are up.
      if name.hasPrefix("en") {
        return idx
      }
      if fallbackIdx == nil {
        fallbackIdx = idx
      }
    }
    return fallbackIdx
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

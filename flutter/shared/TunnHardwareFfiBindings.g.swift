// GENERATED CODE - DO NOT MODIFY BY HAND
//
// Generated from cmd/libtunn/export.go by `make ffi-exports`
// (`go generate ./cmd/libtunn`).

import Darwin

typealias TunnHardwareSignCallback = @convention(c) (
  UnsafePointer<CChar>?,
  UnsafePointer<UInt8>?,
  size_t,
  UnsafeMutablePointer<UInt8>?,
  size_t,
  UnsafeMutablePointer<size_t>?
) -> Int32

typealias TunnHardwareECDHCallback = @convention(c) (
  UnsafePointer<CChar>?,
  UnsafePointer<UInt8>?,
  size_t,
  UnsafeMutablePointer<UInt8>?,
  size_t,
  UnsafeMutablePointer<size_t>?
) -> Int32

#if os(iOS)
  @_silgen_name("tunn_set_hardware_ecdh_callback")
  func c_tunn_set_hardware_ecdh_callback(_ fn: TunnHardwareECDHCallback?)

  @_silgen_name("tunn_set_hardware_signer_callback")
  func c_tunn_set_hardware_signer_callback(_ fn: TunnHardwareSignCallback?)
#elseif os(macOS)
  let tunnSetHardwareEcdhCallbackSymbol = "tunn_set_hardware_ecdh_callback"
  typealias TunnSetHardwareEcdhCallbackFn = @convention(c) (TunnHardwareECDHCallback?) -> Void

  let tunnSetHardwareSignerCallbackSymbol = "tunn_set_hardware_signer_callback"
  typealias TunnSetHardwareSignerCallbackFn = @convention(c) (TunnHardwareSignCallback?) -> Void
#endif

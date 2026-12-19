//go:build !darwin

package tun

// ProtectFD is a no-op on non-Darwin platforms (Android uses VpnService.protect
// supplied directly via Config.ProtectFD).
func (b *InterfaceBinder) ProtectFD(_ int) error {
	return nil
}

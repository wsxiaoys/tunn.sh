//go:build !linux && !darwin

package netmon

func newOSMonitor() (osMonitor, error) {
	return nil, nil
}

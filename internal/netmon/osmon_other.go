//go:build !linux && !darwin && !windows

package netmon

func newOSMonitor() (osMonitor, error) {
	return nil, nil
}

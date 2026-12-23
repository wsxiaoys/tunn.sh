package keepawake

import (
	"os"
	"path/filepath"
	"strings"
)

// readLinuxPowerSupply inspects a Linux /sys/class/power_supply directory to
// determine whether the host has a battery and whether it is currently on AC
// power. When no Battery device is present (desktops, servers, VMs, or a
// missing/empty sysfs directory), hasBattery is false and onAC is true.
func readLinuxPowerSupply(sysfsRoot string) (hasBattery bool, onAC bool) {
	entries, err := os.ReadDir(sysfsRoot)
	if err != nil {
		return false, true
	}

	var (
		sawExternalSupply bool
		externalOnline    bool
		batteryNotDischg  bool
	)

	for _, e := range entries {
		dir := filepath.Join(sysfsRoot, e.Name())
		// Skip peripheral batteries/supplies (wireless mice, keyboards,
		// headsets, gamepads) which report scope="Device"; system supplies
		// report scope="System" or omit the scope attribute.
		if scopeBytes, err := os.ReadFile(filepath.Join(dir, "scope")); err == nil {
			if strings.EqualFold(strings.TrimSpace(string(scopeBytes)), "Device") {
				continue
			}
		}
		typBytes, err := os.ReadFile(filepath.Join(dir, "type"))
		if err != nil {
			continue
		}
		typ := strings.TrimSpace(string(typBytes))
		if strings.EqualFold(typ, "Battery") {
			hasBattery = true
			if statusBytes, err := os.ReadFile(filepath.Join(dir, "status")); err == nil {
				status := strings.TrimSpace(string(statusBytes))
				if status != "" && !strings.EqualFold(status, "Discharging") {
					batteryNotDischg = true
				}
			}
			continue
		}

		// Non-battery power supplies (Mains, USB, USB_PD, etc.) report AC
		// presence via their "online" attribute ("1" = connected).
		if onlineBytes, err := os.ReadFile(filepath.Join(dir, "online")); err == nil {
			sawExternalSupply = true
			if strings.TrimSpace(string(onlineBytes)) == "1" {
				externalOnline = true
			}
		}
	}

	if !hasBattery {
		return false, true
	}
	if sawExternalSupply {
		return true, externalOnline
	}
	return true, batteryNotDischg
}

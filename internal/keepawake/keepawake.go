// Package keepawake prevents the host OS from entering idle sleep while the
// tunn node daemon is running, using zero-cgo native mechanisms on macOS,
// Linux, and Windows.
package keepawake

import (
	"context"
	"io"
	"sync"
)

// Mode controls when the OS sleep inhibitor is held.
type Mode string

const (
	ModeAC     Mode = "ac"     // prevent sleep while on AC power (default)
	ModeAlways Mode = "always" // prevent idle sleep on AC and battery
	ModeOff    Mode = "off"    // disabled
)

// State reports the live status of the sleep inhibitor.
type State string

const (
	StateActive      State = "active"
	StateBattery     State = "battery"
	StateOff         State = "off"
	StateUnavailable State = "unavailable"
)

// Config configures a keep-awake inhibitor.
type Config struct {
	Mode     Mode
	Log      io.Writer
	OnChange func(State)
}

func normalizeMode(m Mode) Mode {
	switch m {
	case ModeAlways:
		return ModeAlways
	case ModeOff:
		return ModeOff
	default:
		return ModeAC
	}
}

// Start begins sleep inhibition according to cfg and returns an idempotent stop
// function that releases the OS assertion and waits for clean shutdown.
// Cancelling ctx also stops the inhibitor; calling stop afterwards is safe and
// guarantees the underlying assertion/child process has exited.
func Start(ctx context.Context, cfg Config) (stop func()) {
	cfg.Mode = normalizeMode(cfg.Mode)
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}

	var (
		mu       sync.Mutex
		hasState bool
		last     State
	)
	report := func(st State) {
		mu.Lock()
		if hasState && last == st {
			mu.Unlock()
			return
		}
		hasState = true
		last = st
		mu.Unlock()
		if cfg.OnChange != nil {
			cfg.OnChange(st)
		}
	}

	if cfg.Mode == ModeOff {
		report(StateOff)
		return func() {}
	}

	runCtx, cancel := context.WithCancel(ctx)
	wait := startPlatform(runCtx, cfg, report)

	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			if wait != nil {
				wait()
			}
		})
	}
}

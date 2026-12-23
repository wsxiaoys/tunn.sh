//go:build !darwin && !linux && !windows

package keepawake

import "context"

func startPlatform(_ context.Context, _ Config, report func(State)) func() {
	report(StateUnavailable)
	return func() {}
}

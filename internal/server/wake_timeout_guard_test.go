package server

import (
	"testing"
	"time"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/x/link"
)

func TestClientSignalTimeoutsOutlastServerWakeTimeout(t *testing.T) {
	cases := []struct {
		name    string
		timeout time.Duration
	}{
		{"link.PunchTimeout", link.PunchTimeout},
		{"link.RelaySignalTimeout", link.RelaySignalTimeout},
		{"diag.ResolveTimeout", diag.ResolveTimeout},
	}
	for _, tc := range cases {
		if tc.timeout <= defaultWakeTimeout {
			t.Errorf("%s=%v <= defaultWakeTimeout=%v: client signal budget aborts a cold wake", tc.name, tc.timeout, defaultWakeTimeout)
		}
	}
}

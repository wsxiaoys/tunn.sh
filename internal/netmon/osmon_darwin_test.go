//go:build darwin

package netmon

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestDarwinIsRelevantRouteMsg(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		buf  []byte
		want bool
	}{
		{name: "empty", buf: nil, want: false},
		{name: "short_3_bytes", buf: []byte{4, 0, 5}, want: false},
		{name: "rtm_newaddr", buf: []byte{4, 0, 5, unix.RTM_NEWADDR}, want: true},
		{name: "rtm_deladdr", buf: []byte{4, 0, 5, unix.RTM_DELADDR}, want: true},
		{name: "rtm_ifinfo", buf: []byte{4, 0, 5, unix.RTM_IFINFO}, want: true},
		{name: "rtm_add", buf: []byte{4, 0, 5, unix.RTM_ADD}, want: true},
		{name: "rtm_delete", buf: []byte{4, 0, 5, unix.RTM_DELETE}, want: true},
		{name: "rtm_change", buf: []byte{4, 0, 5, unix.RTM_CHANGE}, want: true},
		{name: "rtm_get_irrelevant", buf: []byte{4, 0, 5, unix.RTM_GET}, want: false},
		{name: "rtm_miss_irrelevant", buf: []byte{4, 0, 5, unix.RTM_MISS}, want: false},
		{name: "unknown_type", buf: []byte{4, 0, 5, 0xff}, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRelevantRouteMsg(tc.buf); got != tc.want {
				t.Fatalf("isRelevantRouteMsg(%v) = %v, want %v", tc.buf, got, tc.want)
			}
		})
	}
}

func TestDarwinOSMonitorOpenCloseIdempotent(t *testing.T) {
	t.Parallel()

	mon, err := newOSMonitor()
	if err != nil {
		t.Skipf("AF_ROUTE unavailable in environment: %v", err)
	}
	if mon.Events() == nil {
		t.Fatal("Events() returned nil channel")
	}
	if err := mon.Close(); err != nil {
		t.Fatalf("first Close() failed: %v", err)
	}
	if err := mon.Close(); err != nil {
		t.Fatalf("second Close() failed: %v", err)
	}
}

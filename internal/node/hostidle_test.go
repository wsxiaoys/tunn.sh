package node

import (
	"testing"
	"time"
)

// Verbatim excerpt around "HIDIdleTime" from a real macOS `ioreg -c IOHIDSystem`
// capture (/opt/data/cache/scratch/t_fed23ca3-ioreg-sample.txt, lines 2781-2791).
const ioregHIDSampleExcerpt = `    | | |   "IOMatchedAtBoot" = Yes
    | | |   "HIDServiceGlobalModifiersUsage" = 1
    | | |   "IOProviderClass" = "IOResources"
    | | |   "IOReportLegendPublic" = Yes
    | | |   "IOProbeScore" = 0
    | | |   "HIDIdleTime" = 153482500
    | | |   "HIDScrollCountIgnoreMomentumScrolls" = Yes
    | | |   "HIDScrollCountAccelerationFactor" = 163840
    | | |   "HIDServiceSupport" = Yes
    | | |   "HIDScrollCountMouseCanReset" = Yes
    | | |   "IOCFPlugInTypes" = {"0516B563-B15B-11DA-96EB-0014519758EF"="IOHIDFamily.kext/Contents/PlugIns/IOHIDNXEventRouter.plugin"}
`

func TestParseHIDIdleTime(t *testing.T) {
	t.Parallel()

	got, ok := parseHIDIdleTime([]byte(ioregHIDSampleExcerpt))
	want := 153482500 * time.Nanosecond
	if !ok || got != want {
		t.Fatalf("parseHIDIdleTime(sample) = (%v, %v), want (%v, true)", got, ok, want)
	}

	for _, tc := range []struct {
		name string
		in   string
	}{
		{name: "empty", in: ""},
		{name: "missing_property", in: "    | | |   \"IOProbeScore\" = 0\n"},
		{name: "non_numeric", in: "    | | |   \"HIDIdleTime\" = bogus\n"},
		{name: "negative", in: "    | | |   \"HIDIdleTime\" = -42\n"},
		{name: "missing_equals", in: "    | | |   \"HIDIdleTime\" 153482500\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if d, ok := parseHIDIdleTime([]byte(tc.in)); ok || d != 0 {
				t.Fatalf("parseHIDIdleTime(%q) = (%v, %v), want (0, false)", tc.in, d, ok)
			}
		})
	}
}

func TestParseXprintidle(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		in   string
		want time.Duration
	}{
		{name: "zero", in: "0\n", want: 0},
		{name: "milliseconds", in: "15250\n", want: 15250 * time.Millisecond},
		{name: "trimmed", in: "  4200 \r\n", want: 4200 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := parseXprintidle([]byte(tc.in))
			if !ok || got != tc.want {
				t.Fatalf("parseXprintidle(%q) = (%v, %v), want (%v, true)", tc.in, got, ok, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name string
		in   string
	}{
		{name: "empty", in: ""},
		{name: "whitespace", in: "   \n"},
		{name: "non_numeric", in: "error: cannot open display\n"},
		{name: "negative", in: "-100\n"},
		{name: "overflow", in: "9999999999999999999\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if d, ok := parseXprintidle([]byte(tc.in)); ok || d != 0 {
				t.Fatalf("parseXprintidle(%q) = (%v, %v), want (0, false)", tc.in, d, ok)
			}
		})
	}
}

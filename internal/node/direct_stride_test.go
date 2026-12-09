package node

import (
	"slices"
	"testing"

	"tunn.sh/internal/proto"
)

func TestExpandPredictedPorts(t *testing.T) {
	t.Parallel()

	portsOf := func(cands []proto.Candidate, host string) []int {
		var out []int
		for _, c := range cands {
			if c.Host == host {
				out = append(out, c.Port)
			}
		}
		return out
	}

	t.Run("positive stride", func(t *testing.T) {
		in := []proto.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 40001},
			{Type: proto.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 40002},
			{Type: "host", Host: "10.0.0.1", Port: 20001},
		}
		got := expandPredictedPorts(in)
		if len(got) > maxPunchCandidates {
			t.Fatalf("len(got) = %d, exceeds maxPunchCandidates=%d", len(got), maxPunchCandidates)
		}
		// pred = 40002 + (40002 - 40001) = 40003; window [39998..40008].
		ports := portsOf(got, "203.0.113.10")
		for want := 39998; want <= 40008; want++ {
			if !slices.Contains(ports, want) {
				t.Fatalf("predicted ports %v missing %d", ports, want)
			}
		}
		// Predicted center 40003 is emitted right after the (srflx, srflx-alt) pair.
		if got[2].Port != 40003 {
			t.Fatalf("first predicted port = %d, want 40003 (got=%+v)", got[2].Port, got)
		}
		// Host candidate is still preserved.
		if !slices.Contains(portsOf(got, "10.0.0.1"), 20001) {
			t.Fatalf("host candidate dropped: %+v", got)
		}
	})

	t.Run("negative stride", func(t *testing.T) {
		// Reversed dual-STUN ordering: p1=40002, p2=40001 => pred=40000.
		// Window [39995..40005] still covers p3=40003.
		in := []proto.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 40002},
			{Type: proto.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 40001},
		}
		got := expandPredictedPorts(in)
		ports := portsOf(got, "203.0.113.10")
		for want := 39995; want <= 40005; want++ {
			if !slices.Contains(ports, want) {
				t.Fatalf("negative stride ports %v missing %d", ports, want)
			}
		}
		if got[2].Port != 40000 {
			t.Fatalf("first predicted port = %d, want 40000", got[2].Port)
		}
	})

	t.Run("large negative stride", func(t *testing.T) {
		in := []proto.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 40010},
			{Type: proto.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 40000},
		}
		got := expandPredictedPorts(in)
		ports := portsOf(got, "203.0.113.10")
		for want := 39985; want <= 39995; want++ {
			if !slices.Contains(ports, want) {
				t.Fatalf("large negative stride ports %v missing %d", ports, want)
			}
		}
	})

	t.Run("clamped at port bounds", func(t *testing.T) {
		low := expandPredictedPorts([]proto.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 3},
			{Type: proto.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 2},
		})
		for _, c := range low {
			if c.Port < 1 || c.Port > 65535 {
				t.Fatalf("low-bound port out of range: %+v", c)
			}
		}
		if !slices.Contains(portsOf(low, "203.0.113.10"), 1) {
			t.Fatalf("low-bound ports %v missing 1", portsOf(low, "203.0.113.10"))
		}

		high := expandPredictedPorts([]proto.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 65533},
			{Type: proto.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 65534},
		})
		for _, c := range high {
			if c.Port < 1 || c.Port > 65535 {
				t.Fatalf("high-bound port out of range: %+v", c)
			}
		}
		if !slices.Contains(portsOf(high, "203.0.113.10"), 65535) {
			t.Fatalf("high-bound ports %v missing 65535", portsOf(high, "203.0.113.10"))
		}

		wild := expandPredictedPorts([]proto.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 1000},
			{Type: proto.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 65000},
		})
		for _, c := range wild {
			if c.Port < 1 || c.Port > 65535 {
				t.Fatalf("wild-stride port out of range: %+v", c)
			}
		}
		if len(wild) != 2 {
			t.Fatalf("wild-stride len = %d, want 2 (no bogus ports emitted): %+v", len(wild), wild)
		}
	})

	t.Run("bounded by maxPunchCandidates", func(t *testing.T) {
		in := []proto.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 40000},
			{Type: proto.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 40010},
		}
		for i := 1; i <= 14; i++ {
			in = append(in, proto.Candidate{Type: "host", Host: "10.0.0.1", Port: 20000 + i})
		}
		got := usableCandidates(in)
		if len(got) != maxPunchCandidates {
			t.Fatalf("len(got) = %d, want %d", len(got), maxPunchCandidates)
		}
		if !slices.Contains(portsOf(got, "203.0.113.10"), 40020) {
			t.Fatalf("predicted port 40020 crowded out by host candidates: %+v", got)
		}
	})

	t.Run("no expansion without valid pair", func(t *testing.T) {
		// Single srflx (cone caller).
		cone := []proto.Candidate{{Type: "srflx", Host: "203.0.113.10", Port: 40001}}
		if got := usableCandidates(cone); len(got) != 1 {
			t.Fatalf("cone got %+v, want 1 candidate", got)
		}
		// Different hosts.
		diffHost := []proto.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 40001},
			{Type: proto.CandidateSRFLXAlt, Host: "203.0.113.11", Port: 40002},
		}
		if got := usableCandidates(diffHost); len(got) != 2 {
			t.Fatalf("different hosts got %+v, want 2 candidates", got)
		}
		// Same port.
		samePort := []proto.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 40001},
			{Type: proto.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 40001},
		}
		if got := usableCandidates(samePort); len(got) != 2 {
			t.Fatalf("same port got %+v, want 2 candidates", got)
		}
	})
}

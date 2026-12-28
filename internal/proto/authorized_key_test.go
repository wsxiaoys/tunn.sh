package proto

import "testing"

func TestFormatAndParseAuthorizedKey(t *testing.T) {
	t.Parallel()
	base := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKeyMaterial"

	cases := []struct {
		name        string
		key         string
		id          PeerIdentity
		wantLine    string
		wantComment string
		wantKind    string
		wantDisplay string
	}{
		{
			name:        "empty identity",
			key:         "  " + base + "  ",
			id:          PeerIdentity{},
			wantLine:    base,
			wantComment: "",
			wantKind:    "unknown",
			wantDisplay: "abcdef123456",
		},
		{
			name:        "node only",
			key:         base,
			id:          PeerIdentity{Node: "worker-a"},
			wantLine:    base + " node=worker-a",
			wantComment: "node=worker-a",
			wantKind:    "node",
			wantDisplay: "worker-a",
		},
		{
			name:        "device only",
			key:         base,
			id:          PeerIdentity{Device: "laptop-1"},
			wantLine:    base + " device=laptop-1",
			wantComment: "device=laptop-1",
			wantKind:    "device",
			wantDisplay: "laptop-1",
		},
		{
			name:        "both node and device",
			key:         base,
			id:          PeerIdentity{Node: "worker-a", Device: "laptop-1"},
			wantLine:    base + " device=laptop-1&node=worker-a",
			wantComment: "device=laptop-1&node=worker-a",
			wantKind:    "node",
			wantDisplay: "worker-a",
		},
		{
			name:        "device with spaces and special chars",
			key:         base,
			id:          PeerIdentity{Device: "dev tablet & phone (pro)"},
			wantLine:    base + " device=dev+tablet+%26+phone+%28pro%29",
			wantComment: "device=dev+tablet+%26+phone+%28pro%29",
			wantKind:    "device",
			wantDisplay: "dev tablet & phone (pro)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FormatAuthorizedKey(tc.key, tc.id)
			if got != tc.wantLine {
				t.Fatalf("FormatAuthorizedKey = %q, want %q", got, tc.wantLine)
			}
			parsed := ParseAuthorizedKeyComment(tc.wantComment)
			if parsed != tc.id {
				t.Fatalf("ParseAuthorizedKeyComment(%q) = %+v, want %+v", tc.wantComment, parsed, tc.id)
			}
			if gotKind := parsed.Kind(); gotKind != tc.wantKind {
				t.Fatalf("Kind() = %q, want %q", gotKind, tc.wantKind)
			}
			if gotDisp := parsed.DisplayName("SHA256:abcdef1234567890"); gotDisp != tc.wantDisplay {
				t.Fatalf("DisplayName = %q, want %q", gotDisp, tc.wantDisplay)
			}
		})
	}
}

func TestParseAuthorizedKeyCommentLegacyAndMalformed(t *testing.T) {
	t.Parallel()
	for _, comment := range []string{
		"",
		"   ",
		"user@example.com",
		"plain legacy comment",
		"node",
		"device",
		"%zz=invalid",
		"other=value",
	} {
		if got := ParseAuthorizedKeyComment(comment); got != (PeerIdentity{}) {
			t.Errorf("ParseAuthorizedKeyComment(%q) = %+v, want zero", comment, got)
		}
	}
}

func TestPeerIdentityDisplayNameFallback(t *testing.T) {
	t.Parallel()
	var zero PeerIdentity
	if got := zero.DisplayName("SHA256:short"); got != "short" {
		t.Fatalf("DisplayName(short) = %q, want short", got)
	}
	if got := zero.DisplayName("SHA256:0123456789abcdef"); got != "0123456789ab" {
		t.Fatalf("DisplayName(long) = %q, want 0123456789ab", got)
	}
	if got := zero.DisplayName(""); got != "unknown" {
		t.Fatalf("DisplayName(empty) = %q, want unknown", got)
	}
}

func TestFormatAuthorizedKeyStripsExistingCommentAndIsIdempotent(t *testing.T) {
	t.Parallel()
	base := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKeyMaterial"
	id := PeerIdentity{Node: "worker-a", Device: "laptop-1"}

	// Stripping a legacy comment before appending the encoded identity.
	withLegacy := base + " user@legacy-host extra comment"
	got := FormatAuthorizedKey(withLegacy, id)
	want := base + " device=laptop-1&node=worker-a"
	if got != want {
		t.Fatalf("FormatAuthorizedKey(legacy) = %q, want %q", got, want)
	}

	// Double-formatting is idempotent.
	if again := FormatAuthorizedKey(got, id); again != want {
		t.Fatalf("double FormatAuthorizedKey = %q, want %q", again, want)
	}

	// Formatting with empty identity strips any prior comment cleanly.
	if stripped := FormatAuthorizedKey(got, PeerIdentity{}); stripped != base {
		t.Fatalf("FormatAuthorizedKey(empty id) = %q, want %q", stripped, base)
	}
}

package expose_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"strings"
	"testing"

	"tunn.sh/internal/expose"
)

var testHostKey = []byte("0123456789abcdef0123456789abcdef")

func isLowerBase32(s string) bool {
	if len(s) != expose.HostSuffixLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '2' && c <= '7')) {
			return false
		}
	}
	return true
}

func TestBuildHostLabel(t *testing.T) {
	t.Parallel()

	const roomID = "amber-otter-3k9m2a"
	exactName := strings.Repeat("a", expose.MaxNameLen)     // 54 chars -> 54 + 1 + 8 = 63
	tooLongName := strings.Repeat("a", expose.MaxNameLen+1) // 55 chars -> 64 (rejected)

	// Reference expected suffix for (testHostKey, roomID, "web").
	mac := hmac.New(sha256.New, testHostKey)
	_, _ = mac.Write([]byte(roomID + "\x00" + "web"))
	wantWebSuffix := base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding).EncodeToString(mac.Sum(nil)[:5])

	gotWeb, err := expose.BuildHostLabel(testHostKey, roomID, "web")
	if err != nil {
		t.Fatalf("BuildHostLabel(web): %v", err)
	}
	if gotWeb != "web-"+wantWebSuffix {
		t.Fatalf("BuildHostLabel(web) = %q, want %q", gotWeb, "web-"+wantWebSuffix)
	}
	if strings.Contains(gotWeb, roomID) {
		t.Fatalf("BuildHostLabel(%q, web) = %q leaked roomID", roomID, gotWeb)
	}

	// Deterministic across repeated calls and case-insensitive normalization of roomID & name.
	gotWebUpper, err := expose.BuildHostLabel(testHostKey, "Amber-Otter-3K9M2A", "WEB")
	if err != nil {
		t.Fatalf("BuildHostLabel uppercase: %v", err)
	}
	if gotWebUpper != gotWeb {
		t.Fatalf("case-normalized label = %q, want %q", gotWebUpper, gotWeb)
	}

	// Distinct suffixes when name differs (same room), roomID differs (same name), or hostKey differs.
	gotAPI, err := expose.BuildHostLabel(testHostKey, roomID, "api")
	if err != nil {
		t.Fatalf("BuildHostLabel(api): %v", err)
	}
	gotOtherRoom, err := expose.BuildHostLabel(testHostKey, "brisk-otter-9z8y7x", "web")
	if err != nil {
		t.Fatalf("BuildHostLabel(other room): %v", err)
	}
	otherKey := []byte("fedcba9876543210fedcba9876543210")
	gotOtherKey, err := expose.BuildHostLabel(otherKey, roomID, "web")
	if err != nil {
		t.Fatalf("BuildHostLabel(other key): %v", err)
	}
	suffixOf := func(label, prefix string) string {
		t.Helper()
		s, ok := strings.CutPrefix(label, prefix+"-")
		if !ok || !isLowerBase32(s) {
			t.Fatalf("label %q does not match %s-<8-char-base32>", label, prefix)
		}
		return s
	}
	webSuf := suffixOf(gotWeb, "web")
	apiSuf := suffixOf(gotAPI, "api")
	otherRoomSuf := suffixOf(gotOtherRoom, "web")
	otherKeySuf := suffixOf(gotOtherKey, "web")
	if webSuf == apiSuf {
		t.Fatalf("same-room different names produced identical suffix %q", webSuf)
	}
	if webSuf == otherRoomSuf {
		t.Fatalf("different rooms produced identical suffix %q", webSuf)
	}
	if webSuf == otherKeySuf {
		t.Fatalf("different host keys produced identical suffix %q", webSuf)
	}

	// Valid names accepted and produce "<normName>-<8-char-base32>".
	validCases := []struct {
		desc       string
		roomID     string
		name       string
		wantPrefix string
	}{
		{desc: "simple named bind", roomID: roomID, name: "web", wantPrefix: "web"},
		{desc: "named bind with digits and hyphen", roomID: roomID, name: "api-v2", wantPrefix: "api-v2"},
		{desc: "single char name letter", roomID: roomID, name: "a", wantPrefix: "a"},
		{desc: "single char name digit", roomID: roomID, name: "0", wantPrefix: "0"},
		{desc: "uppercase name normalized", roomID: roomID, name: "Web-UI", wantPrefix: "web-ui"},
		{desc: "exact 54 char name -> 63 char label", roomID: roomID, name: exactName, wantPrefix: exactName},
		{desc: "literal default name allowed", roomID: roomID, name: "default", wantPrefix: "default"},
	}
	for _, tc := range validCases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			got, err := expose.BuildHostLabel(testHostKey, tc.roomID, tc.name)
			if err != nil {
				t.Fatalf("BuildHostLabel(%q, %q) unexpected err = %v", tc.roomID, tc.name, err)
			}
			suf, ok := strings.CutPrefix(got, tc.wantPrefix+"-")
			if !ok || !isLowerBase32(suf) {
				t.Fatalf("BuildHostLabel(%q, %q) = %q, want %s-<8-char-base32>", tc.roomID, tc.name, got, tc.wantPrefix)
			}
			if len(got) > expose.MaxLabelLen {
				t.Fatalf("label %q exceeds MaxLabelLen (%d)", got, expose.MaxLabelLen)
			}
			if strings.Contains(got, strings.ToLower(tc.roomID)) {
				t.Fatalf("label %q leaked roomID %q", got, tc.roomID)
			}
		})
	}

	// Exact max length boundary check.
	gotExact, err := expose.BuildHostLabel(testHostKey, roomID, exactName)
	if err != nil {
		t.Fatalf("BuildHostLabel(54-char name): %v", err)
	}
	if len(gotExact) != expose.MaxLabelLen {
		t.Fatalf("len(54-char label) = %d, want %d", len(gotExact), expose.MaxLabelLen)
	}

	// Error cases.
	errCases := []struct {
		desc    string
		hostKey []byte
		roomID  string
		name    string
		wantErr error
	}{
		{desc: "nil hostKey rejected", hostKey: nil, roomID: roomID, name: "web", wantErr: expose.ErrMissingHostKey},
		{desc: "empty hostKey rejected", hostKey: []byte{}, roomID: roomID, name: "web", wantErr: expose.ErrMissingHostKey},
		{desc: "empty name rejected", hostKey: testHostKey, roomID: roomID, name: "", wantErr: expose.ErrInvalidName},
		{desc: "55 char name rejected", hostKey: testHostKey, roomID: roomID, name: tooLongName, wantErr: expose.ErrInvalidName},
		{desc: "leading hyphen rejected", hostKey: testHostKey, roomID: roomID, name: "-web", wantErr: expose.ErrInvalidName},
		{desc: "trailing hyphen rejected", hostKey: testHostKey, roomID: roomID, name: "web-", wantErr: expose.ErrInvalidName},
		{desc: "lone hyphen rejected", hostKey: testHostKey, roomID: roomID, name: "-", wantErr: expose.ErrInvalidName},
		{desc: "underscore rejected", hostKey: testHostKey, roomID: roomID, name: "web_1", wantErr: expose.ErrInvalidName},
		{desc: "dot rejected", hostKey: testHostKey, roomID: roomID, name: "a.b", wantErr: expose.ErrInvalidName},
		{desc: "space rejected", hostKey: testHostKey, roomID: roomID, name: "web app", wantErr: expose.ErrInvalidName},
		{desc: "leading space rejected", hostKey: testHostKey, roomID: roomID, name: " web", wantErr: expose.ErrInvalidName},
		{desc: "slash rejected", hostKey: testHostKey, roomID: roomID, name: "web/1", wantErr: expose.ErrInvalidName},
		{desc: "colon rejected", hostKey: testHostKey, roomID: roomID, name: "web:80", wantErr: expose.ErrInvalidName},
		{desc: "non-ascii rejected", hostKey: testHostKey, roomID: roomID, name: "w\u00e9b", wantErr: expose.ErrInvalidName},
		{desc: "empty roomID rejected", hostKey: testHostKey, roomID: "", name: "web", wantErr: expose.ErrInvalidRoomID},
		{desc: "invalid roomID underscore rejected", hostKey: testHostKey, roomID: "room_1", name: "web", wantErr: expose.ErrInvalidRoomID},
		{desc: "invalid roomID leading hyphen rejected", hostKey: testHostKey, roomID: "-room", name: "web", wantErr: expose.ErrInvalidRoomID},
		{desc: "invalid roomID dot rejected", hostKey: testHostKey, roomID: "room.1", name: "web", wantErr: expose.ErrInvalidRoomID},
		{desc: "overlong roomID rejected", hostKey: testHostKey, roomID: strings.Repeat("r", 64), name: "web", wantErr: expose.ErrInvalidRoomID},
	}
	for _, tc := range errCases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			if _, err := expose.BuildHostLabel(tc.hostKey, tc.roomID, tc.name); !errors.Is(err, tc.wantErr) {
				t.Fatalf("BuildHostLabel(%q, %q) err = %v, want %v", tc.roomID, tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestValidateNameAndNormalizeHostLabel(t *testing.T) {
	t.Parallel()

	if got, err := expose.ValidateName("App-1"); err != nil || got != "app-1" {
		t.Fatalf("ValidateName(App-1) = (%q, %v), want (app-1, nil)", got, err)
	}
	max54 := strings.Repeat("a", expose.MaxNameLen)
	if got, err := expose.ValidateName(max54); err != nil || got != max54 {
		t.Fatalf("ValidateName(54 chars) = (%q, %v)", got, err)
	}
	if _, err := expose.ValidateName(""); !errors.Is(err, expose.ErrInvalidName) {
		t.Fatalf("ValidateName empty err = %v, want ErrInvalidName", err)
	}
	if _, err := expose.ValidateName(strings.Repeat("x", expose.MaxNameLen+1)); !errors.Is(err, expose.ErrInvalidName) {
		t.Fatalf("ValidateName 55 chars err = %v, want ErrInvalidName", err)
	}

	if got, err := expose.NormalizeHostLabel("WEB-ABCDEF23"); err != nil || got != "web-abcdef23" {
		t.Fatalf("NormalizeHostLabel = (%q, %v)", got, err)
	}
	if _, err := expose.NormalizeHostLabel("bad.label"); !errors.Is(err, expose.ErrInvalidName) {
		t.Fatalf("NormalizeHostLabel(bad.label) err = %v, want ErrInvalidName", err)
	}
}

func TestExtractNameAndConflictError(t *testing.T) {
	t.Parallel()

	const roomID = "amber-otter-3k9m2a"
	for _, name := range []string{"a", "0", "web", "api-v2", strings.Repeat("a", expose.MaxNameLen)} {
		label, err := expose.BuildHostLabel(testHostKey, roomID, name)
		if err != nil {
			t.Fatalf("BuildHostLabel(%q): %v", name, err)
		}
		got, ok := expose.ExtractName(label)
		if !ok || got != name {
			t.Fatalf("ExtractName(%q) = (%q, %v), want (%q, true)", label, got, ok, name)
		}
		gotUpper, ok := expose.ExtractName(strings.ToUpper(label))
		if !ok || gotUpper != name {
			t.Fatalf("ExtractName(upper %q) = (%q, %v), want (%q, true)", label, gotUpper, ok, name)
		}
	}

	for _, bad := range []string{
		"",
		"web",
		"-abcdefgh",
		"web-12345678", // base32 suffix forbids 1 and 8
		"web-abcdefg",  // 7-char suffix
		"web_1-abcdefgh",
		"-web-abcdefgh",
		"web--abcdefgh", // trailing hyphen in name
		strings.Repeat("a", expose.MaxNameLen+1) + "-abcdefgh",
	} {
		if got, ok := expose.ExtractName(bad); ok {
			t.Errorf("ExtractName(%q) = (%q, true), want false", bad, got)
		}
	}

	ce := &expose.ConflictError{HostLabel: "web-abcdefgh", Name: "web", MemberKey: "ssh-ed25519 AAAA"}
	if !errors.Is(ce, expose.ErrConflict) {
		t.Fatal("ConflictError must unwrap to ErrConflict")
	}
	var target *expose.ConflictError
	if !errors.As(ce, &target) || target.HostLabel != "web-abcdefgh" || target.Name != "web" || target.MemberKey != "ssh-ed25519 AAAA" {
		t.Fatalf("errors.As(ConflictError) = %+v", target)
	}
}

func TestNormalizeDomain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in, want string
	}{
		{"", ""},
		{"   ", ""},
		{"...", ""},
		{"expose.example.com", "expose.example.com"},
		{"  .Expose.Example.COM.  ", "expose.example.com"},
		{"..WEB.EXAMPLE.ORG..", "web.example.org"},
	} {
		if got := expose.NormalizeDomain(tc.in); got != tc.want {
			t.Errorf("NormalizeDomain(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

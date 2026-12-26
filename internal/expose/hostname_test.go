package expose_test

import (
	"errors"
	"strings"
	"testing"

	"tunn.sh/internal/expose"
)

func TestBuildHostLabel(t *testing.T) {
	t.Parallel()

	const roomID = "amber-otter-3k9m2a" // 18 chars
	// Max name length for 18-char roomID: 63 - 1 (hyphen) - 18 = 44 chars
	exactName := strings.Repeat("a", 44)
	tooLongName := strings.Repeat("a", 45)

	cases := []struct {
		desc    string
		roomID  string
		name    string
		want    string
		wantErr error
	}{
		{desc: "default empty name", roomID: roomID, name: "", want: roomID},
		{desc: "default uppercase roomID normalized", roomID: "Amber-Otter-3K9M2A", name: "", want: roomID},
		{desc: "simple named bind", roomID: roomID, name: "web", want: "web-" + roomID},
		{desc: "named bind with digits and hyphen", roomID: roomID, name: "api-v2", want: "api-v2-" + roomID},
		{desc: "single char name letter", roomID: roomID, name: "a", want: "a-" + roomID},
		{desc: "single char name digit", roomID: roomID, name: "0", want: "0-" + roomID},
		{desc: "uppercase name normalized", roomID: roomID, name: "Web-UI", want: "web-ui-" + roomID},
		{desc: "exact 63 char total label", roomID: roomID, name: exactName, want: exactName + "-" + roomID},
		{desc: "64 char total label rejected", roomID: roomID, name: tooLongName, wantErr: expose.ErrInvalidName},
		{desc: "leading hyphen rejected", roomID: roomID, name: "-web", wantErr: expose.ErrInvalidName},
		{desc: "trailing hyphen rejected", roomID: roomID, name: "web-", wantErr: expose.ErrInvalidName},
		{desc: "lone hyphen rejected", roomID: roomID, name: "-", wantErr: expose.ErrInvalidName},
		{desc: "underscore rejected", roomID: roomID, name: "web_1", wantErr: expose.ErrInvalidName},
		{desc: "dot rejected", roomID: roomID, name: "a.b", wantErr: expose.ErrInvalidName},
		{desc: "space rejected", roomID: roomID, name: "web app", wantErr: expose.ErrInvalidName},
		{desc: "leading space rejected", roomID: roomID, name: " web", wantErr: expose.ErrInvalidName},
		{desc: "slash rejected", roomID: roomID, name: "web/1", wantErr: expose.ErrInvalidName},
		{desc: "colon rejected", roomID: roomID, name: "web:80", wantErr: expose.ErrInvalidName},
		{desc: "non-ascii rejected", roomID: roomID, name: "w\u00e9b", wantErr: expose.ErrInvalidName},
		{desc: "empty roomID rejected", roomID: "", name: "web", wantErr: expose.ErrInvalidRoomID},
		{desc: "invalid roomID underscore rejected", roomID: "room_1", name: "", wantErr: expose.ErrInvalidRoomID},
		{desc: "invalid roomID leading hyphen rejected", roomID: "-room", name: "", wantErr: expose.ErrInvalidRoomID},
		{desc: "invalid roomID dot rejected", roomID: "room.1", name: "", wantErr: expose.ErrInvalidRoomID},
		{desc: "overlong roomID rejected", roomID: strings.Repeat("r", 64), name: "", wantErr: expose.ErrInvalidRoomID},
	}

	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			got, err := expose.BuildHostLabel(tc.roomID, tc.name)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("BuildHostLabel(%q, %q) err = %v, want %v", tc.roomID, tc.name, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("BuildHostLabel(%q, %q) unexpected err = %v", tc.roomID, tc.name, err)
			}
			if got != tc.want {
				t.Fatalf("BuildHostLabel(%q, %q) = %q, want %q", tc.roomID, tc.name, got, tc.want)
			}
			if len(got) > expose.MaxLabelLen {
				t.Fatalf("label %q exceeds MaxLabelLen (%d)", got, expose.MaxLabelLen)
			}
		})
	}
}

func TestValidateNameAndNormalizeHostLabel(t *testing.T) {
	t.Parallel()

	if got, err := expose.ValidateName("App-1"); err != nil || got != "app-1" {
		t.Fatalf("ValidateName(App-1) = (%q, %v), want (app-1, nil)", got, err)
	}
	if _, err := expose.ValidateName(""); !errors.Is(err, expose.ErrInvalidName) {
		t.Fatalf("ValidateName empty err = %v, want ErrInvalidName", err)
	}
	if _, err := expose.ValidateName(strings.Repeat("x", 64)); !errors.Is(err, expose.ErrInvalidName) {
		t.Fatalf("ValidateName 64 chars err = %v, want ErrInvalidName", err)
	}

	if got, err := expose.NormalizeHostLabel("WEB-Amber-Otter-3k9m2a"); err != nil || got != "web-amber-otter-3k9m2a" {
		t.Fatalf("NormalizeHostLabel = (%q, %v)", got, err)
	}
	if _, err := expose.NormalizeHostLabel("bad.label"); !errors.Is(err, expose.ErrInvalidName) {
		t.Fatalf("NormalizeHostLabel(bad.label) err = %v, want ErrInvalidName", err)
	}
}

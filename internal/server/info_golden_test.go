package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestRoomInfoGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "proto", "testdata", "room_info.json"))
	if err != nil {
		t.Fatalf("read golden fixture: %v", err)
	}

	var got infoOutput
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal golden fixture: %v", err)
	}

	if got.Room != "calm-otter-42" {
		t.Errorf("Room = %q, want calm-otter-42", got.Room)
	}
	if got.Self != "dev" {
		t.Errorf("Self = %q, want dev", got.Self)
	}
	if len(got.Nodes) != 2 {
		t.Fatalf("len(Nodes) = %d, want 2", len(got.Nodes))
	}

	n0 := got.Nodes[0]
	if n0.Name != "workstation-a" || !n0.Online || n0.Platform != "linux/amd64" ||
		n0.Note != "primary dev box" ||
		n0.HostKey != "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB" ||
		n0.NAT != "endpoint-independent" || n0.Shell != "herdr" || n0.Region != "sjc" {
		t.Errorf("Nodes[0] = %+v, unexpected fields", n0)
	}
	wantSince := time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC)
	if n0.Since == nil || !n0.Since.Equal(wantSince) {
		t.Errorf("Nodes[0].Since = %v, want %v", n0.Since, wantSince)
	}
	if n0.Blob == nil {
		t.Fatal("Nodes[0].Blob is nil, want populated blob")
	}
	if n0.Blob.CT != "dGVzdC1jaXBoZXJ0ZXh0" || n0.Blob.Sig != "dGVzdC1zaWduYXR1cmU=" {
		t.Errorf("Nodes[0].Blob = %+v, unexpected ct/sig", n0.Blob)
	}
	wantKeys := map[string]string{
		"SHA256:testfingerprint0000000000000000000000000000": "dGVzdC1zZWFsZWQtZGVr",
	}
	if !reflect.DeepEqual(n0.Blob.Keys, wantKeys) {
		t.Errorf("Nodes[0].Blob.Keys = %+v, want %+v", n0.Blob.Keys, wantKeys)
	}

	n1 := got.Nodes[1]
	if n1.Name != "build-box" || n1.Online || n1.Platform != "" || n1.Note != "" ||
		n1.HostKey != "" || n1.NAT != "" || n1.Shell != "" || n1.Region != "" ||
		n1.Since != nil || n1.Blob != nil {
		t.Errorf("Nodes[1] = %+v, want minimal offline node", n1)
	}

	marshaled, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal infoOutput: %v", err)
	}
	var wantDoc, gotDoc any
	if err := json.Unmarshal(raw, &wantDoc); err != nil {
		t.Fatalf("unmarshal fixture as generic JSON: %v", err)
	}
	if err := json.Unmarshal(marshaled, &gotDoc); err != nil {
		t.Fatalf("unmarshal marshaled infoOutput as generic JSON: %v", err)
	}
	if !reflect.DeepEqual(gotDoc, wantDoc) {
		t.Errorf("round-trip JSON mismatch:\ngot:  %s\nwant: %s", marshaled, raw)
	}
}

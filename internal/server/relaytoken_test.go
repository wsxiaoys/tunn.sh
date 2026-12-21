package server

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"testing"
	"time"
)

func TestRelayTokenGoldenVectors(t *testing.T) {
	t.Parallel()

	const (
		seedHex      = "e61eeab5d89d606b26a8e99767adb37b2172e286a111262109725a32ddafcfc8"
		wantPubB64   = "ynsz6EU7P7xQ3ozKj5jdt2SmnOT6gsr9b5yhykk7Zus="
		roomID       = "room-golden-1"
		wantRoomHash = "a236f424e34dc280"
		vni          = uint32(0x0a0b0c)
		expUnix      = int64(1767225600)
		wantRoleA    = "AAoLDGlVuQBBojb0JONNwoBB1mkxciNa_4epdntZia4DRRZBg03SujKn9AwlfYuOr_FUBtoG2iR3o_Fjiqo9NqVJzTZoyQx-HfL00O1FHGME"
		wantRoleB    = "AAoLDGlVuQBCojb0JONNwoC8IPzQPHJ0lin0NKWkutze19Pmztwz3Z5huYGUe0fwXatrEZlcYiCpsdKHWPzWlEvK7p4ewE3HX9Qj6GBIWN8L"
	)

	seed, err := hex.DecodeString(seedHex)
	if err != nil {
		t.Fatal(err)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)

	if gotPub := base64.StdEncoding.EncodeToString(pub); gotPub != wantPubB64 {
		t.Fatalf("pubkey = %q, want %q", gotPub, wantPubB64)
	}

	rh := roomHash(roomID)
	if gotRH := hex.EncodeToString(rh[:]); gotRH != wantRoomHash {
		t.Fatalf("roomHash(%q) = %q, want %q", roomID, gotRH, wantRoomHash)
	}

	exp := time.Unix(expUnix, 0).UTC()
	tokA, err := signRelayToken(priv, vni, roomID, relayTokenRoleA, exp)
	if err != nil {
		t.Fatalf("signRelayToken(A): %v", err)
	}
	if len(tokA) != relayTokenLen {
		t.Fatalf("len(tokA) = %d, want %d", len(tokA), relayTokenLen)
	}
	if tokA != wantRoleA {
		t.Fatalf("role A token =\n  %s\nwant:\n  %s", tokA, wantRoleA)
	}

	tokB, err := signRelayToken(priv, vni, roomID, relayTokenRoleB, exp)
	if err != nil {
		t.Fatalf("signRelayToken(B): %v", err)
	}
	if len(tokB) != relayTokenLen {
		t.Fatalf("len(tokB) = %d, want %d", len(tokB), relayTokenLen)
	}
	if tokB != wantRoleB {
		t.Fatalf("role B token =\n  %s\nwant:\n  %s", tokB, wantRoleB)
	}

	for _, tc := range []struct {
		name string
		tok  string
		role byte
	}{
		{"roleA", tokA, relayTokenRoleA},
		{"roleB", tokB, relayTokenRoleB},
	} {
		claims, err := parseRelayToken(pub, tc.tok)
		if err != nil {
			t.Fatalf("parseRelayToken(%s): %v", tc.name, err)
		}
		if claims.VNI != vni || !claims.Exp.Equal(exp) || claims.Role != tc.role || claims.RoomHash != rh {
			t.Fatalf("parseRelayToken(%s) = %+v, want vni=%#x exp=%v role=%q roomHash=%x",
				tc.name, claims, vni, exp, tc.role, rh)
		}
	}

	// Tampered token (flip one character in payload and one in signature).
	tamperedPayload := "B" + tokA[1:]
	if _, err := parseRelayToken(pub, tamperedPayload); err == nil {
		t.Fatal("parseRelayToken accepted tampered payload")
	}
	tamperedSig := tokA[:len(tokA)-1] + "A"
	if tamperedSig == tokA {
		tamperedSig = tokA[:len(tokA)-1] + "B"
	}
	if _, err := parseRelayToken(pub, tamperedSig); err == nil {
		t.Fatal("parseRelayToken accepted tampered signature")
	}

	// Wrong public key.
	wrongPub := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)).Public().(ed25519.PublicKey)
	if _, err := parseRelayToken(wrongPub, tokA); err == nil {
		t.Fatal("parseRelayToken accepted token verified with wrong public key")
	}

	// Wrong length.
	if _, err := parseRelayToken(pub, tokA[:len(tokA)-1]); err == nil {
		t.Fatal("parseRelayToken accepted truncated token")
	}
}

func TestSignRelayTokenErrors(t *testing.T) {
	t.Parallel()

	exp := time.Unix(1767225600, 0).UTC()
	for _, key := range []ed25519.PrivateKey{
		nil,
		make(ed25519.PrivateKey, 0),
		make(ed25519.PrivateKey, ed25519.SeedSize),
		make(ed25519.PrivateKey, ed25519.PrivateKeySize-1),
	} {
		if _, err := signRelayToken(key, 1, "room-1", relayTokenRoleA, exp); err == nil {
			t.Fatalf("signRelayToken(len=%d) succeeded, want error", len(key))
		}
	}

	priv := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	if _, err := signRelayToken(priv, 1, "room-1", 'C', exp); err == nil {
		t.Fatal("signRelayToken(role='C') succeeded, want error")
	}
}

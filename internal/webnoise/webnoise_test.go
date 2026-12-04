package webnoise

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/pushbox"
	"tunn.sh/internal/webproto"
)

var update = flag.Bool("update", false, "rewrite testdata/webproto/vectors.json")

const vectorsPath = "../../testdata/webproto/vectors.json"

// Vectors are shared with web/app (vitest): same keys and ephemerals must give
// byte-identical handshakes and transport messages on both sides.
type Vectors struct {
	Noise struct {
		Prologue      string `json:"prologue"`
		InitSeed      string `json:"init_seed"`
		RespSeed      string `json:"resp_seed"`
		InitEd25519   string `json:"init_ed25519"`
		RespEd25519   string `json:"resp_ed25519"`
		InitX25519    string `json:"init_x25519"`
		RespX25519    string `json:"resp_x25519"`
		InitEphemeral string `json:"init_ephemeral"`
		RespEphemeral string `json:"resp_ephemeral"`
		Msg1          string `json:"msg1"`
		Msg2          string `json:"msg2"`
		Transport     []struct {
			From    string `json:"from"` // "initiator" / "responder"
			Type    int    `json:"type"`
			Payload string `json:"payload"`
			Wire    string `json:"wire"` // length prefix + ciphertext
		} `json:"transport"`
	} `json:"noise"`
	SignIn struct {
		Seed    string `json:"seed"`
		Key     string `json:"key"` // authorized_keys form
		FP      string `json:"fingerprint"`
		Nonce   string `json:"nonce"`
		Origin  string `json:"origin"`
		Host    string `json:"host"`
		Message string `json:"message"`
		Sig     string `json:"sig"`
	} `json:"signin"`
	Frames struct {
		Size     string `json:"size_80x24"`
		ExitZero string `json:"exit_0"`
		ExitNeg  string `json:"exit_-1"`
		ExecRun  string `json:"exec_run"`
		ExecData string `json:"exec_data"`
		ExecExit string `json:"exec_exit"`
	} `json:"frames"`
	Push struct {
		Register          string `json:"register"`
		HeartbeatWatching string `json:"heartbeat_watching"`
		HeartbeatHidden   string `json:"heartbeat_hidden"`
		BoxSeed           string `json:"box_seed"`
		BoxPlaintext      string `json:"box_plaintext"`
		BoxCiphertextB64  string `json:"box_ciphertext_b64"`
	} `json:"push"`
}

func seed(label string) []byte {
	h := sha256.Sum256([]byte("tunn vector " + label))
	return h[:]
}

// pipe is an in-memory duplex recording what each side writes.
type rec struct {
	io.ReadWriter
	w bytes.Buffer
}

func (r *rec) Write(p []byte) (int, error) {
	r.w.Write(p)
	return r.ReadWriter.Write(p)
}

func run(t *testing.T) Vectors {
	var v Vectors
	initKey := ed25519.NewKeyFromSeed(seed("init"))
	respKey := ed25519.NewKeyFromSeed(seed("resp"))
	ik, err := Keypair(initKey)
	if err != nil {
		t.Fatal(err)
	}
	rk, err := Keypair(respKey)
	if err != nil {
		t.Fatal(err)
	}
	// The Ed25519 → Montgomery public conversion must agree with the scalar.
	for _, c := range []struct {
		k  ed25519.PrivateKey
		kp []byte
	}{{initKey, ik.Public}, {respKey, rk.Public}} {
		x, err := X25519Public(c.k.Public().(ed25519.PublicKey))
		if err != nil || !bytes.Equal(x, c.kp) {
			t.Fatalf("X25519Public mismatch: %x vs %x", x, c.kp)
		}
	}

	n := v.Noise
	n.Prologue = webproto.NoisePrologue
	n.InitSeed, n.RespSeed = hex.EncodeToString(seed("init")), hex.EncodeToString(seed("resp"))
	n.InitEd25519 = hex.EncodeToString(initKey.Public().(ed25519.PublicKey))
	n.RespEd25519 = hex.EncodeToString(respKey.Public().(ed25519.PublicKey))
	n.InitX25519, n.RespX25519 = hex.EncodeToString(ik.Public), hex.EncodeToString(rk.Public)
	n.InitEphemeral, n.RespEphemeral = hex.EncodeToString(seed("init-e")), hex.EncodeToString(seed("resp-e"))

	a, b := net.Pipe()
	ra, rb := &rec{ReadWriter: a}, &rec{ReadWriter: b}
	type res struct {
		c   *Conn
		err error
	}
	done := make(chan res, 1)
	go func() {
		c, err := accept(rb, rk, func(peer []byte) bool { return bytes.Equal(peer, ik.Public) }, bytes.NewReader(seed("resp-e")))
		done <- res{c, err}
	}()
	ci, err := dial(ra, ik, rk.Public, bytes.NewReader(seed("init-e")))
	if err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil {
		t.Fatal(r.err)
	}
	cr := r.c
	n.Msg1 = hex.EncodeToString(ra.w.Bytes()[2:])
	n.Msg2 = hex.EncodeToString(rb.w.Bytes()[2:])

	steps := []struct {
		from    string
		typ     byte
		payload []byte
	}{
		{"initiator", webproto.FrameOpen, webproto.EncodeSize(webproto.Size{Cols: 80, Rows: 24})},
		{"responder", webproto.FrameData, []byte("hi\r\n")},
		{"initiator", webproto.FrameData, []byte("echo hi\r")},
		{"initiator", webproto.FramePing, nil},
		{"responder", webproto.FrameExit, webproto.EncodeExit(0)},
	}
	for _, s := range steps {
		src, dst, w := ci, cr, ra
		if s.from == "responder" {
			src, dst, w = cr, ci, rb
		}
		w.w.Reset()
		errc := make(chan error, 1)
		go func() { errc <- src.WriteFrame(s.typ, s.payload) }()
		typ, p, err := dst.ReadFrame()
		if err != nil || <-errc != nil {
			t.Fatal(err)
		}
		if typ != s.typ || !bytes.Equal(p, s.payload) {
			t.Fatalf("frame mismatch: %d %x", typ, p)
		}
		n.Transport = append(n.Transport, struct {
			From    string `json:"from"`
			Type    int    `json:"type"`
			Payload string `json:"payload"`
			Wire    string `json:"wire"`
		}{s.from, int(s.typ), hex.EncodeToString(s.payload), hex.EncodeToString(w.w.Bytes())})
	}
	v.Noise = n

	// Sign-in.
	dev := ed25519.NewKeyFromSeed(seed("device"))
	nonce := seed("nonce")
	origin, relayHost := "https://app.tunn.sh", "relay.tunn.sh"
	msg := webproto.SignInMessage(nonce, origin, relayHost)
	v.SignIn.Seed = hex.EncodeToString(seed("device"))
	v.SignIn.Key = authorizedKey(dev.Public().(ed25519.PublicKey))
	if pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(v.SignIn.Key)); err == nil {
		v.SignIn.FP = ssh.FingerprintSHA256(pk)
	}
	v.SignIn.Nonce = hex.EncodeToString(nonce)
	v.SignIn.Origin = origin
	v.SignIn.Host = relayHost
	v.SignIn.Message = hex.EncodeToString(msg)
	v.SignIn.Sig = hex.EncodeToString(ed25519.Sign(dev, msg))

	v.Frames.Size = hex.EncodeToString(webproto.EncodeSize(webproto.Size{Cols: 80, Rows: 24}))
	v.Frames.ExitZero = hex.EncodeToString(webproto.EncodeExit(0))
	v.Frames.ExitNeg = hex.EncodeToString(webproto.EncodeExit(-1))
	v.Frames.ExecRun = hex.EncodeToString(webproto.EncodeExecRun(7, "git status"))
	v.Frames.ExecData = hex.EncodeToString(webproto.EncodeExecData(7, []byte("hi")))
	v.Frames.ExecExit = hex.EncodeToString(webproto.EncodeExecExit(7, 3))

	// Offline push registration, heartbeat, and cross-language sealed box.
	regBytes, err := json.Marshal(webproto.PushRegister{
		Token: "0123456789abcdef",
		Prefs: webproto.AlertPrefs{
			Input:      true,
			Done:       webproto.DoneLong,
			Permission: true,
			Error:      true,
			Muted:      []string{"w1:t2"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	v.Push.Register = string(regBytes)
	tabID := "w1:t1"
	hbWatch, _ := json.Marshal(webproto.WatchingHeartbeat{Watching: &tabID, Visible: true})
	hbHide, _ := json.Marshal(webproto.WatchingHeartbeat{Watching: nil, Visible: false})
	v.Push.HeartbeatWatching = string(hbWatch)
	v.Push.HeartbeatHidden = string(hbHide)

	devXPub, err := pushbox.X25519PublicFromEd25519(dev.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	payload := proto.NotifyPayload{
		Room:  "calm-otter-01",
		Node:  "workstation-a",
		Tab:   "w1:t1",
		Kind:  proto.NotifyKindPermission,
		Title: "workstation-a · agents",
		Body:  "Allow git push?",
		TS:    1700000000,
	}
	ptBytes, _ := json.Marshal(payload)
	sealed, err := pushbox.SealWithRand(devXPub, ptBytes, bytes.NewReader(seed("push-ephemeral")))
	if err != nil {
		t.Fatal(err)
	}
	if opened, err := pushbox.OpenPayload(dev, sealed); err != nil || opened != payload {
		t.Fatalf("pushbox round trip failed: %+v, err=%v", opened, err)
	}
	v.Push.BoxSeed = v.SignIn.Seed
	v.Push.BoxPlaintext = string(ptBytes)
	v.Push.BoxCiphertextB64 = sealed
	return v
}

func TestVectors(t *testing.T) {
	v := run(t)
	got, _ := json.MarshalIndent(v, "", "  ")
	got = append(got, '\n')
	if *update {
		os.MkdirAll(filepath.Dir(vectorsPath), 0o755)
		if err := os.WriteFile(vectorsPath, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/webnoise -update)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("vectors changed; if intended, run go test ./internal/webnoise -update and update web/app")
	}
}

func TestRejectsUnauthorized(t *testing.T) {
	ik, _ := Keypair(ed25519.NewKeyFromSeed(seed("a")))
	rk, _ := Keypair(ed25519.NewKeyFromSeed(seed("b")))
	a, b := net.Pipe()
	errc := make(chan error, 1)
	go func() {
		_, err := Accept(b, rk, func([]byte) bool { return false })
		b.Close()
		errc <- err
	}()
	if _, err := Dial(a, ik, rk.Public); err == nil {
		t.Fatal("dial succeeded against a refusing responder")
	}
	if err := <-errc; err != ErrUnauthorized {
		t.Fatalf("accept: %v", err)
	}
}

func TestWrongResponderKey(t *testing.T) {
	ik, _ := Keypair(ed25519.NewKeyFromSeed(seed("a")))
	rk, _ := Keypair(ed25519.NewKeyFromSeed(seed("b")))
	other, _ := curve25519.X25519(seed("c"), curve25519.Basepoint)
	a, b := net.Pipe()
	errc := make(chan error, 1)
	go func() {
		_, err := Accept(b, rk, func([]byte) bool { return true })
		b.Close()
		errc <- err
	}()
	if _, err := Dial(a, ik, other); err == nil {
		t.Fatal("dial succeeded with the wrong pinned responder key")
	}
	if err := <-errc; err == nil {
		t.Fatal("responder accepted a handshake meant for another key")
	}
}

package ssh443

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

type delayedSigner struct {
	signer ssh.Signer
	wait   func()
}

func (d *delayedSigner) PublicKey() ssh.PublicKey { return d.signer.PublicKey() }

func (d *delayedSigner) Sign(r io.Reader, data []byte) (*ssh.Signature, error) {
	if d.wait != nil {
		d.wait()
	}
	return d.signer.Sign(r, data)
}

type delayedAlgorithmSigner struct {
	delayedSigner
	algSigner ssh.AlgorithmSigner
}

func (d *delayedAlgorithmSigner) SignWithAlgorithm(r io.Reader, data []byte, algo string) (*ssh.Signature, error) {
	if d.wait != nil {
		d.wait()
	}
	return d.algSigner.SignWithAlgorithm(r, data, algo)
}

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestIsTerminalWriterNonTTY(t *testing.T) {
	t.Parallel()

	if IsTerminalWriter(nil) {
		t.Fatal("IsTerminalWriter(nil) = true, want false")
	}
	if TouchHintWriter(nil) != nil {
		t.Fatal("TouchHintWriter(nil) != nil, want nil")
	}

	var buf bytes.Buffer
	if IsTerminalWriter(&buf) || TouchHintWriter(&buf) != nil {
		t.Fatal("bytes.Buffer must not be treated as a TTY")
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if IsTerminalWriter(w) || TouchHintWriter(w) != nil {
		t.Fatal("os.Pipe write end must not be treated as a TTY")
	}

	logFile, err := os.Create(filepath.Join(t.TempDir(), "daemon.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	if IsTerminalWriter(logFile) || TouchHintWriter(logFile) != nil {
		t.Fatal("regular log file must not be treated as a TTY")
	}

	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	if IsTerminalWriter(devNull) || TouchHintWriter(devNull) != nil {
		t.Fatalf("%s must not be treated as a TTY (goos=%s)", os.DevNull, runtime.GOOS)
	}
}

func TestWrapSignerWithTouchHint(t *testing.T) {
	t.Parallel()

	t.Run("sk_key_prints_immediately", func(t *testing.T) {
		t.Parallel()
		var hint safeBuffer
		sk := newSyntheticSKEd25519Signer(t, 0x01, 1)
		wrapped := WrapSignerWithTouchHint(sk, &hint, true)
		if _, err := wrapped.Sign(rand.Reader, []byte("challenge")); err != nil {
			t.Fatalf("Sign: %v", err)
		}
		if got := hint.String(); got != TouchHintMessage {
			t.Fatalf("sk hint = %q, want %q", got, TouchHintMessage)
		}
	})

	t.Run("fast_agent_software_key_prints_nothing", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var hint safeBuffer
			s := testSigner(t)
			wrapped := WrapSignerWithTouchHint(s, &hint, true)
			if _, err := wrapped.Sign(rand.Reader, []byte("challenge")); err != nil {
				t.Fatalf("Sign: %v", err)
			}
			// Advance virtual clock beyond touchHintDelay to prove timer was cancelled cleanly.
			time.Sleep(touchHintDelay * 2)
			synctest.Wait()
			if got := hint.String(); got != "" {
				t.Fatalf("fast agent signer emitted unexpected hint: %q", got)
			}
		})
	})

	t.Run("blocking_agent_key_prints_after_delay", func(t *testing.T) {
		t.Parallel()
		_, ecSigner := newTestECDSASigner(t)
		synctest.Test(t, func(t *testing.T) {
			var hint safeBuffer
			slow := &delayedSigner{signer: ecSigner, wait: func() { time.Sleep(touchHintDelay * 3) }}
			wrapped := WrapSignerWithTouchHint(slow, &hint, true)
			if _, err := wrapped.Sign(rand.Reader, []byte("challenge")); err != nil {
				t.Fatalf("Sign: %v", err)
			}
			synctest.Wait()
			if got := hint.String(); got != TouchHintMessage {
				t.Fatalf("slow agent hint = %q, want %q", got, TouchHintMessage)
			}
		})
	})

	t.Run("disk_file_key_never_prints", func(t *testing.T) {
		t.Parallel()
		s := testSigner(t)
		synctest.Test(t, func(t *testing.T) {
			var hint safeBuffer
			slow := &delayedSigner{signer: s, wait: func() { time.Sleep(touchHintDelay * 2) }}
			wrapped := WrapSignerWithTouchHint(slow, &hint, false)
			if _, err := wrapped.Sign(rand.Reader, []byte("challenge")); err != nil {
				t.Fatalf("Sign: %v", err)
			}
			synctest.Wait()
			if got := hint.String(); got != "" {
				t.Fatalf("disk signer emitted unexpected hint: %q", got)
			}
		})
	})

	t.Run("preserves_algorithm_signer", func(t *testing.T) {
		t.Parallel()
		priv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		rsaSigner, err := ssh.NewSignerFromKey(priv)
		if err != nil {
			t.Fatal(err)
		}
		as, ok := rsaSigner.(ssh.AlgorithmSigner)
		if !ok {
			t.Fatal("rsa signer does not implement ssh.AlgorithmSigner")
		}
		synctest.Test(t, func(t *testing.T) {
			var hint safeBuffer
			slow := &delayedAlgorithmSigner{
				delayedSigner: delayedSigner{signer: rsaSigner, wait: func() { time.Sleep(touchHintDelay * 3) }},
				algSigner:     as,
			}
			wrapped := WrapSignerWithTouchHint(slow, &hint, true)
			wAlg, ok := wrapped.(ssh.AlgorithmSigner)
			if !ok {
				t.Fatal("wrapped AlgorithmSigner lost ssh.AlgorithmSigner interface")
			}
			sig, err := wAlg.SignWithAlgorithm(rand.Reader, []byte("rsa-msg"), ssh.KeyAlgoRSASHA256)
			if err != nil {
				t.Fatalf("SignWithAlgorithm: %v", err)
			}
			synctest.Wait()
			if sig.Format != ssh.KeyAlgoRSASHA256 {
				t.Fatalf("sig.Format = %q, want %q", sig.Format, ssh.KeyAlgoRSASHA256)
			}
			if got := hint.String(); got != TouchHintMessage {
				t.Fatalf("AlgorithmSigner hint = %q, want %q", got, TouchHintMessage)
			}
		})
	})

	t.Run("nil_writer_returns_unwrapped", func(t *testing.T) {
		sk := newSyntheticSKEd25519Signer(t, 0x01, 1)
		if got := WrapSignerWithTouchHint(sk, nil, true); got != sk {
			t.Fatal("nil writer should return signer unchanged")
		}
	})
}

func TestDialWithOptionsTouchHintNeverPollutesStream(t *testing.T) {
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	skKey := newSyntheticSKEd25519Signer(t, 0x01, 5)
	if _, err := st.CreateRoom(store.KeyString(skKey.PublicKey())); err != nil {
		t.Fatal(err)
	}
	const banner = "SSH-2.0-tunn-test\r\n"
	eh := edgehttp.New(edgehttp.Config{
		Mesh: mesh.New(st),
		HandleSSH: func(c net.Conn) {
			defer c.Close()
			_, _ = c.Write([]byte(banner))
		},
	}).Handler()
	srv := httptest.NewServer(http.HandlerFunc(eh.ServeHTTP))
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	sock := startMockSignerAgent(t, skKey)
	var hint safeBuffer
	conn, err := DialWithOptions(context.Background(), wsURL, DialOptions{
		Relay:     "tunn.sh",
		TouchHint: &hint,
		SignerOptions: &CallerSignerOptions{
			UserHome: func() (string, error) { return t.TempDir(), nil },
			Getenv:   func(string) string { return "" },
			RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
				return []byte("identityagent " + sock + "\n"), nil
			},
		},
	})
	if err != nil {
		t.Fatalf("DialWithOptions: %v", err)
	}
	defer conn.Close()

	gotStream, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(gotStream) != banner {
		t.Fatalf("stream bytes = %q, want pure %q", string(gotStream), banner)
	}
	if got := hint.String(); got != TouchHintMessage {
		t.Fatalf("TouchHint = %q, want %q", got, TouchHintMessage)
	}
}

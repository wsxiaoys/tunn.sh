package ssh443

import (
	"io"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// TouchHintMessage is the single concise stderr line printed to an interactive
// TTY when an SSH signer is waiting on hardware confirmation (YubiKey touch,
// Touch ID, 1Password, or TPM).
const TouchHintMessage = "tunn.sh: confirm on your security key / Touch ID...\n"

// touchHintDelay is how long a non-sk-* ssh-agent Sign() call may block before
// emitting TouchHintMessage to an interactive TTY stderr. Exposed as a var so
// tests can shrink it.
var touchHintDelay = 400 * time.Millisecond

// TouchHintWriter returns stderr when it is attached to an interactive TTY,
// and nil otherwise (pipes, log files, /dev/null, or non-file writers).
// Callers must pass stderr, never stdout.
func TouchHintWriter(stderr io.Writer) io.Writer {
	if !IsTerminalWriter(stderr) {
		return nil
	}
	return stderr
}

// WrapSignerWithTouchHint wraps signer so that when w is non-nil:
//   - sk-* hardware signers write TouchHintMessage to w immediately before Sign.
//   - other ssh-agent signers (isAgent == true) arm a 400ms timer that writes
//     TouchHintMessage to w only if Sign is still blocked, cancelling it
//     immediately when Sign completes quickly.
//   - non-sk-* local disk signers (isAgent == false) are returned unwrapped.
//
// If signer implements ssh.AlgorithmSigner, the returned wrapper preserves it.
func WrapSignerWithTouchHint(signer ssh.Signer, w io.Writer, isAgent bool) ssh.Signer {
	if signer == nil || w == nil {
		return signer
	}
	if !isSKKey(signer.PublicKey()) && !isAgent {
		return signer
	}
	base := &touchHintSigner{
		signer:  signer,
		w:       w,
		isAgent: isAgent,
	}
	if algSigner, ok := signer.(ssh.AlgorithmSigner); ok {
		return &touchHintAlgorithmSigner{
			touchHintSigner: base,
			algSigner:       algSigner,
		}
	}
	return base
}

type touchHintSigner struct {
	signer  ssh.Signer
	w       io.Writer
	isAgent bool
}

func (t *touchHintSigner) PublicKey() ssh.PublicKey {
	return t.signer.PublicKey()
}

func (t *touchHintSigner) Sign(rand io.Reader, data []byte) (*ssh.Signature, error) {
	return t.withHint(func() (*ssh.Signature, error) {
		return t.signer.Sign(rand, data)
	})
}

func (t *touchHintSigner) withHint(fn func() (*ssh.Signature, error)) (*ssh.Signature, error) {
	if isSKKey(t.signer.PublicKey()) {
		_, _ = io.WriteString(t.w, TouchHintMessage)
		return fn()
	}
	var (
		mu   sync.Mutex
		done bool
	)
	timer := time.AfterFunc(touchHintDelay, func() {
		mu.Lock()
		if !done {
			_, _ = io.WriteString(t.w, TouchHintMessage)
		}
		mu.Unlock()
	})
	sig, err := fn()
	mu.Lock()
	done = true
	timer.Stop()
	mu.Unlock()
	return sig, err
}

type touchHintAlgorithmSigner struct {
	*touchHintSigner
	algSigner ssh.AlgorithmSigner
}

func (t *touchHintAlgorithmSigner) SignWithAlgorithm(rand io.Reader, data []byte, algorithm string) (*ssh.Signature, error) {
	return t.withHint(func() (*ssh.Signature, error) {
		return t.algSigner.SignWithAlgorithm(rand, data, algorithm)
	})
}

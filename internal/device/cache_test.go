package device

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestCacheConcurrentWritesPreserveAllEntries(t *testing.T) {
	t.Parallel()
	const workers = 16

	for _, ns := range []string{"peers", "nat", "ticket"} {
		t.Run("FileStore/"+ns, func(t *testing.T) {
			t.Parallel()
			store := NewFileStore(t.TempDir())
			var wg sync.WaitGroup
			wg.Add(workers)
			for i := 0; i < workers; i++ {
				go func(i int) {
					defer wg.Done()
					key := fmt.Sprintf("entry-%d", i)
					err := store.Update(ns, func(cur []byte) ([]byte, error) {
						m := map[string]string{}
						if len(cur) > 0 {
							_ = json.Unmarshal(cur, &m)
						}
						m[key] = fmt.Sprintf("val-%d", i)
						return json.Marshal(m)
					})
					if err != nil {
						t.Errorf("Update(%s, %d): %v", ns, i, err)
					}
				}(i)
			}
			wg.Wait()

			raw, err := store.Load(ns)
			if err != nil {
				t.Fatalf("Load(%s): %v", ns, err)
			}
			var got map[string]string
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("unmarshal %s: %v", ns, err)
			}
			for i := 0; i < workers; i++ {
				key := fmt.Sprintf("entry-%d", i)
				want := fmt.Sprintf("val-%d", i)
				if got[key] != want {
					t.Fatalf("namespace %s key %q = %q, want %q", ns, key, got[key], want)
				}
			}
		})
	}
}

func TestMemStoreRoundTripAndIsolation(t *testing.T) {
	t.Parallel()
	s := NewMemStore()

	// Missing namespace returns (nil, nil).
	if got, err := s.Load("nat"); err != nil || got != nil {
		t.Fatalf("Load(missing) = (%q, %v), want (nil, nil)", got, err)
	}

	// Update stores bytes; returning (nil, nil) is a no-op.
	if err := s.Update("nat", func(cur []byte) ([]byte, error) {
		if cur != nil {
			t.Fatalf("initial cur = %q, want nil", cur)
		}
		return []byte("v1"), nil
	}); err != nil {
		t.Fatalf("Update v1: %v", err)
	}
	if err := s.Update("nat", func(cur []byte) ([]byte, error) {
		if string(cur) != "v1" {
			t.Fatalf("cur = %q, want v1", cur)
		}
		return nil, nil
	}); err != nil {
		t.Fatalf("Update noop: %v", err)
	}
	got, err := s.Load("nat")
	if err != nil || !bytes.Equal(got, []byte("v1")) {
		t.Fatalf("Load after noop = (%q, %v), want (v1, nil)", got, err)
	}
	// Mutating returned slice must not mutate store.
	got[0] = 'X'
	got2, _ := s.Load("nat")
	if !bytes.Equal(got2, []byte("v1")) {
		t.Fatalf("store mutated through Load slice: %q", got2)
	}

	// Returning an error leaves stored value untouched.
	wantErr := errors.New("boom")
	if err := s.Update("nat", func(cur []byte) ([]byte, error) {
		return []byte("v2"), wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("Update err = %v, want %v", err, wantErr)
	}
	if got3, _ := s.Load("nat"); !bytes.Equal(got3, []byte("v1")) {
		t.Fatalf("store changed after error: %q", got3)
	}

	// Concurrent updates preserve all entries.
	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(i int) {
			defer wg.Done()
			_ = s.Update("peers", func(cur []byte) ([]byte, error) {
				m := map[string]int{}
				if len(cur) > 0 {
					_ = json.Unmarshal(cur, &m)
				}
				m[fmt.Sprintf("k-%d", i)] = i
				return json.Marshal(m)
			})
		}(i)
	}
	wg.Wait()
	raw, _ := s.Load("peers")
	var m map[string]int
	if err := json.Unmarshal(raw, &m); err != nil || len(m) != workers {
		t.Fatalf("concurrent MemStore peers = %v (err=%v), want %d entries", m, err, workers)
	}
}

func TestFileStorePerms(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := NewFileStore(dir)
	if err := s.Update("ticket", func([]byte) ([]byte, error) {
		return []byte(`{"entries":{}}`), nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	fi, err := os.Stat(filepath.Join(dir, "ticket.json"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if runtime.GOOS != "windows" {
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("file perms = %o; want 600", perm)
		}
	}
}

func TestFileStoreUpdateDoesNotWipeOnReadOrLockError(t *testing.T) {
	t.Parallel()

	t.Run("read_error_does_not_invoke_fn", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		// Place a directory at peers.json so ReadFile returns a non-NotExist error.
		if err := os.Mkdir(filepath.Join(dir, "peers.json"), 0o700); err != nil {
			t.Fatal(err)
		}
		s := NewFileStore(dir)
		called := false
		err := s.Update("peers", func(cur []byte) ([]byte, error) {
			called = true
			return []byte(`{"wiped":true}`), nil
		})
		if err == nil {
			t.Fatal("Update succeeded on unreadable cache path, want error")
		}
		if called {
			t.Fatal("Update invoked fn with cur=nil after non-NotExist read error")
		}
	})

	t.Run("lock_error_propagates_without_modifying_cache", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		seed := []byte(`{"existing":"keep"}`)
		if err := os.WriteFile(filepath.Join(dir, "peers.json"), seed, 0o600); err != nil {
			t.Fatal(err)
		}
		// Place a directory at peers.json.lock so flock.Lock fails.
		if err := os.Mkdir(filepath.Join(dir, "peers.json.lock"), 0o700); err != nil {
			t.Fatal(err)
		}
		s := NewFileStore(dir)
		called := false
		err := s.Update("peers", func(cur []byte) ([]byte, error) {
			called = true
			return []byte(`{"overwrite":true}`), nil
		})
		if err == nil {
			t.Fatal("Update succeeded despite flock.Lock failure, want error")
		}
		if called {
			t.Fatal("Update invoked fn despite flock.Lock failure")
		}
		got, err := s.Load("peers")
		if err != nil || !bytes.Equal(got, seed) {
			t.Fatalf("cache modified after lock error: got %q, err=%v", got, err)
		}
	})
}

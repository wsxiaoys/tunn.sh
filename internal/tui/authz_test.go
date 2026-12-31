package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/store"
)

// controllableAuthStore wraps a backing store.Store and lets tests simulate
// either a stale edge RAM cache (Lookup/Room serve cached room while
// LookupAuthoritative returns the live authoritative result) or a transient
// store outage (LookupAuthoritative returns store.ErrUnavailable).
type controllableAuthStore struct {
	store.Store

	mu           sync.Mutex
	staleRoom    *store.Room
	staleLookups map[string]store.LookupResult
	authErr      error
}

func newControllableAuthStore(st store.Store) *controllableAuthStore {
	return &controllableAuthStore{
		Store:        st,
		staleLookups: map[string]store.LookupResult{},
	}
}

func (s *controllableAuthStore) freezeCache(roomID string, keys ...string) {
	room, ok, err := s.Store.Room(roomID)
	if err != nil || !ok {
		panic(fmt.Sprintf("freezeCache: ok=%v err=%v", ok, err))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r := room
	s.staleRoom = &r
	for _, k := range keys {
		if res, ok, err := s.Store.Lookup(k); err == nil && ok {
			s.staleLookups[k] = res
		}
	}
}

func (s *controllableAuthStore) setAuthErr(err error) {
	s.mu.Lock()
	s.authErr = err
	s.mu.Unlock()
}

func (s *controllableAuthStore) Room(id string) (store.Room, bool, error) {
	s.mu.Lock()
	r := s.staleRoom
	s.mu.Unlock()
	if r != nil && r.ID == id {
		return *r, true, nil
	}
	return s.Store.Room(id)
}

func (s *controllableAuthStore) Lookup(key string) (store.LookupResult, bool, error) {
	s.mu.Lock()
	res, ok := s.staleLookups[key]
	s.mu.Unlock()
	if ok {
		return res, true, nil
	}
	return s.Store.Lookup(key)
}

func (s *controllableAuthStore) LookupAuthoritative(key string) (store.LookupResult, bool, error) {
	s.mu.Lock()
	err := s.authErr
	s.mu.Unlock()
	if err != nil {
		return store.LookupResult{}, false, err
	}
	return s.Store.Lookup(key)
}

type authFailureMode string

const (
	authFailRevoked authFailureMode = "revoked"
	authFailDemoted authFailureMode = "demoted"
	authFailOutage  authFailureMode = "outage"
)

// setupAuthModel builds a room with self (dual-role device+node), backup
// device "backup", and node "gpu", backed by controllableAuthStore with a
// pairing registry and browser pairing enabled.
func setupAuthModel(t *testing.T) (Model, *mesh.Mesh, *controllableAuthStore, *pair.Registry) {
	t.Helper()
	base, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	cs := newControllableAuthStore(base)
	ms := mesh.New(cs)

	room, err := base.CreateRoom(newKey(t, "me@admin"))
	if err != nil {
		t.Fatal(err)
	}
	selfKey := room.Devices[0].Key
	// Make self dual-role so RemoveDevice can demote it to node-only, and add
	// a backup device so RemoveDevice is not blocked by ErrLastDevice.
	if _, err := base.AddNode(room.ID, selfKey, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := base.AddDevice(room.ID, newKey(t, ""), "backup"); err != nil {
		t.Fatal(err)
	}
	if _, err := base.AddNode(room.ID, newKey(t, ""), "gpu"); err != nil {
		t.Fatal(err)
	}

	reg := pair.New()
	md := New(ms, room.ID, "admin", selfKey, "ssh tunn.sh").
		WithPairing(reg, func(s string) string { return "https://app.example/#t=" + s }).
		WithBrowser(true)
	md.phase = phaseMain
	mm, _ := md.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	return mm.(Model), ms, cs, reg
}

func triggerAuthFailure(t *testing.T, cs *controllableAuthStore, roomID, selfKey string, mode authFailureMode) {
	t.Helper()
	// Freeze the RAM cache BEFORE mutating the backing store so Lookup/Room
	// continue serving the pre-revocation room while LookupAuthoritative sees
	// the authoritative state.
	cs.freezeCache(roomID, selfKey)
	switch mode {
	case authFailRevoked:
		if _, err := cs.Store.RemoveDevice(roomID, "admin"); err != nil {
			t.Fatal(err)
		}
		if _, err := cs.Store.RemoveNode(roomID, "admin"); err != nil {
			t.Fatal(err)
		}
	case authFailDemoted:
		if _, err := cs.Store.RemoveDevice(roomID, "admin"); err != nil {
			t.Fatal(err)
		}
	case authFailOutage:
		cs.setAuthErr(fmt.Errorf("%w: redis down", store.ErrUnavailable))
	default:
		t.Fatalf("unknown mode %q", mode)
	}
}

func assertAuthFailureOutcome(t *testing.T, m Model, failMode authFailureMode, wantFlashErr bool) {
	t.Helper()
	switch failMode {
	case authFailOutage:
		if m.mode == modeClosed {
			t.Fatalf("store outage must NOT transition TUI to modeClosed (closed=%q)", m.closed)
		}
		if wantFlashErr && !strings.Contains(m.flash, store.ErrUnavailable.Error()) {
			t.Fatalf("store outage flash = %q, want %q", m.flash, store.ErrUnavailable.Error())
		}
	case authFailRevoked, authFailDemoted:
		if m.mode != modeClosed {
			t.Fatalf("%s: mode = %v, want modeClosed", failMode, m.mode)
		}
	}
}

func TestMutatingActionsRequireAuthoritativeDeviceAuth(t *testing.T) {
	t.Parallel()
	failModes := []authFailureMode{authFailRevoked, authFailDemoted, authFailOutage}

	for _, fm := range failModes {
		t.Run("saveEdit_node/"+string(fm), func(t *testing.T) {
			t.Parallel()
			m, _, cs, _ := setupAuthModel(t)
			// Select "gpu" (nodes sorted: admin, gpu) and open edit dialog.
			m = send(m, keyPress("j"), keyPress("e"))
			m = typeText(m, "-new")
			triggerAuthFailure(t, cs, m.roomID, m.selfKey, fm)
			m = send(m, keyPress("esc"))

			assertAuthFailureOutcome(t, m, fm, true)
			if fm == authFailOutage && !strings.Contains(m.formErr, store.ErrUnavailable.Error()) {
				t.Fatalf("outage formErr = %q, want ErrUnavailable", m.formErr)
			}
			room, _, err := cs.Store.Room(m.roomID)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := room.Node("gpu"); !ok {
				t.Fatal("gpu was renamed despite failed device auth")
			}
		})

		t.Run("saveEdit_device/"+string(fm), func(t *testing.T) {
			t.Parallel()
			m, _, cs, _ := setupAuthModel(t)
			// Switch to devices tab, move to "backup", open edit dialog.
			m = send(m, keyPress("2"), keyPress("j"), keyPress("e"))
			m = typeText(m, "-new")
			triggerAuthFailure(t, cs, m.roomID, m.selfKey, fm)
			m = send(m, keyPress("esc"))

			assertAuthFailureOutcome(t, m, fm, true)
			room, _, err := cs.Store.Room(m.roomID)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := room.Device("backup"); !ok {
				t.Fatal("backup device was renamed despite failed device auth")
			}
		})

		t.Run("saveRestricted/"+string(fm), func(t *testing.T) {
			t.Parallel()
			m, _, cs, _ := setupAuthModel(t)
			// Select "gpu", open edit dialog, move focus to Restricted, toggle.
			m = send(m, keyPress("j"), keyPress("e"), keyPress("tab"))
			triggerAuthFailure(t, cs, m.roomID, m.selfKey, fm)
			m = send(m, keyPress(" "))

			assertAuthFailureOutcome(t, m, fm, true)
			room, _, err := cs.Store.Room(m.roomID)
			if err != nil {
				t.Fatal(err)
			}
			nd, ok := room.Node("gpu")
			if !ok || nd.Restricted {
				t.Fatalf("gpu restricted mutated despite failed device auth: ok=%v nd=%+v", ok, nd)
			}
		})

		t.Run("submit_addDevice/"+string(fm), func(t *testing.T) {
			t.Parallel()
			m, _, cs, _ := setupAuthModel(t)
			m = send(m, keyPress("2"), keyPress("a"), keyPress("1"))
			newDevKey := newKey(t, "eve@laptop")
			m = send(m, tea.PasteMsg{Content: newDevKey})
			triggerAuthFailure(t, cs, m.roomID, m.selfKey, fm)
			m = send(m, keyPress("enter"))

			assertAuthFailureOutcome(t, m, fm, true)
			room, _, err := cs.Store.Room(m.roomID)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := room.Device("laptop"); ok || len(room.Devices) > 2 {
				t.Fatalf("device added despite failed auth: %+v", room.Devices)
			}
		})

		t.Run("confirmKey_CloseRoom/"+string(fm), func(t *testing.T) {
			t.Parallel()
			m, _, cs, _ := setupAuthModel(t)
			m = send(m, keyPress("x"))
			triggerAuthFailure(t, cs, m.roomID, m.selfKey, fm)
			m = send(m, keyPress("y"))

			assertAuthFailureOutcome(t, m, fm, true)
			if _, ok, err := cs.Store.Room(m.roomID); err != nil || !ok {
				t.Fatalf("room closed despite failed auth: ok=%v err=%v", ok, err)
			}
		})

		t.Run("confirmKey_RemoveNode/"+string(fm), func(t *testing.T) {
			t.Parallel()
			m, _, cs, _ := setupAuthModel(t)
			m = send(m, keyPress("j"), keyPress("d"))
			triggerAuthFailure(t, cs, m.roomID, m.selfKey, fm)
			m = send(m, keyPress("y"))

			assertAuthFailureOutcome(t, m, fm, true)
			room, _, err := cs.Store.Room(m.roomID)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := room.Node("gpu"); !ok {
				t.Fatal("gpu node removed despite failed auth")
			}
		})

		t.Run("confirmKey_RemoveDevice/"+string(fm), func(t *testing.T) {
			t.Parallel()
			m, _, cs, _ := setupAuthModel(t)
			m = send(m, keyPress("2"), keyPress("j"), keyPress("d"))
			triggerAuthFailure(t, cs, m.roomID, m.selfKey, fm)
			m = send(m, keyPress("y"))

			assertAuthFailureOutcome(t, m, fm, true)
			room, _, err := cs.Store.Room(m.roomID)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := room.Device("backup"); !ok {
				t.Fatal("backup device removed despite failed auth")
			}
		})

		t.Run("openPair/"+string(fm), func(t *testing.T) {
			t.Parallel()
			m, _, cs, _ := setupAuthModel(t)
			m = send(m, keyPress("2"), keyPress("a"))
			triggerAuthFailure(t, cs, m.roomID, m.selfKey, fm)
			m = send(m, keyPress("2"))

			assertAuthFailureOutcome(t, m, fm, true)
			if m.link != nil {
				t.Fatal("openPair minted a pairing link despite failed auth")
			}
		})

		t.Run("openInvite/"+string(fm), func(t *testing.T) {
			t.Parallel()
			m, _, cs, _ := setupAuthModel(t)
			triggerAuthFailure(t, cs, m.roomID, m.selfKey, fm)
			m = send(m, keyPress("i"))

			assertAuthFailureOutcome(t, m, fm, true)
			if m.link != nil {
				t.Fatal("openInvite minted an invite link despite failed auth")
			}
		})

		for _, action := range []struct {
			name string
			key  string
		}{
			{"approve", "y"},
			{"deny", "n"},
		} {
			for _, kind := range []pair.Kind{pair.KindNode, pair.KindDevice} {
				t.Run("pairKey_"+string(kind)+"_"+action.name+"/"+string(fm), func(t *testing.T) {
					t.Parallel()
					m, _, cs, reg := setupAuthModel(t)
					if kind == pair.KindNode {
						m = send(m, keyPress("i"))
					} else {
						m = send(m, keyPress("2"), keyPress("a"), keyPress("2"))
					}
					if m.link == nil {
						t.Fatal("expected open link")
					}
					l := m.link

					claimErrCh := make(chan error, 1)
					pending := make(chan struct{})
					claimKey := newKey(t, "")
					go func() {
						_, _, err := reg.Claim(context.Background(), l.Secret, pair.Claim{
							Kind:        kind,
							Key:         claimKey,
							Fingerprint: "SHA256:claim",
							Label:       "claimant",
						}, func(string) { close(pending) })
						claimErrCh <- err
					}()
					select {
					case <-pending:
					case <-time.After(2 * time.Second):
						t.Fatal("timed out waiting for pending claim")
					}

					triggerAuthFailure(t, cs, m.roomID, m.selfKey, fm)
					m = send(m, keyPress(action.key))

					assertAuthFailureOutcome(t, m, fm, true)
					// Backing store must NOT have enrolled the claimant.
					if _, ok, err := cs.Store.Lookup(claimKey); err != nil || ok {
						t.Fatalf("claimant enrolled despite failed auth: ok=%v err=%v", ok, err)
					}
					if fm == authFailOutage {
						// Outage must keep link pending (not canceled or denied) so the user can retry.
						if l.Done() {
							t.Fatal("store outage must NOT cancel/finish active pairing link")
						}
						// Clean up waiting goroutine.
						l.Cancel()
						<-claimErrCh
					} else {
						// Authoritative denial must cancel the active link immediately.
						if !l.Done() {
							t.Fatalf("%s must cancel active link", fm)
						}
						select {
						case err := <-claimErrCh:
							if !errors.Is(err, pair.ErrCanceled) {
								t.Fatalf("claimant err = %v, want pair.ErrCanceled", err)
							}
						case <-time.After(2 * time.Second):
							t.Fatal("claimant did not observe canceled link")
						}
					}
				})
			}
		}
	}
}

func TestRequireDeviceAuthEmptySelfKeyDeniesAndCancelsLink(t *testing.T) {
	t.Parallel()
	m, _, _, _ := setupAuthModel(t)
	m = send(m, keyPress("i"))
	l := m.link
	if l == nil {
		t.Fatal("expected invite link")
	}
	m.selfKey = ""
	if m.requireDeviceAuth() {
		t.Fatal("empty selfKey must fail requireDeviceAuth")
	}
	if m.mode != modeClosed {
		t.Fatalf("mode = %v, want modeClosed", m.mode)
	}
	if !l.Done() || m.link != nil {
		t.Fatal("active link was not canceled on empty selfKey denial")
	}
}

func TestLinkCanceledOnAllExitPaths(t *testing.T) {
	t.Parallel()

	t.Run("refresh_modeClosed_roomClosed", func(t *testing.T) {
		t.Parallel()
		m, ms, _, _ := setupAuthModel(t)
		m = send(m, keyPress("i"))
		l := m.link
		if err := ms.CloseRoom(m.roomID); err != nil {
			t.Fatal(err)
		}
		m.refresh()
		if m.mode != modeClosed || !l.Done() || m.link != nil {
			t.Fatalf("refresh on closed room: mode=%v done=%v link=%v", m.mode, l.Done(), m.link)
		}
	})

	t.Run("refresh_modeClosed_revoked", func(t *testing.T) {
		t.Parallel()
		m, _, cs, _ := setupAuthModel(t)
		m = send(m, keyPress("i"))
		l := m.link
		if _, err := cs.Store.RemoveDevice(m.roomID, "admin"); err != nil {
			t.Fatal(err)
		}
		if _, err := cs.Store.RemoveNode(m.roomID, "admin"); err != nil {
			t.Fatal(err)
		}
		m.refresh()
		if m.mode != modeClosed || !l.Done() || m.link != nil {
			t.Fatalf("refresh on revoked key: mode=%v done=%v link=%v", m.mode, l.Done(), m.link)
		}
	})

	t.Run("refresh_modeClosed_demoted", func(t *testing.T) {
		t.Parallel()
		m, _, cs, _ := setupAuthModel(t)
		m = send(m, keyPress("i"))
		l := m.link
		if _, err := cs.Store.RemoveDevice(m.roomID, "admin"); err != nil {
			t.Fatal(err)
		}
		m.refresh()
		if m.mode != modeClosed || !l.Done() || m.link != nil {
			t.Fatalf("refresh on demoted key: mode=%v done=%v link=%v", m.mode, l.Done(), m.link)
		}
	})

	t.Run("quit_q_in_modePair", func(t *testing.T) {
		t.Parallel()
		m, _, _, _ := setupAuthModel(t)
		m = send(m, keyPress("i"))
		l := m.link
		m = send(m, keyPress("q"))
		if !l.Done() || m.link != nil {
			t.Fatalf("q in modePair: done=%v link=%v", l.Done(), m.link)
		}
	})

	t.Run("quit_q_in_modeNormal_and_modeClosed", func(t *testing.T) {
		t.Parallel()
		m, _, _, reg := setupAuthModel(t)
		// Simulate an active link still attached when q is pressed in modeNormal.
		l1 := reg.Create(m.roomID, pair.KindNode)
		m.setLink(l1)
		mm, cmd := m.Update(keyPress("q"))
		got := mm.(Model)
		if cmd == nil || !l1.Done() || got.link != nil {
			t.Fatalf("q in modeNormal: cmd=%v done=%v link=%v", cmd != nil, l1.Done(), got.link)
		}

		// Simulate an active link when any key quits from modeClosed.
		l2 := reg.Create(m.roomID, pair.KindNode)
		m.setLink(l2)
		m.mode = modeClosed
		mm, cmd = m.Update(keyPress("q"))
		got = mm.(Model)
		if cmd == nil || !l2.Done() || got.link != nil {
			t.Fatalf("q in modeClosed: cmd=%v done=%v link=%v", cmd != nil, l2.Done(), got.link)
		}
	})

	t.Run("ctrl_c", func(t *testing.T) {
		t.Parallel()
		m, _, _, _ := setupAuthModel(t)
		m = send(m, keyPress("i"))
		l := m.link
		mm, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
		got := mm.(Model)
		if cmd == nil || !l.Done() || got.link != nil {
			t.Fatalf("ctrl+c: cmd=%v done=%v link=%v", cmd != nil, l.Done(), got.link)
		}
	})

	t.Run("Cleanup_on_initial_value_copy", func(t *testing.T) {
		t.Parallel()
		// Bubble Tea copies Model by value on every Update; calling Cleanup()
		// on the initial copy (as server.go does on abrupt disconnect or
		// s.callers kick) must still cancel the link created in later Updates.
		initial, _, _, _ := setupAuthModel(t)
		updated := send(initial, keyPress("i"))
		l := updated.link
		if l == nil || l.Done() {
			t.Fatal("expected live invite link on updated Model")
		}
		initial.Cleanup()
		if !l.Done() {
			t.Fatal("initial.Cleanup() did not cancel link created on updated value copy")
		}
		// Idempotent second call.
		initial.Cleanup()
	})
}

// TestNewWithSelfKeySurvivesStaleCacheRename verifies that when a device is
// renamed on another edge just before opening the TUI (so LookupAuthoritative
// returns the new name while the local RAM cache still holds the old name),
// New resolves self by selfKey during the initial refresh and stays in
// modeNormal rather than transiently entering modeClosed.
func TestNewWithSelfKeySurvivesStaleCacheRename(t *testing.T) {
	t.Parallel()
	base, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	cs := newControllableAuthStore(base)
	ms := mesh.New(cs)
	room, err := base.CreateRoom(newKey(t, "me@admin"))
	if err != nil {
		t.Fatal(err)
	}
	selfKey := room.Devices[0].Key

	// Freeze the local cache with the old name, then rename in the backing store.
	cs.freezeCache(room.ID, selfKey)
	if _, err := base.RenameDevice(room.ID, "admin", "admin-renamed"); err != nil {
		t.Fatal(err)
	}

	md := New(ms, room.ID, "admin-renamed", selfKey, "ssh tunn.sh")
	if md.mode != modeNormal {
		t.Fatalf("mode = %v (closed=%q), want modeNormal", md.mode, md.closed)
	}
	if md.selfKey != selfKey {
		t.Fatalf("selfKey = %q, want %q", md.selfKey, selfKey)
	}
}

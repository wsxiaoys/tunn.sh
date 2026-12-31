package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
)

func TestLocalOIDCRuleCloneSortAndEnsure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	admin := newKey(t)
	room, err := s.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	rev0 := room.Rev

	// Validation errors.
	if err := s.EnsureOIDCRule(room.ID, OIDCRule{Issuer: "https://a.example"}); err == nil {
		t.Fatal("empty rule name accepted")
	}
	if err := s.EnsureOIDCRule(room.ID, OIDCRule{Name: "a"}); err == nil {
		t.Fatal("empty rule issuer accepted")
	}
	if err := s.EnsureOIDCRule("no-such-room", OIDCRule{Name: "a", Issuer: "https://a.example"}); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("missing room err = %v, want ErrNoRoom", err)
	}

	// Add rules out of lexical order and verify sorting by Name.
	claims := map[string]string{"repo": "org/app", "env": "prod"}
	if err := s.EnsureOIDCRule(room.ID, OIDCRule{
		Name:   "zeta",
		Issuer: "https://zeta.example",
		Claims: claims,
	}); err != nil {
		t.Fatal(err)
	}
	// Mutate caller's claims map after EnsureOIDCRule to verify defensive clone.
	claims["repo"] = "mutated"

	if err := s.EnsureOIDCRule(room.ID, OIDCRule{
		Name:   "alpha",
		Issuer: "https://alpha.example",
	}); err != nil {
		t.Fatal(err)
	}

	got, ok, err := s.Room(room.ID)
	if err != nil || !ok {
		t.Fatalf("Room: (%v, %v)", ok, err)
	}
	if got.Rev != rev0+2 {
		t.Fatalf("Rev = %d, want %d", got.Rev, rev0+2)
	}
	if len(got.OIDC) != 2 || got.OIDC[0].Name != "alpha" || got.OIDC[1].Name != "zeta" {
		t.Fatalf("OIDC not sorted by Name: %+v", got.OIDC)
	}
	if got.OIDC[1].Claims["repo"] != "org/app" || got.OIDC[1].Claims["env"] != "prod" {
		t.Fatalf("stored claims mutated via caller map: %+v", got.OIDC[1].Claims)
	}

	// Deep-clone isolation on Room.clone() (and concurrent reads under -race).
	got.OIDC[1].Claims["repo"] = "hacked"
	got.OIDC[0].Name = "hacked"
	again, ok, err := s.Room(room.ID)
	if err != nil || !ok {
		t.Fatalf("Room again: (%v, %v)", ok, err)
	}
	if again.OIDC[0].Name != "alpha" || again.OIDC[1].Claims["repo"] != "org/app" {
		t.Fatalf("Room.clone() leaked slice/map alias: %+v", again.OIDC)
	}

	// Idempotent EnsureOIDCRule with identical Name+Issuer+Claims does NOT bump Rev.
	revBefore := again.Rev
	if err := s.EnsureOIDCRule(room.ID, OIDCRule{
		Name:   "zeta",
		Issuer: "https://zeta.example",
		Claims: map[string]string{"repo": "org/app", "env": "prod"},
	}); err != nil {
		t.Fatal(err)
	}
	// Idempotent EnsureOIDCRule with different Name but identical Issuer+Claims does NOT bump Rev.
	if err := s.EnsureOIDCRule(room.ID, OIDCRule{
		Name:   "alpha-alias",
		Issuer: "https://alpha.example",
	}); err != nil {
		t.Fatal(err)
	}
	afterNoop, _, err := s.Room(room.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterNoop.Rev != revBefore {
		t.Fatalf("idempotent EnsureOIDCRule bumped Rev from %d to %d", revBefore, afterNoop.Rev)
	}

	// Updating claims on an existing rule name bumps Rev.
	if err := s.EnsureOIDCRule(room.ID, OIDCRule{
		Name:   "zeta",
		Issuer: "https://zeta.example",
		Claims: map[string]string{"repo": "org/other"},
	}); err != nil {
		t.Fatal(err)
	}
	afterUpdate, _, err := s.Room(room.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterUpdate.Rev != revBefore+1 || afterUpdate.OIDC[1].Claims["repo"] != "org/other" {
		t.Fatalf("update EnsureOIDCRule: rev=%d oidc=%+v", afterUpdate.Rev, afterUpdate.OIDC)
	}

	// Reload from disk with unsorted OIDC entries in JSON -> Local.Open sorts by Name.
	roomFile := filepath.Join(dir, RoomFile(room.ID))
	raw, err := os.ReadFile(roomFile)
	if err != nil {
		t.Fatal(err)
	}
	var diskRoom Room
	if err := json.Unmarshal(raw, &diskRoom); err != nil {
		t.Fatal(err)
	}
	diskRoom.OIDC = []OIDCRule{
		{Name: "omega", Issuer: "https://omega.example", Added: time.Now().UTC()},
		{Name: "beta", Issuer: "https://beta.example", Added: time.Now().UTC()},
	}
	b, err := json.MarshalIndent(&diskRoom, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(roomFile, b, 0o600); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	r2, ok, err := reloaded.Room(room.ID)
	if err != nil || !ok {
		t.Fatalf("reloaded Room: (%v, %v)", ok, err)
	}
	if len(r2.OIDC) != 2 || r2.OIDC[0].Name != "beta" || r2.OIDC[1].Name != "omega" {
		t.Fatalf("Local.Open did not sort OIDC rules: %+v", r2.OIDC)
	}
}

func TestLocalClaimAndReleaseOIDCJTI(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s, err := Open("")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ClaimOIDCJTI("", time.Minute); err == nil {
			t.Fatal("empty jti accepted")
		}
		if _, err := s.ClaimOIDCJTI("jti-1", 0); err == nil {
			t.Fatal("zero ttl accepted")
		}

		ok, err := s.ClaimOIDCJTI("jti-1", time.Minute)
		if err != nil || !ok {
			t.Fatalf("first claim = (%v, %v), want (true, nil)", ok, err)
		}
		ok, err = s.ClaimOIDCJTI("jti-1", time.Minute)
		if err != nil || ok {
			t.Fatalf("duplicate claim = (%v, %v), want (false, nil)", ok, err)
		}
		if err := s.ReleaseOIDCJTI("jti-1"); err != nil {
			t.Fatalf("ReleaseOIDCJTI: %v", err)
		}
		ok, err = s.ClaimOIDCJTI("jti-1", time.Minute)
		if err != nil || !ok {
			t.Fatalf("claim after release = (%v, %v), want (true, nil)", ok, err)
		}

		// Expiry allows reuse.
		ok, err = s.ClaimOIDCJTI("jti-short", 20*time.Millisecond)
		if err != nil || !ok {
			t.Fatalf("short claim = (%v, %v)", ok, err)
		}
		time.Sleep(35 * time.Millisecond)
		ok, err = s.ClaimOIDCJTI("jti-short", time.Minute)
		if err != nil || !ok {
			t.Fatalf("claim after expiry = (%v, %v), want (true, nil)", ok, err)
		}

		// Concurrent race: exactly one winner.
		var wins atomic.Int32
		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if won, err := s.ClaimOIDCJTI("jti-race", time.Minute); err == nil && won {
					wins.Add(1)
				}
			}()
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatalf("concurrent ClaimOIDCJTI winners = %d, want 1", wins.Load())
		}

		// Bounded map eviction check.
		loc := s.(*Local)
		for i := range localMaxOIDCJTIs + 50 {
			if _, err := loc.ClaimOIDCJTI(fmt.Sprintf("cap-%d", i), time.Minute); err != nil {
				t.Fatal(err)
			}
		}
		loc.mu.Lock()
		n := len(loc.oidcJTIs)
		loc.mu.Unlock()
		if n > localMaxOIDCJTIs {
			t.Fatalf("oidcJTIs grew to %d, want <= %d", n, localMaxOIDCJTIs)
		}
	})
}

func TestRedisAndCacheOIDC(t *testing.T) {
	t.Parallel()
	mr, rawStore := newRedis(t)
	rs := rawStore.(*Redis)
	cache := NewCache(rs)
	cache.Resync()

	admin := newKey(t)
	room, err := cache.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}

	// EnsureOIDCRule through Cache persists to Redis and updates cached room immediately.
	if err := cache.EnsureOIDCRule(room.ID, OIDCRule{
		Name:   "now",
		Issuer: "https://now.tunn.sh",
		Claims: map[string]string{"env": "sandbox"},
	}); err != nil {
		t.Fatal(err)
	}
	cachedRoom, ok, err := cache.Room(room.ID)
	if err != nil || !ok {
		t.Fatalf("cache.Room: (%v, %v)", ok, err)
	}
	if len(cachedRoom.OIDC) != 1 || cachedRoom.OIDC[0].Name != "now" || cachedRoom.OIDC[0].Issuer != "https://now.tunn.sh" || cachedRoom.OIDC[0].Claims["env"] != "sandbox" {
		t.Fatalf("cached OIDC = %+v", cachedRoom.OIDC)
	}
	// Mutating cached room snapshot must not alias cache internals.
	cachedRoom.OIDC[0].Claims["env"] = "mutated"
	cachedAgain, _, _ := cache.Room(room.ID)
	if cachedAgain.OIDC[0].Claims["env"] != "sandbox" {
		t.Fatalf("cache Room.clone() aliased OIDC Claims: %+v", cachedAgain.OIDC)
	}

	// Idempotent EnsureOIDCRule does not bump Rev.
	rev := cachedAgain.Rev
	if err := cache.EnsureOIDCRule(room.ID, OIDCRule{
		Name:   "now",
		Issuer: "https://now.tunn.sh",
		Claims: map[string]string{"env": "sandbox"},
	}); err != nil {
		t.Fatal(err)
	}
	afterNoop, _, err := rs.Room(room.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterNoop.Rev != rev {
		t.Fatalf("Redis idempotent EnsureOIDCRule bumped Rev from %d to %d", rev, afterNoop.Rev)
	}

	// Cross-edge ClaimOIDCJTI + ReleaseOIDCJTI via second Redis client.
	edge2 := openRedis(t, mr)
	ok, err = cache.ClaimOIDCJTI("jti-cross-edge", 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("edge1 ClaimOIDCJTI = (%v, %v), want (true, nil)", ok, err)
	}
	if !mr.Exists("tunn:oidc:jti:jti-cross-edge") {
		t.Fatal("expected Redis key tunn:oidc:jti:jti-cross-edge to exist")
	}
	ok, err = edge2.ClaimOIDCJTI("jti-cross-edge", 30*time.Second)
	if err != nil || ok {
		t.Fatalf("edge2 duplicate ClaimOIDCJTI = (%v, %v), want (false, nil)", ok, err)
	}

	// ReleaseOIDCJTI allows retry from another edge.
	if err := cache.ReleaseOIDCJTI("jti-cross-edge"); err != nil {
		t.Fatalf("ReleaseOIDCJTI: %v", err)
	}
	ok, err = edge2.ClaimOIDCJTI("jti-cross-edge", 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("edge2 ClaimOIDCJTI after release = (%v, %v), want (true, nil)", ok, err)
	}

	// TTL expiry in Redis frees the jti.
	mr.FastForward(31 * time.Second)
	ok, err = cache.ClaimOIDCJTI("jti-cross-edge", 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("ClaimOIDCJTI after TTL expiry = (%v, %v), want (true, nil)", ok, err)
	}
}

func TestLocalAddAndRemoveOIDCRule(t *testing.T) {
	t.Parallel()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}

	// Invalid names must fail with ErrBadName.
	for _, bad := range []string{"", "Bad Name", "-leading", "trailing-", "UPPER", " spaced "} {
		if _, err := s.AddOIDCRule(room.ID, OIDCRule{Name: bad, Issuer: "https://issuer.example"}); !errors.Is(err, ErrBadName) {
			t.Errorf("AddOIDCRule(name=%q) = %v, want ErrBadName", bad, err)
		}
	}
	if _, err := s.AddOIDCRule(room.ID, OIDCRule{Name: "ci", Issuer: "   "}); err == nil {
		t.Fatal("empty issuer accepted by AddOIDCRule")
	}
	if _, err := s.AddOIDCRule("no-such-room", OIDCRule{Name: "ci", Issuer: "https://issuer.example"}); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("AddOIDCRule(missing room) = %v, want ErrNoRoom", err)
	}
	if _, err := s.RemoveOIDCRule("no-such-room", "ci"); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("RemoveOIDCRule(missing room) = %v, want ErrNoRoom", err)
	}
	if _, err := s.RemoveOIDCRule(room.ID, "missing"); !errors.Is(err, ErrNoMember) {
		t.Fatalf("RemoveOIDCRule(missing rule) = %v, want ErrNoMember", err)
	}

	// Pre-seed an auto-bound rule via EnsureOIDCRule ("rig" and "now").
	if err := s.EnsureOIDCRule(room.ID, OIDCRule{Name: "rig", Issuer: "https://rig.example"}); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureOIDCRule(room.ID, OIDCRule{Name: "now", Issuer: "https://now.example"}); err != nil {
		t.Fatal(err)
	}

	// AddOIDCRule must never silently overwrite "rig", "now", or any existing rule.
	for _, dup := range []string{"rig", "now"} {
		if _, err := s.AddOIDCRule(room.ID, OIDCRule{Name: dup, Issuer: "https://other.example"}); !errors.Is(err, ErrNameTaken) {
			t.Fatalf("AddOIDCRule(dup %q) = %v, want ErrNameTaken", dup, err)
		}
	}

	// Adding a rule with a different name but identical Issuer+Claims MUST succeed
	// (never silently no-op like EnsureOIDCRule).
	claims := map[string]string{"repository": "org/app"}
	added1, err := s.AddOIDCRule(room.ID, OIDCRule{
		Name:   "zeta-ci",
		Issuer: "https://token.actions.githubusercontent.com",
		Claims: claims,
	})
	if err != nil {
		t.Fatalf("AddOIDCRule(zeta-ci): %v", err)
	}
	claims["repository"] = "mutated-input"
	added1.Claims["repository"] = "mutated-output"

	added2, err := s.AddOIDCRule(room.ID, OIDCRule{
		Name:   "alpha-ci",
		Issuer: "https://token.actions.githubusercontent.com",
		Claims: map[string]string{"repository": "org/app"},
	})
	if err != nil {
		t.Fatalf("AddOIDCRule(alpha-ci): %v", err)
	}
	if added2.Name != "alpha-ci" || added2.Added.IsZero() {
		t.Fatalf("added2 = %+v", added2)
	}

	// Duplicate name with identical Issuer+Claims still returns ErrNameTaken.
	if _, err := s.AddOIDCRule(room.ID, OIDCRule{
		Name:   "alpha-ci",
		Issuer: "https://token.actions.githubusercontent.com",
		Claims: map[string]string{"repository": "org/app"},
	}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("AddOIDCRule(duplicate alpha-ci) = %v, want ErrNameTaken", err)
	}

	r, ok, err := s.Room(room.ID)
	if err != nil || !ok {
		t.Fatalf("Room: (%v, %v)", ok, err)
	}
	// Sorted by Name: alpha-ci, now, rig, zeta-ci.
	if len(r.OIDC) != 4 || r.OIDC[0].Name != "alpha-ci" || r.OIDC[1].Name != "now" || r.OIDC[2].Name != "rig" || r.OIDC[3].Name != "zeta-ci" {
		t.Fatalf("OIDC not sorted: %+v", r.OIDC)
	}
	if r.OIDC[3].Claims["repository"] != "org/app" {
		t.Fatalf("zeta-ci claims aliased: %+v", r.OIDC[3].Claims)
	}

	// RemoveOIDCRule removes by name, bumps Rev, and returns ErrNoMember on repeat.
	revBefore := r.Rev
	removed, err := s.RemoveOIDCRule(room.ID, "zeta-ci")
	if err != nil {
		t.Fatalf("RemoveOIDCRule: %v", err)
	}
	if removed.Name != "zeta-ci" || removed.Claims["repository"] != "org/app" {
		t.Fatalf("removed = %+v", removed)
	}
	rAfter, _, _ := s.Room(room.ID)
	if rAfter.Rev != revBefore+1 || len(rAfter.OIDC) != 3 {
		t.Fatalf("after RemoveOIDCRule: rev=%d (want %d) oidc=%+v", rAfter.Rev, revBefore+1, rAfter.OIDC)
	}
	if _, err := s.RemoveOIDCRule(room.ID, "zeta-ci"); !errors.Is(err, ErrNoMember) {
		t.Fatalf("second RemoveOIDCRule = %v, want ErrNoMember", err)
	}
}

func TestRedisAndCacheAddRemoveOIDCRule(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	a, b := newCacheEdge(t, mr, "a"), newCacheEdge(t, mr, "b")

	room, err := a.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	b.deliver(t)

	if err := a.EnsureOIDCRule(room.ID, OIDCRule{Name: "now", Issuer: "https://now.tunn.sh"}); err != nil {
		t.Fatal(err)
	}
	b.deliver(t)

	// Duplicate name ("now") fails with ErrNameTaken and publishes no event.
	if _, err := a.AddOIDCRule(room.ID, OIDCRule{Name: "now", Issuer: "https://other.example"}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("AddOIDCRule(dup now) = %v, want ErrNameTaken", err)
	}

	added, err := a.AddOIDCRule(room.ID, OIDCRule{
		Name:   "github-ci",
		Issuer: "https://token.actions.githubusercontent.com",
		Claims: map[string]string{"repository": "org/repo"},
	})
	if err != nil {
		t.Fatalf("AddOIDCRule: %v", err)
	}
	if added.Name != "github-ci" {
		t.Fatalf("added = %+v", added)
	}
	evAdd := b.deliver(t)
	if evAdd.Room != room.ID || evAdd.Rev != 3 {
		t.Fatalf("AddOIDCRule event = %+v, want room=%s rev=3", evAdd, room.ID)
	}
	br, ok, err := b.Room(room.ID)
	if err != nil || !ok || len(br.OIDC) != 2 || br.OIDC[0].Name != "github-ci" || br.OIDC[1].Name != "now" {
		t.Fatalf("edge B Room after AddOIDCRule = (%+v, %v, %v)", br.OIDC, ok, err)
	}

	removed, err := a.RemoveOIDCRule(room.ID, "github-ci")
	if err != nil {
		t.Fatalf("RemoveOIDCRule: %v", err)
	}
	if removed.Name != "github-ci" {
		t.Fatalf("removed = %+v", removed)
	}
	evRem := b.deliver(t)
	if evRem.Room != room.ID || evRem.Rev != 4 {
		t.Fatalf("RemoveOIDCRule event = %+v, want room=%s rev=4", evRem, room.ID)
	}
	br2, ok, err := b.Room(room.ID)
	if err != nil || !ok || len(br2.OIDC) != 1 || br2.OIDC[0].Name != "now" {
		t.Fatalf("edge B Room after RemoveOIDCRule = (%+v, %v, %v)", br2.OIDC, ok, err)
	}
	if _, err := a.RemoveOIDCRule(room.ID, "github-ci"); !errors.Is(err, ErrNoMember) {
		t.Fatalf("second RemoveOIDCRule = %v, want ErrNoMember", err)
	}
}

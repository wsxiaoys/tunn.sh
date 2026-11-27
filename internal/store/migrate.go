package store

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/redis/go-redis/v9"
)

// MigrationReport counts what MigrateToRedis did.
type MigrationReport struct {
	Rooms   int // rooms found in the local store
	Written int // rooms written (or completed) in Redis
	Skipped int // rooms already in Redis with identical content and index
	// Warnings from loading the local store (skipped members, admin-less
	// rooms), the same ones a local-store server logs at startup.
	Warnings []string
}

// MigrateToRedis copies every room in the local store at roomsDir into the
// Redis at redisURL, then reads each one back and compares (PLAN-M9 §3,
// M9.3). It never touches the files in roomsDir, so the local store stays a
// fallback.
//
// Rooms are loaded and validated exactly as a local-store server loads them,
// and stored under the M9.2 keys with the shared room encoding. It is
// idempotent: a room already in Redis with identical bytes and a complete key
// index is skipped. It refuses to clobber: a room in Redis with different
// content, or a key indexed to a different room, is an error. Rooms migrated
// before such an error stay migrated; a re-run skips them.
func MigrateToRedis(roomsDir, redisURL string) (MigrationReport, error) {
	var rep MigrationReport
	if roomsDir == "" {
		return rep, errors.New("migrate: no rooms directory")
	}
	// Open would create a missing directory; a migration only reads.
	if fi, err := os.Stat(roomsDir); err != nil {
		return rep, fmt.Errorf("migrate: %w", err)
	} else if !fi.IsDir() {
		return rep, fmt.Errorf("migrate: %s is not a directory", roomsDir)
	}
	st, err := Open(roomsDir)
	if err != nil {
		return rep, fmt.Errorf("migrate: load %s: %w", roomsDir, err)
	}
	local := st.(*Local)
	rep.Warnings = local.Warnings()

	rst, err := OpenRedis(redisURL)
	if err != nil {
		return rep, fmt.Errorf("migrate: %w", err)
	}
	rs := rst.(*Redis)
	defer rs.c.Close()

	ids := make([]string, 0, len(local.rooms))
	for id := range local.rooms {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	rep.Rooms = len(ids)

	for _, id := range ids {
		wrote, err := rs.migrateRoom(local.rooms[id])
		if err != nil {
			return rep, fmt.Errorf("migrate: room %s: %w", id, err)
		}
		if wrote {
			rep.Written++
		} else {
			rep.Skipped++
		}
	}
	for _, id := range ids {
		if err := rs.verifyRoom(local.rooms[id]); err != nil {
			return rep, fmt.Errorf("migrate: verify room %s: %w", id, err)
		}
	}
	return rep, nil
}

// migrateRoom writes room r and its key index unless they are already there.
// wrote is false when nothing needed writing.
func (s *Redis) migrateRoom(r *Room) (wrote bool, err error) {
	want, err := encodeRoom(r)
	if err != nil {
		return false, err
	}
	ctx, cancel := redisCtx()
	defer cancel()
	keys := []string{redisRoomKey(r.ID)}
	for _, m := range r.Members {
		keys = append(keys, redisKeyKey(m.Key))
	}
	err = s.txn(ctx, func(tx *redis.Tx) error {
		wrote = false
		have, err := tx.Get(ctx, redisRoomKey(r.ID)).Bytes()
		switch {
		case errors.Is(err, redis.Nil):
			have = nil
		case err != nil:
			return err
		case !bytes.Equal(have, want):
			return errors.New("already in redis with different content; not overwriting")
		}
		var claim []string
		for _, m := range r.Members {
			owner, err := keyRoom(ctx, tx, m.Key)
			if err != nil {
				return err
			}
			switch owner {
			case r.ID:
			case "":
				claim = append(claim, m.Key)
			default:
				return fmt.Errorf("member %s: key already belongs to room %s in redis", m.Name, owner)
			}
		}
		if have != nil && len(claim) == 0 {
			return nil
		}
		wrote = true
		return commitRoom(ctx, tx, r, claim, nil)
	}, keys...)
	return wrote, err
}

// verifyRoom reads room r and its key index back and compares them with r.
func (s *Redis) verifyRoom(r *Room) error {
	want, err := encodeRoom(r)
	if err != nil {
		return err
	}
	ctx, cancel := redisCtx()
	defer cancel()
	have, err := s.c.Get(ctx, redisRoomKey(r.ID)).Bytes()
	if err != nil {
		return fmt.Errorf("read back: %w", err)
	}
	if !bytes.Equal(have, want) {
		return errors.New("room in redis differs from the disk file")
	}
	for _, m := range r.Members {
		owner, err := keyRoom(ctx, s.c, m.Key)
		if err != nil {
			return fmt.Errorf("read back: %w", err)
		}
		if owner != r.ID {
			return fmt.Errorf("member %s: key indexed to %q", m.Name, owner)
		}
	}
	return nil
}

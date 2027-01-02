package muxer

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
)

type resolvedLocalSocket struct {
	path     string
	explicit bool
	linfo    os.FileInfo
	gen      uint64
}

// localSocketResolver unifies zero-probe local Unix socket discovery,
// serialized cold-start, inode-safe stale-socket recovery, and cached-hub
// eviction on path switch across socket-backed muxers (rex and hc).
type localSocketResolver struct {
	mu  sync.Mutex
	gen atomic.Uint64

	// envVar names the explicit socket override environment variable
	// (e.g. REX_SERVER, HC_SOCKET).
	envVar string

	// parseEnv optionally parses a non-empty envVar value into a local socket
	// path. When nil, the trimmed envVar value is used directly and a
	// whitespace-only value is treated as unset.
	parseEnv func(raw string) (string, error)

	// candidates returns the ordered auto-discovery socket candidate paths.
	candidates func() []string

	// startName and startArgs are passed to runMuxer to cold-start the local
	// server when auto-discovery finds no socket and allowStart is true.
	startName string
	startArgs []string

	// notFoundErr is returned when auto-discovery finds no candidate socket.
	notFoundErr error

	// onSwitch is called with the previous socket path when stale-socket
	// recovery switches to a different path so the caller can evict its old
	// cached hub.
	onSwitch func(prevPath string)
}

func (r *localSocketResolver) explicitEnv() (string, bool) {
	raw := envLookup(r.envVar)
	if r.parseEnv == nil {
		raw = strings.TrimSpace(raw)
	}
	return raw, raw != ""
}

func (r *localSocketResolver) resolveAuto(skip map[string]struct{}) (resolvedLocalSocket, error) {
	gen := r.gen.Load()
	for _, p := range r.candidates() {
		if _, ignored := skip[p]; ignored {
			continue
		}
		linfo, err := os.Lstat(p)
		if err != nil {
			continue
		}
		if linfo.Mode()&os.ModeSocket == 0 {
			if linfo.Mode()&os.ModeSymlink == 0 {
				continue
			}
			info, serr := os.Stat(p)
			if serr != nil || info.Mode()&os.ModeSocket == 0 {
				continue
			}
		}
		return resolvedLocalSocket{
			path:  p,
			linfo: linfo,
			gen:   gen,
		}, nil
	}
	return resolvedLocalSocket{}, r.notFoundErr
}

func (r *localSocketResolver) resolve(skip map[string]struct{}) (resolvedLocalSocket, error) {
	if raw, ok := r.explicitEnv(); ok {
		p := raw
		if r.parseEnv != nil {
			var err error
			p, err = r.parseEnv(raw)
			if err != nil {
				return resolvedLocalSocket{}, err
			}
		}
		return resolvedLocalSocket{path: p, explicit: true}, nil
	}
	return r.resolveAuto(skip)
}

func (r *localSocketResolver) socketPath() (string, error) {
	res, err := r.resolve(nil)
	if err != nil {
		return "", err
	}
	return res.path, nil
}

func (r *localSocketResolver) ensureSocket(ctx context.Context) (string, error) {
	res, _, err := r.ensureResolved(ctx)
	if err != nil {
		return "", err
	}
	return res.path, nil
}

func (r *localSocketResolver) ensureResolved(ctx context.Context) (resolvedLocalSocket, bool, error) {
	if res, err := r.resolve(nil); err == nil {
		return res, false, nil
	} else if _, ok := r.explicitEnv(); ok {
		return resolvedLocalSocket{}, false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if res, err := r.resolve(nil); err == nil {
		return res, false, nil
	} else if _, ok := r.explicitEnv(); ok {
		return resolvedLocalSocket{}, false, err
	}
	if err := runMuxerDaemon(ctx, r.startName, r.startArgs...); err != nil {
		return resolvedLocalSocket{}, true, err
	}
	r.gen.Add(1)
	res, err := r.resolve(nil)
	return res, true, err
}

// isLocalStaleSocketErr reports whether a dial to an auto-discovered Unix
// socket failed in a way that means the socket we resolved is gone: either a
// dead socket left behind (ECONNREFUSED) or a socket another goroutine/process
// already cleaned up or replaced (ENOENT). Both are recoverable by re-resolving
// the candidates under r.mu and, when allowed, starting the server once.
func isLocalStaleSocketErr(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT)
}

// recoverStale handles ECONNREFUSED/ENOENT on an auto-discovered Unix socket
// path. Under r.mu it verifies stale.path is still the same Unix socket inode
// (never unlinking regular files, symlinks, or a socket replaced by another
// goroutine or process), removes the stale socket, and re-checks candidate
// paths. When no candidate remains and allowStart && !alreadyStarted, it runs
// the cold-start command once and re-resolves the socket path.
func (r *localSocketResolver) recoverStale(
	ctx context.Context,
	stale resolvedLocalSocket,
	skip map[string]struct{},
	allowStart bool,
	alreadyStarted bool,
) (next resolvedLocalSocket, startedNow bool, ok bool, err error) {
	if stale.explicit {
		return resolvedLocalSocket{}, false, false, nil
	}
	if _, hasExplicit := r.explicitEnv(); hasExplicit {
		return resolvedLocalSocket{}, false, false, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, hasExplicit := r.explicitEnv(); hasExplicit {
		return resolvedLocalSocket{}, false, false, nil
	}

	if stale.gen == r.gen.Load() {
		if curInfo, lerr := os.Lstat(stale.path); lerr == nil {
			if curInfo.Mode()&os.ModeSocket != 0 && stale.linfo != nil && os.SameFile(stale.linfo, curInfo) {
				if rerr := os.Remove(stale.path); rerr == nil || errors.Is(rerr, os.ErrNotExist) {
					r.gen.Add(1)
				} else {
					skip[stale.path] = struct{}{}
				}
			} else if curInfo.Mode()&os.ModeSocket == 0 {
				// Never unlink a regular file or symlink; skip this candidate for
				// the remainder of this operation.
				skip[stale.path] = struct{}{}
			}
		}
	}

	if res, rerr := r.resolveAuto(skip); rerr == nil {
		return res, false, true, nil
	}

	if !allowStart || alreadyStarted {
		return resolvedLocalSocket{}, false, false, nil
	}

	if serr := runMuxerDaemon(ctx, r.startName, r.startArgs...); serr != nil {
		return resolvedLocalSocket{}, true, false, serr
	}
	r.gen.Add(1)
	res, rerr := r.resolveAuto(skip)
	if rerr != nil {
		return resolvedLocalSocket{}, true, false, rerr
	}
	return res, true, true, nil
}

// withSocket resolves the local socket (starting the server when allowStart is
// true and no socket exists) and invokes fn. When the explicit override env var
// is unset and fn fails with ECONNREFUSED/ENOENT on a stale auto-discovered
// Unix socket, it cleans up the stale socket, falls through to any remaining
// live candidate, evicts the previous cached hub when the resolved path
// changes, and (when allowStart is true) runs the start command at most once
// before retrying fn. Live sockets are never dial-probed ahead of fn.
func (r *localSocketResolver) withSocket(ctx context.Context, allowStart bool, fn func(sockPath string) error) error {
	var (
		res     resolvedLocalSocket
		started bool
		err     error
	)
	if allowStart {
		res, started, err = r.ensureResolved(ctx)
	} else {
		res, err = r.resolve(nil)
	}
	if err != nil {
		return err
	}

	var skip map[string]struct{}
	maxRecoveries := len(r.candidates()) + 2
	for attempt := 0; ; attempt++ {
		err = fn(res.path)
		if err == nil || started || res.explicit || !isLocalStaleSocketErr(err) || attempt >= maxRecoveries {
			return err
		}
		if skip == nil {
			skip = map[string]struct{}{}
		}
		prevPath := res.path
		next, startedNow, ok, recErr := r.recoverStale(ctx, res, skip, allowStart, started)
		if recErr != nil {
			return recErr
		}
		if !ok {
			return err
		}
		if prevPath != next.path && r.onSwitch != nil {
			r.onSwitch(prevPath)
		}
		res = next
		if startedNow {
			started = true
		}
	}
}

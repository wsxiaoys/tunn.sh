// The `tunn dial` C-API logic, kept out of the cgo file so it can be
// unit-tested: a Go test cannot import "C" itself, so the exported shims in
// export.go are thin wrappers and the JSON/session contract lives here
// (mirroring roomapi.go / socksapi.go).
package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"tunn.sh/internal/device/bridge"
	"tunn.sh/internal/tnet"
	"tunn.sh/internal/x/link"
)

// dialSession is the minimal interface dialSessions needs from
// *bridge.Session, allowing unit tests to swap dialStartSession.
type dialSession interface {
	Write(p []byte) error
	Probe()
	Close() error
}

// dialStartSession starts one in-process bridge.Session; tests can swap it
// to exercise the C-API framing and lifecycle without dialing a network.
var dialStartSession = func(cfg bridge.Config) (dialSession, error) {
	return bridge.Start(cfg)
}

// dialRelayTransport builds the link.RelayTransport for one dial session;
// tests can swap it to verify target and port propagation.
var dialRelayTransport = func(c *tnet.Client, target, port string) link.RelayTransport {
	return c.RelayTransport(target, port)
}

// dialBeforeOnLinkLock is an optional test hook called right before OnLink
// acquires statusMu, letting tests synchronize without wall-clock sleeps.
var dialBeforeOnLinkLock func()

type dialEntry struct {
	sess    dialSession
	stopped atomic.Bool
	closed  bool
}

// dialMu guards dialSeq and dialSessions: a live dial session is looked up by
// the non-zero numeric handle (1, 2, ...) handed to the caller.
var (
	dialMu       sync.Mutex
	dialSeq      uint64
	dialSessions = map[uint64]*dialEntry{}
)

// dialStart starts an in-process dial session for one tunn.sh target and
// renders the reply the C API returns:
//
//	{"id":1}          on success
//	{"error":"..."}   on failure
//
// Incoming stream bytes are delivered via postBytes; route/link status updates
// (`{"event":"status",...}`) and stream termination (`{"event":"closed",...}`)
// are delivered via postString.
func dialStart(
	relay, target, port, user, keyPEM, hostKeyLine, room string,
	postBytes func([]byte) bool,
	postString func(string) bool,
) string {
	_ = user // relay and node sshd authorize by key; tnet defaults SSH user to "tunn"
	normalizedRelay := normalizeRelay(relay)
	client, err := libtunnClient(normalizedRelay, keyPEM, hostKeyLine)
	if err != nil {
		return errorJSON(err)
	}
	cfg, err := relayConfig(normalizedRelay, "tunn", keyPEM, hostKeyLine)
	if err != nil {
		return errorJSON(err)
	}

	dialMu.Lock()
	dialSeq++
	id := dialSeq
	entry := &dialEntry{}
	dialMu.Unlock()

	var (
		statusMu     sync.Mutex
		statusClosed bool
		curRoute     link.Route
		hasRoute     bool
		curLink      bool
		hasLink      bool
		curReconnect link.ReconnectStatus
	)

	sess, err := dialStartSession(bridge.Config{
		Relay:      cfg.Relay,
		User:       cfg.User,
		Target:     target,
		Port:       port,
		Signer:     cfg.Signer,
		HostKey:    cfg.HostKey,
		HostKeyPin: cfg.HostKeyPin,
		Transport:  dialRelayTransport(client, target, port),
		Room:       room,
		Cache:      libtunnCache,
		Log:        appDebugLog.writerFor(target),
		OnData: func(chunk []byte) bool {
			if entry.stopped.Load() {
				return false
			}
			if postBytes == nil {
				return true
			}
			return postBytes(chunk)
		},
		OnRoute: func(rt link.Route) {
			statusMu.Lock()
			defer statusMu.Unlock()
			if statusClosed || entry.stopped.Load() {
				return
			}
			curRoute = rt
			hasRoute = true
			if postString != nil {
				postString(dialStatusEventJSON(curRoute, hasRoute, curLink, hasLink, curReconnect))
			}
		},
		OnLink: func(up bool) {
			if h := dialBeforeOnLinkLock; h != nil {
				h()
			}
			statusMu.Lock()
			defer statusMu.Unlock()
			if statusClosed || entry.stopped.Load() {
				return
			}
			curLink = up
			hasLink = true
			if up {
				curReconnect = link.ReconnectStatus{}
			}
			if postString != nil {
				postString(dialStatusEventJSON(curRoute, hasRoute, curLink, hasLink, curReconnect))
			}
		},
		OnReconnect: func(st link.ReconnectStatus) {
			statusMu.Lock()
			defer statusMu.Unlock()
			if statusClosed || entry.stopped.Load() {
				return
			}
			curReconnect = st
			if postString != nil && hasLink && !curLink {
				postString(dialStatusEventJSON(curRoute, hasRoute, curLink, hasLink, curReconnect))
			}
		},
		OnClose: func(cerr error) {
			dialMu.Lock()
			entry.closed = true
			if dialSessions[id] == entry {
				delete(dialSessions, id)
			}
			dialMu.Unlock()

			statusMu.Lock()
			statusClosed = true
			if postString != nil && !entry.stopped.Load() {
				postString(dialClosedEventJSON(cerr))
			}
			statusMu.Unlock()
		},
	})
	if err != nil {
		return errorJSON(err)
	}

	dialMu.Lock()
	entry.sess = sess
	if !entry.closed {
		dialSessions[id] = entry
	}
	dialMu.Unlock()
	return jsonString(map[string]uint64{"id": id})
}

// dialWrite enqueues outbound bytes for the live session identified by id:
//
//	 0  on success (including empty data when the session is open)
//	-1  when id is unknown or the session is closed
//	-2  when the session's bounded write buffer is full
func dialWrite(id uint64, data []byte) int32 {
	if id == 0 {
		return -1
	}
	dialMu.Lock()
	entry := dialSessions[id]
	var sess dialSession
	if entry != nil && !entry.closed {
		sess = entry.sess
	}
	dialMu.Unlock()
	if sess == nil {
		return -1
	}
	err := sess.Write(data)
	if err == nil {
		return 0
	}
	if errors.Is(err, bridge.ErrWriteBufferFull) {
		return -2
	}
	return -1
}

// dialProbe triggers an immediate liveness probe of the live resume transport
// for the session identified by id, or for every live session when id == 0.
// Strictly non-blocking.
func dialProbe(id uint64) {
	var targets []dialSession
	dialMu.Lock()
	if id == 0 {
		for _, entry := range dialSessions {
			if entry != nil && !entry.closed && !entry.stopped.Load() && entry.sess != nil {
				targets = append(targets, entry.sess)
			}
		}
	} else if entry := dialSessions[id]; entry != nil && !entry.closed && !entry.stopped.Load() && entry.sess != nil {
		targets = append(targets, entry.sess)
	}
	dialMu.Unlock()
	for _, sess := range targets {
		sess.Probe()
	}
}

// dialStop unregisters the session identified by id and closes it
// asynchronously so tunn_dial_stop never blocks the Flutter UI isolate.
// It is idempotent.
func dialStop(id uint64) {
	if id == 0 {
		return
	}
	dialMu.Lock()
	entry := dialSessions[id]
	if entry != nil {
		entry.stopped.Store(true)
		delete(dialSessions, id)
	}
	dialMu.Unlock()
	if entry != nil && entry.sess != nil {
		go func() { _ = entry.sess.Close() }()
	}
}

// dialStatusEventJSON renders a pushed status event from the latest cached
// route, link, and reconnect state:
//
//	{"event":"status","state":"ready","route":"direct","rtt_ms":12,"link":"up"}
//	{"event":"status","state":"pending","link":"up"}
func dialStatusEventJSON(rt link.Route, hasRoute, linkUp, hasLink bool, reconnect link.ReconnectStatus) string {
	out := map[string]any{
		"event": "status",
	}
	if hasRoute {
		out["state"] = "ready"
		out["route"] = rt.Kind
		out["rtt_ms"] = rt.RTT.Milliseconds()
		if rt.Amp {
			out["amp"] = true
		}
	} else {
		out["state"] = "pending"
	}
	if hasLink {
		if linkUp {
			out["link"] = "up"
		} else {
			out["link"] = "down"
		}
	}
	if hasLink && !linkUp && reconnect.Phase != "" {
		out["reconnect_phase"] = reconnect.Phase
		out["reconnect_attempt"] = reconnect.Attempt
		if reconnect.LastErr != "" {
			out["reconnect_error"] = reconnect.LastErr
		}
	}
	return jsonString(out)
}

// dialClosedEventJSON renders a pushed close event when dial.Dial / the bridge session terminates:
//
//	{"event":"closed"}                 clean close or context cancellation
//	{"event":"closed","error":"..."}   non-cancellation failure
func dialClosedEventJSON(err error) string {
	out := map[string]any{
		"event": "closed",
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		out["error"] = err.Error()
	}
	return jsonString(out)
}

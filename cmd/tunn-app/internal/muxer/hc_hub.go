package muxer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
)

var hcHubs = newHubRegistry(func(h *hcHub) { h.close() })

// hcHubFor returns the shared persistent framed hub for sockPath, creating it
// lazily on first use.
func hcHubFor(sockPath string) *hcHub {
	return hcHubs.forKey(sockPath, newHCHub)
}

// closeHCHub closes and removes the cached hub for sockPath (used in tests).
func closeHCHub(sockPath string) {
	hcHubs.closeKey(sockPath)
}

// resetHCHubs closes and clears every cached hcHub (used in tests).
func resetHCHubs() {
	hcHubs.reset()
}

const hcHerdrAppDocName = "herdr-app"

// hcHerdrSpace caches the read-only space metadata from herdr-core's
// "herdr-app" document (owned by Herdr.app; never written by tunn.sh).
type hcHerdrSpace struct {
	ID     string
	Name   string
	Folder string
}

// hcHub maintains a single persistent, auto-reconnecting framed hcConn to one
// local herdr-core socket, caching live terminal metadata incrementally from
// `events.subscribe` notifications and read-only "herdr-app" space metadata
// from `doc.get`, recovering cleanly on `missed` or drop.
type hcHub struct {
	sockPath string
	hubConnSlot[hcHubConn]

	seq      uint64
	order    []string
	terms    map[string]*hcTerminal
	lastUnit string

	herdrDocVersion uint64
	herdrSpaceOrder []string
	herdrSpaces     map[string]hcHerdrSpace
}

type hcHubConn struct {
	hub       *hcHub
	client    *hcConn
	eventChan uint32
	extraCh   chan struct{}
	hubEventLoop[hcNotification]

	// lineBuf is touched only from the hcConn channel callback (serialized per
	// channel by hcChannelEntry.mu). pendingCredit accumulates bytes consumed on
	// eventChan so run() sends CREDIT frames off the readLoop goroutine;
	// docRefreshPending coalesces live "herdr-app" doc refreshes on run().
	lineBuf           []byte
	pendingCredit     atomic.Uint32
	docRefreshPending atomic.Bool
}

func newHCHub(sockPath string) *hcHub {
	return &hcHub{
		sockPath: sockPath,
		terms:    map[string]*hcTerminal{},
	}
}

func (h *hcHub) close() {
	h.closeConn(func(hc *hcHubConn) {
		_ = hc.client.Close()
		<-hc.done
	})
}

func (hc *hcHubConn) enqueueNotification(method string, params json.RawMessage) {
	cp := append(json.RawMessage(nil), params...)
	hc.enqueue(hcNotification{method: method, params: cp})
}

func (hc *hcHubConn) handleEventChannelFrame(kind uint8, payload []byte) {
	switch kind {
	case hcFrameData:
		if len(payload) == 0 {
			return
		}
		hc.lineBuf = append(hc.lineBuf, payload...)
		for {
			idx := bytes.IndexByte(hc.lineBuf, '\n')
			if idx < 0 {
				break
			}
			line := bytes.TrimSpace(hc.lineBuf[:idx])
			hc.lineBuf = hc.lineBuf[idx+1:]
			if len(line) == 0 {
				continue
			}
			var msg struct {
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(line, &msg) == nil && msg.Method != "" {
				hc.enqueueNotification(msg.Method, msg.Params)
			}
		}
		if len(hc.lineBuf) == 0 {
			hc.lineBuf = hc.lineBuf[:0]
		}
		if hc.pendingCredit.Add(uint32(len(payload))) >= hcCreditBatchBytes {
			hc.signalExtra()
		}

	case hcFrameClose:
		// Event stream ended; close client so the next operation reconnects.
		go func() { _ = hc.client.Close() }()
	}
}

func (hc *hcHubConn) signalExtra() {
	select {
	case hc.extraCh <- struct{}{}:
	default:
	}
}

func (hc *hcHubConn) scheduleDocRefresh() {
	hc.docRefreshPending.Store(true)
	hc.signalExtra()
}

func (hc *hcHubConn) flushExtra() {
	if n := hc.pendingCredit.Swap(0); n > 0 && hc.eventChan > 0 {
		_ = hc.client.SendCredit(hc.eventChan, n)
	}
	if hc.docRefreshPending.Swap(false) {
		rctx, cancel := context.WithTimeout(hc.client.context(), hcDocRPCTimeout)
		hc.hub.refreshHerdrDoc(rctx, hc.client)
		cancel()
	}
}

func (hc *hcHubConn) handleNotification(note hcNotification) {
	if hc.hub.applyNotification(note) {
		hc.scheduleDocRefresh()
	}
}

func (hc *hcHubConn) run() {
	hc.hubEventLoop.run(
		hc.client.Done(),
		hc.extraCh,
		hc.flushExtra,
		hc.handleNotification,
		func() {
			hc.docRefreshPending.Store(false)
			rctx, cancel := context.WithTimeout(hc.client.context(), hcRPCTimeout)
			_ = hc.hub.fullRefresh(rctx, hc.client)
			cancel()
		},
		func() {
			hc.hub.clear(hc)
		},
	)
}

func (h *hcHub) ensureConnected(ctx context.Context) (*hcHubConn, error) {
	return h.ensure(
		func(hc *hcHubConn) <-chan struct{} { return hc.client.Done() },
		func() (*hcHubConn, error) {
			hc := &hcHubConn{
				hub:          h,
				extraCh:      make(chan struct{}, 1),
				hubEventLoop: newHubEventLoop[hcNotification](),
			}
			client, err := hcConnect(ctx, h.sockPath, hc.enqueueNotification)
			if err != nil {
				return nil, err
			}
			hc.client = client

			// Subscribe with empty params so herdr-core streams both terminal
			// events and document events (passing "docs" drops terminal events).
			raw, err := client.Call(ctx, "events.subscribe", map[string]any{})
			if err != nil {
				_ = client.Close()
				return nil, err
			}
			var sub struct {
				Channel   *uint32      `json:"channel"`
				Seq       uint64       `json:"seq"`
				Terminals []hcTerminal `json:"terminals"`
			}
			if err := json.Unmarshal(raw, &sub); err != nil {
				_ = client.Close()
				return nil, fmt.Errorf("hc: decode events.subscribe: %w", err)
			}

			h.replaceSnapshot(sub.Seq, sub.Terminals)

			if sub.Channel != nil && *sub.Channel > 0 {
				hc.eventChan = *sub.Channel
				client.RegisterChannel(*sub.Channel, hcChannelHandler{
					onFrame: hc.handleEventChannelFrame,
				})
			}

			docCtx, docCancel := context.WithTimeout(ctx, hcDocRPCTimeout)
			h.refreshHerdrDoc(docCtx, client)
			docCancel()
			return hc, nil
		},
		func(hc *hcHubConn) { go hc.run() },
	)
}

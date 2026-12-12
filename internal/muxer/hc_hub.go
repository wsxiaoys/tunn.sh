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

// hcHub maintains a single persistent, auto-reconnecting framed hcConn to one
// local herdr-core socket, caching live terminal metadata incrementally from
// `events.subscribe` notifications and recovering cleanly on `missed` or drop.
type hcHub struct {
	sockPath string
	hubConnSlot[hcHubConn]

	seq      uint64
	order    []string
	terms    map[string]*hcTerminal
	lastUnit string
}

type hcHubConn struct {
	hub       *hcHub
	client    *hcConn
	eventChan uint32
	creditCh  chan struct{}
	hubEventLoop[hcNotification]

	// lineBuf is touched only from the hcConn channel callback (serialized per
	// channel by hcChannelEntry.mu). pendingCredit accumulates bytes consumed on
	// eventChan so run() sends CREDIT frames off the readLoop goroutine.
	lineBuf       []byte
	pendingCredit atomic.Uint32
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
			select {
			case hc.creditCh <- struct{}{}:
			default:
			}
		}

	case hcFrameClose:
		// Event stream ended; close client so the next operation reconnects.
		go func() { _ = hc.client.Close() }()
	}
}

func (hc *hcHubConn) run() {
	hc.hubEventLoop.run(
		hc.client.Done(),
		hc.creditCh,
		func() {
			if n := hc.pendingCredit.Swap(0); n > 0 && hc.eventChan > 0 {
				_ = hc.client.SendCredit(hc.eventChan, n)
			}
		},
		hc.hub.applyNotification,
		func() {
			rctx, cancel := context.WithTimeout(context.Background(), hcRPCTimeout)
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
				creditCh:     make(chan struct{}, 1),
				hubEventLoop: newHubEventLoop[hcNotification](),
			}
			client, err := hcConnect(ctx, h.sockPath, hc.enqueueNotification)
			if err != nil {
				return nil, err
			}
			hc.client = client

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
			return hc, nil
		},
		func(hc *hcHubConn) { go hc.run() },
	)
}

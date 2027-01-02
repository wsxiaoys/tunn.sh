package muxer

import (
	"encoding/json"
	"errors"
	"strconv"
	"sync"
)

// rpcResult carries one JSON-RPC response (or transport failure) from a
// connection's reader loop back to the waiting Call goroutine.
type rpcResult struct {
	payload  json.RawMessage
	errBytes json.RawMessage
	connErr  error
}

// rpcPending tracks in-flight JSON-RPC requests awaiting responses by ID,
// along with the connection's closed state and terminal error.
type rpcPending struct {
	mu       sync.Mutex
	nextID   uint64
	waiters  map[string]chan rpcResult
	closed   bool
	closeErr error
}

func newRPCPending(startID uint64) rpcPending {
	return rpcPending{
		nextID:  startID,
		waiters: make(map[string]chan rpcResult),
	}
}

// alloc registers a new pending request, returning its numeric ID, string key,
// and buffered result channel. Returns an error if the connection is closed.
func (p *rpcPending) alloc() (uint64, string, chan rpcResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		err := p.closeErr
		if err == nil {
			err = errors.New("connection closed")
		}
		return 0, "", nil, err
	}
	p.nextID++
	numID := p.nextID
	key := strconv.FormatUint(numID, 10)
	ch := make(chan rpcResult, 1)
	p.waiters[key] = ch
	return numID, key, ch, nil
}

// resolve delivers res to the waiter registered under id, if any.
func (p *rpcPending) resolve(id string, res rpcResult) {
	p.mu.Lock()
	ch, ok := p.waiters[id]
	if ok {
		delete(p.waiters, id)
	}
	p.mu.Unlock()
	if ok {
		ch <- res
	}
}

// remove deletes a pending waiter (e.g. on marshal, write, or timeout failure).
func (p *rpcPending) remove(id string) {
	p.mu.Lock()
	delete(p.waiters, id)
	p.mu.Unlock()
}

// markClosed prevents any new requests from being registered.
func (p *rpcPending) markClosed() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
}

// failAll marks the connection closed with err and fails every in-flight waiter.
func (p *rpcPending) failAll(err error) {
	p.mu.Lock()
	p.closed = true
	if p.closeErr == nil {
		p.closeErr = err
	}
	waiters := p.waiters
	p.waiters = nil
	p.mu.Unlock()
	for _, ch := range waiters {
		ch <- rpcResult{connErr: err}
	}
}

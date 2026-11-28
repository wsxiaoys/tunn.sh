// census is an operator-only, read-only view of the tunn.sh Redis keyspace.
//
// Nothing client-facing is allowed to show fleet state, so this tool reads
// Redis directly and shows it on the operator's own machine. It is never
// deployed: not built into the image, not public, not referenced by the
// server. Every command it issues passes a read-only allowlist (guard.go).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"time"

	_ "embed" // for //go:embed index.html

	"github.com/redis/go-redis/v9"
)

// indexHTML is the one embedded page. It has no build step and makes no
// external request.
//
//go:embed index.html
var indexHTML []byte

// Default listen address; CENSUS_ADDR overrides it. Localhost only, so the
// dashboard is not reachable from the network by accident.
const defaultAddr = "127.0.0.1:8787"

func main() {
	raw := os.Getenv("CENSUS_REDIS_URL")
	if raw == "" {
		log.Fatal("census: CENSUS_REDIS_URL is required (the Redis URL is never printed)")
	}
	addr := os.Getenv("CENSUS_ADDR")
	if addr == "" {
		addr = defaultAddr
	}

	c, err := newGuardedClient(raw)
	if err != nil {
		log.Fatalf("census: %v", err)
	}
	defer c.Close()

	log.Printf("census: read-only, listening on http://%s (redis %s)", addr, maskRedisURL(raw))
	srv := &http.Server{
		Addr:              addr,
		Handler:           newMux(NewCensus(c), c),
		ReadHeaderTimeout: 5 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("census: %v", err)
	}
}

// newMux is the whole HTTP surface: the page, the snapshot, and the event tail.
func newMux(ce *Census, c *redis.Client) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(indexHTML)
	})
	mux.HandleFunc("/api/snapshot", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		snap, err := ce.Snapshot(ctx)
		if err != nil {
			http.Error(w, "snapshot: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(snap)
	})
	mux.HandleFunc("/api/events", eventsHandler(c))
	return mux
}

// eventsHandler streams room.changed events from store.RedisEvents as
// Server-Sent Events. The page keeps the last ~20 as a muted tail.
func eventsHandler(c *redis.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		// Subscribing to the one shared channel is the only pub/sub this tool
		// does; go-redis's pub/sub path carries only SUBSCRIBE/UNSUBSCRIBE/PING.
		ps := c.Subscribe(r.Context(), RedisEvents)
		defer ps.Close()

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(": census events\n\n"))
		fl.Flush()

		for {
			select {
			case <-r.Context().Done():
				return
			case msg, ok := <-ps.Channel():
				if !ok {
					return
				}
				if !isRoomChanged(msg.Payload) {
					continue
				}
				_, _ = fmt.Fprintf(w, "data: %s\n\n", msg.Payload)
				fl.Flush()
			}
		}
	}
}

// maskRedisURL is the only form of the Redis URL that may be logged: the
// scheme and host, never the userinfo (the password) or the path.
func maskRedisURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "<redis>"
	}
	return u.Scheme + "://" + u.Host
}

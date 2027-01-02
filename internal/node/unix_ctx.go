package node

import (
	"context"
	"encoding/json"
	"net/http"
)

type unixSocketCtxKey struct{}

// WithUnixSocketContext marks requests as originating from the local
// daemon.sock Unix socket or an authenticated SSH direct-streamlocal channel
// targeting daemon.sock.
func WithUnixSocketContext(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), unixSocketCtxKey{}, true)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// IsUnixSocketRequest reports whether ctx was tagged by WithUnixSocketContext.
func IsUnixSocketRequest(ctx context.Context) bool {
	v, _ := ctx.Value(unixSocketCtxKey{}).(bool)
	return v
}

func writeControlJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeControlJSONError(w http.ResponseWriter, code int, msg string) {
	writeControlJSON(w, code, map[string]string{"error": msg})
}

func writeControlMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeControlJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
}

func requireControlUnixSocket(w http.ResponseWriter, r *http.Request, scope string) bool {
	if !IsUnixSocketRequest(r.Context()) {
		writeControlJSONError(w, http.StatusForbidden, "forbidden: "+scope+" is only allowed over daemon.sock")
		return false
	}
	return true
}

func requireControlUnixMethod(w http.ResponseWriter, r *http.Request, method, scope string) bool {
	if r.Method != method {
		writeControlMethodNotAllowed(w, method)
		return false
	}
	return requireControlUnixSocket(w, r, scope)
}

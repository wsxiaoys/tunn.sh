package ext

import "fmt"

// Host-to-extension event types sent on POST /_events.
const (
	EventUplinkState    = "uplink_state"
	EventPresenceBudget = "presence_budget"
)

// Event is a fire-and-forget JSON notification sent by the host to an extension
// on POST /_events.
type Event struct {
	Type            string `json:"type"`
	Connected       bool   `json:"connected,omitempty"`
	Room            string `json:"room,omitempty"`
	Node            string `json:"node,omitempty"`
	Key             string `json:"key,omitempty"`
	MaxPayloadBytes int    `json:"max_payload_bytes,omitempty"`
}

// PresenceUpdateRequest is the JSON body for PUT /v1/presence/{key}.
type PresenceUpdateRequest struct {
	Ext                    string           `json:"ext"`
	PayloadB64             string           `json:"payload_b64"`
	OnDisconnectPayloadB64 string           `json:"on_disconnect_payload_b64,omitempty"`
	Counters               map[string]uint8 `json:"counters,omitempty"`
}

// PushRequest is the JSON body for POST /v1/push.
type PushRequest struct {
	ID         string `json:"id"`
	RoomID     string `json:"room_id"`
	PayloadB64 string `json:"payload_b64"`
}

// PushResponse is the JSON response from POST /v1/push.
type PushResponse struct {
	Recipients int `json:"recipients"`
}

// BudgetError is returned when PUT /v1/presence/{key} or POST /v1/push responds
// with 413 Payload Too Large, reporting the maximum plaintext payload budget
// that fits within the encrypted wire envelope.
type BudgetError struct {
	MaxPayloadBytes int
	Message         string
}

func (e *BudgetError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s (max_payload_bytes=%d)", e.Message, e.MaxPayloadBytes)
	}
	return fmt.Sprintf("payload too large (max_payload_bytes=%d)", e.MaxPayloadBytes)
}

// StatusError is returned for non-2xx HTTP responses from daemon uplink endpoints.
type StatusError struct {
	StatusCode int
	Message    string
	Code       string
}

func (e *StatusError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("http %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("http %d", e.StatusCode)
}

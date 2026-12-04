package stream

import "errors"

// CloseCode is the SSE close vocabulary (ADR-0008). Codes are deliberately
// in the private-use range so they can never be confused with an HTTP status:
// the transport stays HTTP+JSON, the close reason travels in a `control`
// frame so a `curl` client can read it as plain text.
type CloseCode int

const (
	// CodeTokenRevoked: the bearer token behind the stream was revoked.
	// The client must re-onboard; reconnecting with the same token is futile.
	CodeTokenRevoked CloseCode = 4401
	// CodePeerSuspended: the peer exists but an operator suspended it.
	CodePeerSuspended CloseCode = 4403
	// CodeWriteTimeout: one frame could not be written within
	// stream_write_timeout_secs; the connection is presumed dead.
	CodeWriteTimeout CloseCode = 4408
	// CodeSuperseded: a newer exclusive connection took over this peer's
	// stream generation. The old connection must stop reading.
	CodeSuperseded CloseCode = 4409
	// CodeProtocolOutdated: the peer's protocol_version is below min_client.
	CodeProtocolOutdated CloseCode = 4426
	// CodeSlowConsumer: the subscriber's control buffer overflowed; it is
	// too slow to keep up and should reconnect with a cursor.
	CodeSlowConsumer CloseCode = 4429
	// CodeDraining: the server is shutting down gracefully.
	CodeDraining CloseCode = 4503
)

// ConnState is the lifecycle of one held stream. It is advisory (the handler
// is the only writer) but lets Drain/fencing classify what it just did.
type ConnState string

const (
	StateActive    ConnState = "active"
	StateDrainOnly ConnState = "drain_only"
	StateFenced    ConnState = "fenced"
	StateClosed    ConnState = "closed"
)

// ControlEvent is the payload of an SSE `event: control` frame. It is the
// only server→client frame that is not a message: it carries wake-ups
// (nudge), generation fencing (close/superseded) and drain instructions.
type ControlEvent struct {
	Type       string    `json:"type"` // close|nudge|sync
	Code       CloseCode `json:"code,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	Generation int64     `json:"generation,omitempty"`
	RetryMs    int       `json:"retry_ms,omitempty"`
	NudgeKind  string    `json:"nudge_kind,omitempty"`
}

// SubscribeOptions selects the delivery contract of one stream.
type SubscribeOptions struct {
	// Exclusive makes this connection the only live stream for the peer:
	// every older generation is fenced with CodeSuperseded. This is how a
	// restarted relay-tail takes over without two receivers double-waking.
	Exclusive bool
	// ConnID is an optional client-supplied identity, echoed in logs and
	// the close frame. Empty gets a server-generated id.
	ConnID string
}

// HubStats is the operator-facing snapshot served by GET /admin/health.
type HubStats struct {
	ConnectedPeers     int   `json:"connected_peers"`
	ActiveStreams      int   `json:"active_streams"`
	FencedTotal        int64 `json:"fenced_total"`
	WriteTimeoutsTotal int64 `json:"write_timeouts_total"`
	Draining           bool  `json:"draining"`
}

// ErrDraining is returned by Subscribe when the server is shutting down.
var ErrDraining = errors.New("server draining")

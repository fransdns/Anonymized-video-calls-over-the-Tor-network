// Package protocol defines the complete JSON messaging contract between
// the Desktop Client and the Signaling Server over WebSocket.
//
// All messages follow the envelope pattern:
//
//	{ "type": "MESSAGE_TYPE", "payload": { ... } }
package protocol

import "encoding/json"

// ─── Message Types ───────────────────────────────────────────────────────────

const (
	// Client → Server
	TypeAuthRequest  = "AUTH_REQUEST"
	TypeCallRequest  = "CALL_REQUEST"
	TypeCallAccepted = "CALL_ACCEPTED"
	TypeCallRejected = "CALL_REJECTED"
	TypeCallEnded    = "CALL_ENDED"
	TypeHeartbeat    = "HEARTBEAT"

	// Server → Client
	TypeAuthOK       = "AUTH_OK"
	TypeAuthFail     = "AUTH_FAIL"
	TypeIncomingCall = "INCOMING_CALL"
	TypeRoomAssigned = "ROOM_ASSIGNED"
	TypeCallBusy     = "CALL_BUSY"
	TypeUserOffline  = "USER_OFFLINE"
	TypeCallCanceled = "CALL_CANCELED"
	TypeError        = "ERROR"
	TypeHeartbeatAck = "HEARTBEAT_ACK"
)

// ─── Envelope ────────────────────────────────────────────────────────────────

// Message is the top-level envelope for every WebSocket message.
type Message struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// Encode serializes a message + payload into the wire format.
func Encode(msgType string, payload any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return json.Marshal(Message{Type: msgType, Payload: raw})
}

// ─── Client → Server Payloads ────────────────────────────────────────────────

// AuthRequestPayload is sent by the client immediately after connection.
// The captcha_token is validated server-side; on success the server maps
// user_id to this WebSocket connection for presence tracking.
type AuthRequestPayload struct {
	// UserID is a client-generated ephemeral identifier (e.g., a hash of a
	// public key). The server never stores PII.
	UserID string `json:"user_id"`
	// CaptchaToken is the token obtained from the /api/captcha/verify endpoint.
	CaptchaToken string `json:"captcha_token"`
}

// CallRequestPayload is sent to initiate an outgoing call.
type CallRequestPayload struct {
	// CallID is a client-generated UUID for this call session.
	CallID string `json:"call_id"`
	// TargetUserID is the recipient's ephemeral user ID.
	TargetUserID string `json:"target_user_id"`
	// CallType indicates the media type ("voice" or "video").
	CallType string `json:"call_type"`
}

// CallAcceptedPayload is sent by the callee to accept an incoming call.
type CallAcceptedPayload struct {
	CallID string `json:"call_id"`
}

// CallRejectedPayload is sent by the callee to reject an incoming call.
type CallRejectedPayload struct {
	CallID string `json:"call_id"`
	// Reason is an optional human-readable code ("busy", "declined", etc.)
	Reason string `json:"reason,omitempty"`
}

// CallEndedPayload notifies the server that a participant is hanging up.
type CallEndedPayload struct {
	CallID string `json:"call_id"`
}

// HeartbeatPayload keeps the WebSocket alive and tracks latency.
type HeartbeatPayload struct {
	// Timestamp is Unix milliseconds from the client for RTT calculation.
	Timestamp int64 `json:"ts"`
}

// ─── Server → Client Payloads ────────────────────────────────────────────────

// AuthOKPayload confirms successful authentication.
type AuthOKPayload struct {
	UserID    string `json:"user_id"`
	ServerTS  int64  `json:"server_ts"`
}

// AuthFailPayload is sent when authentication is rejected.
type AuthFailPayload struct {
	Reason string `json:"reason"`
}

// IncomingCallPayload notifies the callee of an incoming call.
type IncomingCallPayload struct {
	CallID       string `json:"call_id"`
	CallerUserID string `json:"caller_user_id"`
	CallType     string `json:"call_type"`
}

// RoomAssignedPayload is sent to BOTH caller and callee after the call is
// accepted. It contains the ephemeral .onion address of the TCP Relay
// container. The clients connect directly to this address; the server
// never sees the media stream.
type RoomAssignedPayload struct {
	CallID string `json:"call_id"`
	// OnionAddress is the full .onion address (v3) of the relay container.
	// Example: "xyz123...abc.onion"
	OnionAddress string `json:"onion_address"`
	// Port is the TCP port the relay is listening on.
	Port int `json:"port"`
	// Role indicates whether this client is "initiator" or "responder".
	// The TCP relay uses this to pair the two connections correctly.
	Role string `json:"role"`
	// Token is a short-lived, single-use token the client presents to
	// the relay to prove it was authorized by the signaling server.
	// (Zero-knowledge: the relay only checks format, not content.)
	Token string `json:"token"`
}

// UserOfflinePayload is sent when the target user is not connected.
type UserOfflinePayload struct {
	TargetUserID string `json:"target_user_id"`
	CallID       string `json:"call_id"`
}

// CallBusyPayload is sent when the target user is already in a call.
type CallBusyPayload struct {
	TargetUserID string `json:"target_user_id"`
	CallID       string `json:"call_id"`
}

// CallCanceledPayload is sent to the callee if the caller hangs up before
// the call is accepted.
type CallCanceledPayload struct {
	CallID string `json:"call_id"`
}

// ErrorPayload is a generic error envelope.
type ErrorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// HeartbeatAckPayload echoes the client timestamp for RTT measurement.
type HeartbeatAckPayload struct {
	ClientTS int64 `json:"client_ts"`
	ServerTS int64 `json:"server_ts"`
}

package signaling

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"tor-zoom/manager/internal/auth"
	"tor-zoom/manager/internal/presence"
	rdb "tor-zoom/manager/internal/redis"
	"tor-zoom/manager/internal/room"
	"tor-zoom/manager/protocol"
)

// ─── Upgrader ────────────────────────────────────────────────────────────────

var upgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	// Over Tor all connections appear from 127.0.0.1; skip origin check.
	CheckOrigin: func(r *http.Request) bool { return true },
	// Conservative timeouts to limit resource exhaustion by slow clients.
	HandshakeTimeout: 10 * time.Second,
}

// ─── Handler ─────────────────────────────────────────────────────────────────

// Handler orchestrates WebSocket connections, presence, and call signaling.
type Handler struct {
	auth     *auth.Service
	presence *presence.Registry
	redis    *rdb.Client
	rooms    *room.Orchestrator
	log      *slog.Logger
}

// New creates a new signaling handler.
func New(
	authSvc *auth.Service,
	presenceReg *presence.Registry,
	redis *rdb.Client,
	rooms *room.Orchestrator,
	log *slog.Logger,
) *Handler {
	return &Handler{
		auth:     authSvc,
		presence: presenceReg,
		redis:    redis,
		rooms:    rooms,
		log:      log,
	}
}

// ServeHTTP upgrades HTTP to WebSocket and spawns a session.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.log.Warn("websocket upgrade failed", "err", err)
		return
	}
	// Derive circuit ID from the X-Tor-Circuit header (set by our Nginx config)
	// or fall back to remote addr for rate limiting.
	circuitID := r.Header.Get("X-Tor-Circuit")
	if circuitID == "" {
		circuitID = r.RemoteAddr
	}

	sess := newSession(conn, h, circuitID)
	sess.run()
}

// ─── Session ─────────────────────────────────────────────────────────────────

// Session represents one authenticated WebSocket connection.
type Session struct {
	conn      *websocket.Conn
	handler   *Handler
	userID    string
	circuitID string
	authed    bool

	writeMu sync.Mutex // protects concurrent writes to the WebSocket
	ctx     context.Context
	cancel  context.CancelFunc
}

func newSession(conn *websocket.Conn, h *Handler, circuitID string) *Session {
	ctx, cancel := context.WithCancel(context.Background())
	return &Session{
		conn:      conn,
		handler:   h,
		circuitID: circuitID,
		ctx:       ctx,
		cancel:    cancel,
	}
}

// UserID satisfies the presence.Connection interface.
func (s *Session) UserID() string { return s.userID }

// run is the main read loop for the session. It runs in the goroutine that
// accepted the connection. All writes happen via SendMessage which is
// goroutine-safe.
func (s *Session) run() {
	defer func() {
		s.cancel()
		s.conn.Close()
		if s.authed {
			ctx := context.Background()
			s.handler.presence.Deregister(ctx, s.userID)
			s.handler.log.Info("client disconnected", "user_id", s.userID)
		}
	}()

	// Set conservative read deadlines; client must heartbeat within 45s.
	s.conn.SetReadDeadline(time.Now().Add(45 * time.Second))
	s.conn.SetPongHandler(func(string) error {
		s.conn.SetReadDeadline(time.Now().Add(45 * time.Second))
		return nil
	})

	// Start a goroutine that pings the client every 15 seconds.
	go s.pingLoop()

	for {
		_, rawMsg, err := s.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err,
				websocket.CloseGoingAway, websocket.CloseNormalClosure) {
				s.handler.log.Warn("ws read error", "err", err, "user_id", s.userID)
			}
			return
		}
		s.conn.SetReadDeadline(time.Now().Add(45 * time.Second))

		if err := s.dispatch(rawMsg); err != nil {
			s.handler.log.Warn("dispatch error", "err", err, "user_id", s.userID)
			_ = s.sendError("DISPATCH_ERROR", err.Error())
		}
	}
}

// pingLoop sends periodic WebSocket pings to detect dead connections.
func (s *Session) pingLoop() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.writeMu.Lock()
			err := s.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
			s.writeMu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

// ─── Message Dispatch ────────────────────────────────────────────────────────

// dispatch routes an incoming raw WebSocket message to the correct handler.
func (s *Session) dispatch(raw []byte) error {
	var env protocol.Message
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("invalid message format: %w", err)
	}

	// AUTH_REQUEST is the only message allowed before authentication.
	if !s.authed && env.Type != protocol.TypeAuthRequest {
		return fmt.Errorf("unauthenticated: must send AUTH_REQUEST first")
	}

	switch env.Type {
	case protocol.TypeAuthRequest:
		return s.handleAuthRequest(env.Payload)
	case protocol.TypeCallRequest:
		return s.handleCallRequest(env.Payload)
	case protocol.TypeCallAccepted:
		return s.handleCallAccepted(env.Payload)
	case protocol.TypeCallRejected:
		return s.handleCallRejected(env.Payload)
	case protocol.TypeCallEnded:
		return s.handleCallEnded(env.Payload)
	case protocol.TypeHeartbeat:
		return s.handleHeartbeat(env.Payload)
	default:
		return fmt.Errorf("unknown message type: %s", env.Type)
	}
}

// ─── AUTH_REQUEST ─────────────────────────────────────────────────────────────

func (s *Session) handleAuthRequest(raw json.RawMessage) error {
	// Rate limit by circuit ID.
	limited, err := s.handler.redis.RateLimitAuth(s.ctx, s.circuitID)
	if err != nil {
		return err
	}
	if limited {
		_ = s.SendMessage(protocol.TypeAuthFail, protocol.AuthFailPayload{Reason: "rate_limited"})
		return nil
	}

	var p protocol.AuthRequestPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return s.sendError("INVALID_PAYLOAD", "malformed AUTH_REQUEST")
	}
	if p.UserID == "" {
		return s.sendError("INVALID_PAYLOAD", "user_id is required")
	}

	// Validate captcha token.
	if err := s.handler.auth.ValidateCaptcha(s.ctx, p.CaptchaToken); err != nil {
		_ = s.SendMessage(protocol.TypeAuthFail, protocol.AuthFailPayload{Reason: "invalid_captcha"})
		return nil
	}

	s.userID = p.UserID
	s.authed = true

	// Register presence (local registry + Redis).
	if err := s.handler.presence.Register(s.ctx, s); err != nil {
		return fmt.Errorf("registering presence: %w", err)
	}

	// Start listening for pub/sub events (cross-instance delivery).
	go s.listenEvents()

	s.handler.log.Info("client authenticated", "user_id", s.userID)

	return s.SendMessage(protocol.TypeAuthOK, protocol.AuthOKPayload{
		UserID:   s.userID,
		ServerTS: time.Now().UnixMilli(),
	})
}

// ─── CALL_REQUEST ─────────────────────────────────────────────────────────────

func (s *Session) handleCallRequest(raw json.RawMessage) error {
	// Rate limit calls per user.
	limited, err := s.handler.redis.RateLimitCall(s.ctx, s.userID)
	if err != nil {
		return err
	}
	if limited {
		return s.sendError("RATE_LIMITED", "too many call requests")
	}

	var p protocol.CallRequestPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return s.sendError("INVALID_PAYLOAD", "malformed CALL_REQUEST")
	}
	if p.CallID == "" || p.TargetUserID == "" {
		return s.sendError("INVALID_PAYLOAD", "call_id and target_user_id are required")
	}

	// Check caller is not already in a call.
	if busyCall, _ := s.handler.redis.IsBusy(s.ctx, s.userID); busyCall != "" {
		return s.sendError("ALREADY_IN_CALL", "you are already in a call: "+busyCall)
	}

	// Check target is online.
	online, err := s.handler.presence.IsOnline(s.ctx, p.TargetUserID)
	if err != nil {
		return err
	}
	if !online {
		return s.SendMessage(protocol.TypeUserOffline, protocol.UserOfflinePayload{
			TargetUserID: p.TargetUserID,
			CallID:       p.CallID,
		})
	}

	// Check target is not busy.
	if busyCall, _ := s.handler.redis.IsBusy(s.ctx, p.TargetUserID); busyCall != "" {
		return s.SendMessage(protocol.TypeCallBusy, protocol.CallBusyPayload{
			TargetUserID: p.TargetUserID,
			CallID:       p.CallID,
		})
	}

	// Persist call in "ringing" state.
	if err := s.handler.redis.CreateCall(s.ctx, p.CallID, rdb.CallData{
		CallerID: s.userID,
		CalleeID: p.TargetUserID,
		CallType: p.CallType,
	}); err != nil {
		return fmt.Errorf("creating call record: %w", err)
	}

	// Mark caller busy.
	_ = s.handler.redis.SetBusy(s.ctx, s.userID, p.CallID)

	// Deliver INCOMING_CALL to the target (local or via pub/sub).
	incoming := protocol.IncomingCallPayload{
		CallID:       p.CallID,
		CallerUserID: s.userID,
		CallType:     p.CallType,
	}
	if target := s.handler.presence.GetLocal(p.TargetUserID); target != nil {
		_ = target.SendMessage(protocol.TypeIncomingCall, incoming)
	} else {
		incomingRaw, _ := json.Marshal(incoming)
		_ = s.handler.redis.PublishEvent(s.ctx, p.TargetUserID, rdb.EventMessage{
			Type:    protocol.TypeIncomingCall,
			Payload: incomingRaw,
		})
	}

	s.handler.log.Info("call ringing",
		"call_id", p.CallID,
		"caller", s.userID,
		"callee", p.TargetUserID,
	)
	return nil
}

// ─── CALL_ACCEPTED ────────────────────────────────────────────────────────────

func (s *Session) handleCallAccepted(raw json.RawMessage) error {
	var p protocol.CallAcceptedPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return s.sendError("INVALID_PAYLOAD", "malformed CALL_ACCEPTED")
	}

	// Fetch and validate the call record.
	call, err := s.handler.redis.GetCall(s.ctx, p.CallID)
	if err != nil {
		return s.sendError("CALL_NOT_FOUND", "call "+p.CallID+" not found")
	}
	if call.CalleeID != s.userID {
		return s.sendError("FORBIDDEN", "you are not the callee for this call")
	}
	if call.State != "ringing" {
		return s.sendError("INVALID_STATE", "call is not in ringing state")
	}

	// Mark callee busy.
	_ = s.handler.redis.SetBusy(s.ctx, s.userID, p.CallID)

	// Claim or spawn a TCP relay room.
	relayInfo, err := s.handler.rooms.AssignRoom(s.ctx, p.CallID)
	if err != nil {
		return fmt.Errorf("assigning room: %w", err)
	}

	// Update call record with room info.
	if err := s.handler.redis.UpdateCallRoom(s.ctx, p.CallID,
		relayInfo.ContainerID,
		relayInfo.OnionAddress,
		fmt.Sprintf("%d", relayInfo.Port),
	); err != nil {
		return fmt.Errorf("updating call room: %w", err)
	}

	s.handler.log.Info("room assigned",
		"call_id", p.CallID,
		"onion", relayInfo.OnionAddress,
		"port", relayInfo.Port,
	)

	// Send ROOM_ASSIGNED to BOTH parties.
	callerRoom := protocol.RoomAssignedPayload{
		CallID:       p.CallID,
		OnionAddress: relayInfo.OnionAddress,
		Port:         relayInfo.Port,
		Role:         "initiator",
		Token:        relayInfo.CallerToken,
	}
	calleeRoom := protocol.RoomAssignedPayload{
		CallID:       p.CallID,
		OnionAddress: relayInfo.OnionAddress,
		Port:         relayInfo.Port,
		Role:         "responder",
		Token:        relayInfo.CalleeToken,
	}

	// Send to callee (current connection).
	if err := s.SendMessage(protocol.TypeRoomAssigned, calleeRoom); err != nil {
		s.handler.log.Warn("failed to send room to callee", "err", err)
	}

	// Send to caller (local or pub/sub).
	if caller := s.handler.presence.GetLocal(call.CallerID); caller != nil {
		_ = caller.SendMessage(protocol.TypeRoomAssigned, callerRoom)
	} else {
		raw, _ := json.Marshal(callerRoom)
		_ = s.handler.redis.PublishEvent(s.ctx, call.CallerID, rdb.EventMessage{
			Type:    protocol.TypeRoomAssigned,
			Payload: raw,
		})
	}

	return nil
}

// ─── CALL_REJECTED ────────────────────────────────────────────────────────────

func (s *Session) handleCallRejected(raw json.RawMessage) error {
	var p protocol.CallRejectedPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return s.sendError("INVALID_PAYLOAD", "malformed CALL_REJECTED")
	}

	call, err := s.handler.redis.GetCall(s.ctx, p.CallID)
	if err != nil {
		return nil // already cleaned up; ignore
	}

	_ = s.handler.redis.ClearBusy(s.ctx, call.CallerID)
	_ = s.handler.redis.ClearBusy(s.ctx, call.CalleeID)
	_ = s.handler.redis.DeleteCall(s.ctx, p.CallID)

	// Notify caller.
	payload := protocol.CallCanceledPayload{CallID: p.CallID}
	if caller := s.handler.presence.GetLocal(call.CallerID); caller != nil {
		_ = caller.SendMessage(protocol.TypeCallCanceled, payload)
	}
	return nil
}

// ─── CALL_ENDED ───────────────────────────────────────────────────────────────

func (s *Session) handleCallEnded(raw json.RawMessage) error {
	var p protocol.CallEndedPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return s.sendError("INVALID_PAYLOAD", "malformed CALL_ENDED")
	}

	call, err := s.handler.redis.GetCall(s.ctx, p.CallID)
	if err != nil {
		return nil // already cleaned up
	}

	// Determine the other party.
	otherUserID := call.CallerID
	if s.userID == call.CallerID {
		otherUserID = call.CalleeID
	}

	// Clean up Redis state.
	_ = s.handler.redis.ClearBusy(s.ctx, call.CallerID)
	_ = s.handler.redis.ClearBusy(s.ctx, call.CalleeID)
	_ = s.handler.redis.UpdateCallState(s.ctx, p.CallID, "ended")

	// Tear down the relay container.
	if call.ContainerID != "" {
		go s.handler.rooms.ReleaseRoom(context.Background(), p.CallID, call.ContainerID)
	}

	// Notify the other party.
	ended := protocol.CallEndedPayload{CallID: p.CallID}
	if other := s.handler.presence.GetLocal(otherUserID); other != nil {
		_ = other.SendMessage(protocol.TypeCallEnded, ended)
	}

	s.handler.log.Info("call ended", "call_id", p.CallID)
	return nil
}

// ─── HEARTBEAT ────────────────────────────────────────────────────────────────

func (s *Session) handleHeartbeat(raw json.RawMessage) error {
	var p protocol.HeartbeatPayload
	_ = json.Unmarshal(raw, &p) // non-fatal if malformed
	_ = s.handler.presence.RefreshPresence(s.ctx, s.userID)
	return s.SendMessage(protocol.TypeHeartbeatAck, protocol.HeartbeatAckPayload{
		ClientTS: p.Timestamp,
		ServerTS: time.Now().UnixMilli(),
	})
}

// ─── Event Listener (Redis Pub/Sub) ──────────────────────────────────────────

// listenEvents subscribes to this user's Redis pub/sub channel and forwards
// events to the WebSocket. This enables cross-instance message delivery.
func (s *Session) listenEvents() {
	sub := s.handler.redis.SubscribeEvents(s.ctx, s.userID)
	defer sub.Close()

	ch := sub.Channel()
	for {
		select {
		case <-s.ctx.Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			var event rdb.EventMessage
			if err := json.Unmarshal([]byte(msg.Payload), &event); err != nil {
				continue
			}
			s.writeMu.Lock()
			_ = s.conn.WriteJSON(protocol.Message{
				Type:    event.Type,
				Payload: event.Payload,
			})
			s.writeMu.Unlock()
		}
	}
}

// ─── Helpers ─────────────────────────────────────────────────────────────────

// SendMessage serializes msgType+payload and writes it to the WebSocket.
// It is safe for concurrent use.
func (s *Session) SendMessage(msgType string, payload any) error {
	data, err := protocol.Encode(msgType, payload)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return s.conn.WriteMessage(websocket.TextMessage, data)
}

func (s *Session) sendError(code, message string) error {
	return s.SendMessage(protocol.TypeError, protocol.ErrorPayload{
		Code:    code,
		Message: message,
	})
}

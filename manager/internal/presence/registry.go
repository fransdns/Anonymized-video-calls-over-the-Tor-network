package presence

import (
	"context"
	"sync"

	rdb "tor-zoom/manager/internal/redis"
)

// ─── Registry ────────────────────────────────────────────────────────────────

// Registry maintains the in-process map of user_id → WebSocket connection.
// This provides O(1) local lookup before falling back to Redis pub/sub for
// cross-instance routing (horizontal scaling).
//
// Thread safety: all public methods are safe for concurrent use.
type Registry struct {
	mu    sync.RWMutex
	conns map[string]Connection // user_id → active WebSocket connection
	redis *rdb.Client
}

// Connection is an interface representing a live WebSocket session.
// The concrete type is *signaling.Session; the interface breaks the import cycle.
type Connection interface {
	SendMessage(msgType string, payload any) error
	UserID() string
}

// New creates a new presence registry.
func New(redis *rdb.Client) *Registry {
	return &Registry{
		conns: make(map[string]Connection),
		redis: redis,
	}
}

// ─── Registration ────────────────────────────────────────────────────────────

// Register adds a connection to the local registry and marks the user online
// in Redis.
func (r *Registry) Register(ctx context.Context, conn Connection) error {
	r.mu.Lock()
	r.conns[conn.UserID()] = conn
	r.mu.Unlock()
	return r.redis.SetOnline(ctx, conn.UserID())
}

// Deregister removes a connection from the local registry and marks the user
// offline in Redis.
func (r *Registry) Deregister(ctx context.Context, userID string) error {
	r.mu.Lock()
	delete(r.conns, userID)
	r.mu.Unlock()
	return r.redis.SetOffline(ctx, userID)
}

// RefreshPresence refreshes the Redis TTL for an online user.
// Called on each received HEARTBEAT message.
func (r *Registry) RefreshPresence(ctx context.Context, userID string) error {
	return r.redis.RefreshPresence(ctx, userID)
}

// ─── Lookup ──────────────────────────────────────────────────────────────────

// GetLocal returns the local WebSocket connection for a user, if present.
// Returns nil if the user is connected to another instance.
func (r *Registry) GetLocal(userID string) Connection {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.conns[userID]
}

// IsOnline checks whether a user is online (Redis-backed, cross-instance).
func (r *Registry) IsOnline(ctx context.Context, userID string) (bool, error) {
	return r.redis.IsOnline(ctx, userID)
}

// LocalCount returns the number of connections on this instance.
func (r *Registry) LocalCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.conns)
}

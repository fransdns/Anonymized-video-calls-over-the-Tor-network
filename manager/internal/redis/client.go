package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// ─── Key Helpers ─────────────────────────────────────────────────────────────

func keyPresence(userID string) string      { return "tz:presence:" + userID }
func keyCall(callID string) string          { return "tz:call:" + callID }
func keyBusy(userID string) string          { return "tz:busy:" + userID }
func keyCaptcha(token string) string        { return "tz:captcha:" + token }
func keyRateLimitAuth(circID string) string { return "tz:ratelimit:auth:" + circID }
func keyRateLimitCall(userID string) string { return "tz:ratelimit:call:" + userID }
func keyPoolAvailable() string              { return "tz:pool:available" }
func keyPoolInUse(containerID string) string { return "tz:pool:inuse:" + containerID }
func chanEvents(userID string) string       { return "tz:events:" + userID }

// ─── TTLs ────────────────────────────────────────────────────────────────────

const (
	TTLPresence    = 30 * time.Second
	TTLCall        = 1 * time.Hour
	TTLBusy        = 1 * time.Hour
	TTLCaptcha     = 5 * time.Minute
	TTLRateLimit   = 60 * time.Second
	TTLPoolInUse   = 1 * time.Hour
)

// ─── Client ──────────────────────────────────────────────────────────────────

// Client wraps the go-redis client with domain-specific operations.
type Client struct {
	rdb *redis.Client
}

// New creates a new Redis client.
func New(addr, password string, db int) *Client {
	rdb := redis.NewClient(&redis.Options{
		Addr:         addr,
		Password:     password,
		DB:           db,
		DialTimeout:  5 * time.Second,
		ReadTimeout:  3 * time.Second,
		WriteTimeout: 3 * time.Second,
		PoolSize:     50,
		MinIdleConns: 10,
	})
	return &Client{rdb: rdb}
}

// Ping verifies the connection to Redis.
func (c *Client) Ping(ctx context.Context) error {
	return c.rdb.Ping(ctx).Err()
}

// Close cleanly shuts down the Redis connection pool.
func (c *Client) Close() error {
	return c.rdb.Close()
}

// ─── Presence ────────────────────────────────────────────────────────────────

// SetOnline marks a user as online with a TTL.
func (c *Client) SetOnline(ctx context.Context, userID string) error {
	return c.rdb.Set(ctx, keyPresence(userID), "1", TTLPresence).Err()
}

// RefreshPresence resets the TTL for an online user (called on heartbeat).
func (c *Client) RefreshPresence(ctx context.Context, userID string) error {
	return c.rdb.Expire(ctx, keyPresence(userID), TTLPresence).Err()
}

// SetOffline removes a user's presence key immediately.
func (c *Client) SetOffline(ctx context.Context, userID string) error {
	return c.rdb.Del(ctx, keyPresence(userID)).Err()
}

// IsOnline returns true if the user has an active presence key.
func (c *Client) IsOnline(ctx context.Context, userID string) (bool, error) {
	result, err := c.rdb.Exists(ctx, keyPresence(userID)).Result()
	if err != nil {
		return false, err
	}
	return result > 0, nil
}

// ─── Call State ──────────────────────────────────────────────────────────────

// CallData holds the full state for an active or ringing call.
type CallData struct {
	CallerID     string `redis:"caller_id"`
	CalleeID     string `redis:"callee_id"`
	State        string `redis:"state"` // "ringing" | "active" | "ended"
	ContainerID  string `redis:"container_id"`
	OnionAddress string `redis:"onion_address"`
	RelayPort    string `redis:"relay_port"`
	CallType     string `redis:"call_type"`
	CreatedAt    string `redis:"created_at"`
}

// CreateCall creates a new call record in Redis.
func (c *Client) CreateCall(ctx context.Context, callID string, data CallData) error {
	key := keyCall(callID)
	pipe := c.rdb.Pipeline()
	pipe.HSet(ctx, key,
		"caller_id", data.CallerID,
		"callee_id", data.CalleeID,
		"state", "ringing",
		"container_id", "",
		"onion_address", "",
		"relay_port", "",
		"call_type", data.CallType,
		"created_at", fmt.Sprintf("%d", time.Now().Unix()),
	)
	pipe.Expire(ctx, key, TTLCall)
	_, err := pipe.Exec(ctx)
	return err
}

// GetCall retrieves a call's full data.
func (c *Client) GetCall(ctx context.Context, callID string) (*CallData, error) {
	var data CallData
	err := c.rdb.HGetAll(ctx, keyCall(callID)).Scan(&data)
	if err != nil {
		return nil, err
	}
	if data.CallerID == "" {
		return nil, fmt.Errorf("call %s not found", callID)
	}
	return &data, nil
}

// UpdateCallState updates specific fields of a call (e.g., after room assignment).
func (c *Client) UpdateCallRoom(ctx context.Context, callID, containerID, onionAddr, port string) error {
	return c.rdb.HSet(ctx, keyCall(callID),
		"state", "active",
		"container_id", containerID,
		"onion_address", onionAddr,
		"relay_port", port,
	).Err()
}

// UpdateCallState updates only the state field.
func (c *Client) UpdateCallState(ctx context.Context, callID, state string) error {
	return c.rdb.HSet(ctx, keyCall(callID), "state", state).Err()
}

// DeleteCall removes a call record.
func (c *Client) DeleteCall(ctx context.Context, callID string) error {
	return c.rdb.Del(ctx, keyCall(callID)).Err()
}

// ─── Busy Flag ───────────────────────────────────────────────────────────────

// SetBusy marks a user as busy with the given call ID.
func (c *Client) SetBusy(ctx context.Context, userID, callID string) error {
	return c.rdb.Set(ctx, keyBusy(userID), callID, TTLBusy).Err()
}

// ClearBusy removes the busy flag for a user.
func (c *Client) ClearBusy(ctx context.Context, userID string) error {
	return c.rdb.Del(ctx, keyBusy(userID)).Err()
}

// IsBusy returns the call ID the user is busy with, or "" if not busy.
func (c *Client) IsBusy(ctx context.Context, userID string) (string, error) {
	result, err := c.rdb.Get(ctx, keyBusy(userID)).Result()
	if err == redis.Nil {
		return "", nil
	}
	return result, err
}

// ─── Captcha ─────────────────────────────────────────────────────────────────

// StoreCaptchaToken stores a one-time captcha token.
func (c *Client) StoreCaptchaToken(ctx context.Context, token string) error {
	return c.rdb.Set(ctx, keyCaptcha(token), "valid", TTLCaptcha).Err()
}

// ValidateAndConsumeCaptcha atomically checks and deletes a captcha token.
// Returns true if the token was valid and consumed.
func (c *Client) ValidateAndConsumeCaptcha(ctx context.Context, token string) (bool, error) {
	result, err := c.rdb.GetDel(ctx, keyCaptcha(token)).Result()
	if err == redis.Nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return result == "valid", nil
}

// ─── Rate Limiting ───────────────────────────────────────────────────────────

// CheckRateLimit increments a counter and returns (count, isLimited, error).
// maxRequests is the threshold above which isLimited=true.
func (c *Client) CheckRateLimit(ctx context.Context, key string, maxRequests int64) (int64, bool, error) {
	pipe := c.rdb.Pipeline()
	incr := pipe.Incr(ctx, key)
	pipe.Expire(ctx, key, TTLRateLimit) // no-op if key already has TTL
	_, err := pipe.Exec(ctx)
	if err != nil {
		return 0, false, err
	}
	count := incr.Val()
	return count, count > maxRequests, nil
}

// RateLimitAuth checks auth rate limit for a circuit/IP identifier.
func (c *Client) RateLimitAuth(ctx context.Context, circuitID string) (bool, error) {
	_, limited, err := c.CheckRateLimit(ctx, keyRateLimitAuth(circuitID), 10)
	return limited, err
}

// RateLimitCall checks call request rate limit for a user.
func (c *Client) RateLimitCall(ctx context.Context, userID string) (bool, error) {
	_, limited, err := c.CheckRateLimit(ctx, keyRateLimitCall(userID), 20)
	return limited, err
}

// ─── Container Pool ──────────────────────────────────────────────────────────

// PoolEntry represents a pre-warmed TCP relay container.
type PoolEntry struct {
	ContainerID  string `json:"container_id"`
	OnionAddress string `json:"onion_address"`
	Port         int    `json:"port"`
}

// PushToPool adds a container to the available pool (called by the orchestrator).
func (c *Client) PushToPool(ctx context.Context, entry PoolEntry) error {
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	return c.rdb.RPush(ctx, keyPoolAvailable(), data).Err()
}

// ClaimFromPool atomically removes and returns one container from the pool.
// Returns nil, nil if the pool is empty.
func (c *Client) ClaimFromPool(ctx context.Context) (*PoolEntry, error) {
	result, err := c.rdb.LPop(ctx, keyPoolAvailable()).Result()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entry PoolEntry
	if err := json.Unmarshal([]byte(result), &entry); err != nil {
		return nil, err
	}
	return &entry, nil
}

// PoolSize returns the number of available containers in the pool.
func (c *Client) PoolSize(ctx context.Context) (int64, error) {
	return c.rdb.LLen(ctx, keyPoolAvailable()).Result()
}

// MarkPoolInUse records which call_id is using a container.
func (c *Client) MarkPoolInUse(ctx context.Context, containerID, callID string) error {
	return c.rdb.Set(ctx, keyPoolInUse(containerID), callID, TTLPoolInUse).Err()
}

// ClearPoolInUse removes the in-use record for a container.
func (c *Client) ClearPoolInUse(ctx context.Context, containerID string) error {
	return c.rdb.Del(ctx, keyPoolInUse(containerID)).Err()
}

// ─── Pub/Sub (Horizontal Scaling) ────────────────────────────────────────────

// EventMessage is the structure published to a user's event channel.
type EventMessage struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// PublishEvent sends an event to a user's pub/sub channel.
// Used when the target user is connected to a different manager instance.
func (c *Client) PublishEvent(ctx context.Context, userID string, msg EventMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return c.rdb.Publish(ctx, chanEvents(userID), data).Err()
}

// SubscribeEvents returns a pub/sub subscription for a user's event channel.
func (c *Client) SubscribeEvents(ctx context.Context, userID string) *redis.PubSub {
	return c.rdb.Subscribe(ctx, chanEvents(userID))
}

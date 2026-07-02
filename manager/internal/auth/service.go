package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	rdb "tor-zoom/manager/internal/redis"
)

// ─── Config ──────────────────────────────────────────────────────────────────

// Config holds auth configuration loaded from environment variables.
type Config struct {
	JWTSecret      []byte
	JWTExpiry      time.Duration
	CaptchaEnabled bool // set false in development
}

// ─── Claims ──────────────────────────────────────────────────────────────────

// Claims is the JWT payload embedded in every authenticated session token.
// It intentionally contains no PII — only the ephemeral user_id.
type Claims struct {
	jwt.RegisteredClaims
	UserID string `json:"uid"`
}

// ─── Service ─────────────────────────────────────────────────────────────────

// Service handles captcha issuance, token validation and JWT operations.
type Service struct {
	cfg    Config
	redis  *rdb.Client
}

// New creates a new auth service.
func New(cfg Config, redis *rdb.Client) *Service {
	return &Service{cfg: cfg, redis: redis}
}

// ─── Captcha ─────────────────────────────────────────────────────────────────

// IssueCaptchaToken generates and stores a one-time captcha token.
// In production, integrate a real PoW or image CAPTCHA here.
// For development the token is returned directly (the client submits it back).
func (s *Service) IssueCaptchaToken(ctx context.Context) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating captcha token: %w", err)
	}
	token := "cap_" + hex.EncodeToString(b)
	if err := s.redis.StoreCaptchaToken(ctx, token); err != nil {
		return "", fmt.Errorf("storing captcha token: %w", err)
	}
	return token, nil
}

// ValidateCaptcha consumes a one-time captcha token.
// Returns ErrInvalidCaptcha if the token is invalid or expired.
func (s *Service) ValidateCaptcha(ctx context.Context, token string) error {
	if !s.cfg.CaptchaEnabled {
		// Development mode: any non-empty token passes.
		if token == "" {
			return ErrInvalidCaptcha
		}
		return nil
	}
	valid, err := s.redis.ValidateAndConsumeCaptcha(ctx, token)
	if err != nil {
		return fmt.Errorf("validating captcha: %w", err)
	}
	if !valid {
		return ErrInvalidCaptcha
	}
	return nil
}

// ─── JWT ─────────────────────────────────────────────────────────────────────

// IssueSessionToken creates a signed JWT for the given user.
// The token is used in the AUTH_REQUEST WebSocket message.
func (s *Service) IssueSessionToken(userID string) (string, error) {
	now := time.Now()
	claims := Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(s.cfg.JWTExpiry)),
			NotBefore: jwt.NewNumericDate(now),
		},
		UserID: userID,
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString(s.cfg.JWTSecret)
}

// ValidateSessionToken parses and validates a JWT, returning the embedded Claims.
func (s *Service) ValidateSessionToken(tokenStr string) (*Claims, error) {
	token, err := jwt.ParseWithClaims(tokenStr, &Claims{}, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return s.cfg.JWTSecret, nil
	})
	if err != nil {
		return nil, ErrInvalidToken
	}
	claims, ok := token.Claims.(*Claims)
	if !ok || !token.Valid {
		return nil, ErrInvalidToken
	}
	return claims, nil
}

// ─── Errors ──────────────────────────────────────────────────────────────────

var (
	ErrInvalidCaptcha = fmt.Errorf("invalid or expired captcha token")
	ErrInvalidToken   = fmt.Errorf("invalid or expired session token")
)

// TorZoom Manager — Signaling Server Entry Point
//
// Wires together all components: Redis client, auth service, presence registry,
// Docker orchestrator, WebSocket signaling handler, and HTTP server.
//
// Configuration is purely via environment variables (12-factor app).
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"tor-zoom/manager/internal/auth"
	"tor-zoom/manager/internal/presence"
	rdb "tor-zoom/manager/internal/redis"
	"tor-zoom/manager/internal/room"
	"tor-zoom/manager/internal/signaling"
)

// ─── Config ──────────────────────────────────────────────────────────────────

type appConfig struct {
	// Server
	ListenAddr string // e.g., ":8080"

	// Redis
	RedisAddr     string
	RedisPassword string
	RedisDB       int

	// Auth
	JWTSecret      string
	CaptchaEnabled bool

	// Room Orchestrator
	RelayImage          string
	RelayDockerfilePath string
	PoolMinSize         int
	OnionAddressPool    []string
	PortRangeStart      int
	PortRangeEnd        int
}

func loadConfig() appConfig {
	return appConfig{
		ListenAddr:          getEnv("LISTEN_ADDR", ":8080"),
		RedisAddr:           getEnv("REDIS_ADDR", "redis:6379"),
		RedisPassword:       getEnv("REDIS_PASSWORD", ""),
		RedisDB:             0,
		JWTSecret:           mustEnv("JWT_SECRET"),
		CaptchaEnabled:      getEnv("CAPTCHA_ENABLED", "true") == "true",
		RelayImage:          getEnv("RELAY_IMAGE", "tor-zoom/tcp-relay:latest"),
		RelayDockerfilePath: getEnv("RELAY_DOCKERFILE_PATH", "/app/tcp-relay"),
		PoolMinSize:         3,
		OnionAddressPool:    parseOnionAddressPool(getEnv("ONION_ADDRESS_POOL", "")),
		PortRangeStart:      19001,
		PortRangeEnd:        19100,
	}
}

// parseOnionAddressPool parses a comma-separated list of .onion addresses,
// ordered to match PortRangeStart..PortRangeEnd (first address maps to
// PortRangeStart, second to PortRangeStart+1, and so on).
func parseOnionAddressPool(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	pool := make([]string, 0, len(parts))
	for _, p := range parts {
		if addr := strings.TrimSpace(p); addr != "" {
			pool = append(pool, addr)
		}
	}
	return pool
}

// ─── Main ────────────────────────────────────────────────────────────────────

func main() {
	// ── Logger ──
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(log)

	cfg := loadConfig()

	// ── Context with shutdown signal ──
	ctx, stop := signal.NotifyContext(context.Background(),
		syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// ── Redis ──
	redisClient := rdb.New(cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB)
	if err := redisClient.Ping(ctx); err != nil {
		log.Error("cannot connect to Redis", "addr", cfg.RedisAddr, "err", err)
		os.Exit(1)
	}
	log.Info("connected to Redis", "addr", cfg.RedisAddr)
	defer redisClient.Close()

	// ── Auth Service ──
	authSvc := auth.New(auth.Config{
		JWTSecret:      []byte(cfg.JWTSecret),
		JWTExpiry:      24 * time.Hour,
		CaptchaEnabled: cfg.CaptchaEnabled,
	}, redisClient)

	// ── Presence Registry ──
	presenceReg := presence.New(redisClient)

	// ── Room Orchestrator ──
	roomCfg := room.DefaultConfig()
	roomCfg.RelayImage = cfg.RelayImage
	roomCfg.RelayDockerfilePath = cfg.RelayDockerfilePath
	roomCfg.PoolMinSize = cfg.PoolMinSize
	roomCfg.PortRangeStart = cfg.PortRangeStart
	roomCfg.PortRangeEnd = cfg.PortRangeEnd
	roomCfg.OnionAddressPool = cfg.OnionAddressPool

	orchestrator, err := room.New(roomCfg, redisClient, log)
	if err != nil {
		log.Error("creating room orchestrator", "err", err)
		os.Exit(1)
	}
	if err := orchestrator.Start(ctx); err != nil {
		log.Error("starting room orchestrator", "err", err)
		os.Exit(1)
	}

	// ── Signaling Handler ──
	sigHandler := signaling.New(authSvc, presenceReg, redisClient, orchestrator, log)

	// ── HTTP Mux ──
	mux := http.NewServeMux()

	// WebSocket endpoint — the main signaling channel.
	mux.Handle("/ws", sigHandler)

	// REST: captcha challenge endpoint.
	mux.HandleFunc("/api/captcha/challenge", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		token, err := authSvc.IssueCaptchaToken(r.Context())
		if err != nil {
			log.Error("issuing captcha token", "err", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"captcha_token":%q}`, token)
	})

	// Health check — used by Nginx upstream health checks.
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if err := redisClient.Ping(r.Context()); err != nil {
			http.Error(w, "redis unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"status":"ok","connections":%d}`, presenceReg.LocalCount())
	})

	// ── HTTP Server ──
	srv := &http.Server{
		Addr:         cfg.ListenAddr,
		Handler:      mux,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	// Start serving in a goroutine.
	go func() {
		log.Info("manager listening", "addr", cfg.ListenAddr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("http server error", "err", err)
			os.Exit(1)
		}
	}()

	// ── Graceful Shutdown ──
	<-ctx.Done()
	log.Info("shutting down manager")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Warn("server shutdown error", "err", err)
	}
	orchestrator.Cleanup(shutdownCtx)
	log.Info("manager stopped")
}

// ─── Helpers ─────────────────────────────────────────────────────────────────

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func mustEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		fmt.Fprintf(os.Stderr, "fatal: required environment variable %q is not set\n", key)
		os.Exit(1)
	}
	return v
}

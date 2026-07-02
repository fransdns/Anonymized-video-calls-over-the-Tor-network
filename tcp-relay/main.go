// TorZoom TCP Relay — Zero-Knowledge Media Bridge
//
// This is the complete source for the TCP relay container.
// Its ONLY function is to accept exactly 2 TCP connections and pipe
// bytes bidirectionally between them. It never inspects, buffers, or
// logs the content of the stream — pure byte shuffling.
//
// Lifecycle:
//  1. Start: listen on $RELAY_PORT
//  2. Accept connection 1 (caller) — validate token format only
//  3. Accept connection 2 (callee) — validate token format only
//  4. Spawn two goroutines: A→B and B→A using io.Copy
//  5. When either connection closes, close both and exit(0)
//
// The process is designed to be single-use. The container orchestrator
// starts a new container for each call and destroys it when done.
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ─── Configuration ────────────────────────────────────────────────────────────

type config struct {
	port           string        // TCP listen port, from $RELAY_PORT
	acceptTimeout  time.Duration // max time to wait for both peers to connect
	maxSessionTime time.Duration // hard limit on call duration
	tokenPrefix    string        // expected token prefix for basic validation
}

func loadConfig() config {
	port := os.Getenv("RELAY_PORT")
	if port == "" {
		port = "9001"
	}
	// 60s is enough for direct/local connections, but too tight for real
	// Tor: both peers need to independently build a circuit to this
	// hidden service (routinely tens of seconds, more under network
	// stress), on top of whatever time the container already spent
	// pre-warmed in the pool before being claimed. 180s gives realistic
	// Tor connections room without leaving abandoned containers running
	// indefinitely. Configurable via RELAY_ACCEPT_TIMEOUT_SECONDS for
	// deployments that need to tune it further.
	acceptTimeout := 180 * time.Second
	if v := os.Getenv("RELAY_ACCEPT_TIMEOUT_SECONDS"); v != "" {
		if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
			acceptTimeout = time.Duration(secs) * time.Second
		}
	}
	return config{
		port:           port,
		acceptTimeout:  acceptTimeout,
		maxSessionTime: 4 * time.Hour, // hard cap per session
		tokenPrefix:    "tzr_",        // tokens must start with this prefix
	}
}

// ─── Main ────────────────────────────────────────────────────────────────────

func main() {
	cfg := loadConfig()
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	log.Printf("[relay] starting on port %s", cfg.port)

	ln, err := net.Listen("tcp", ":"+cfg.port)
	if err != nil {
		log.Fatalf("[relay] listen error: %v", err)
	}
	defer ln.Close()

	// Handle OS signals for graceful shutdown.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	// Context used to cancel the accept loop on shutdown.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		<-sigCh
		log.Println("[relay] received shutdown signal")
		cancel()
		ln.Close()
	}()

	if err := runRelay(ctx, ln, cfg); err != nil {
		log.Printf("[relay] session ended: %v", err)
	}
	log.Println("[relay] exiting")
}

// ─── Relay Logic ─────────────────────────────────────────────────────────────

// runRelay accepts exactly 2 connections and bridges them, then returns.
func runRelay(ctx context.Context, ln net.Listener, cfg config) error {
	dl, hasDeadline := ln.(interface{ SetDeadline(time.Time) error })

	// ── Accept peer A ──
	// Each peer gets its own full acceptTimeout window, not a single budget
	// shared between both. Over Tor, the two peers independently build a
	// circuit to this same hidden service; if the deadline weren't reset
	// after peer A connects, a slow (but still legitimate) circuit for
	// peer B could arrive after the shared deadline already expired,
	// causing the relay to tear down BOTH connections even though peer A
	// was already connected and waiting.
	if hasDeadline {
		_ = dl.SetDeadline(time.Now().Add(cfg.acceptTimeout))
	}
	connA, err := acceptWithToken(ln, cfg.tokenPrefix)
	if err != nil {
		return fmt.Errorf("accepting peer A: %w", err)
	}
	defer connA.Close()
	log.Printf("[relay] peer A connected from %s", sanitizeAddr(connA.RemoteAddr().String()))

	// ── Accept peer B ──
	if hasDeadline {
		_ = dl.SetDeadline(time.Now().Add(cfg.acceptTimeout))
	}
	connB, err := acceptWithToken(ln, cfg.tokenPrefix)
	if err != nil {
		return fmt.Errorf("accepting peer B: %w", err)
	}
	defer connB.Close()
	log.Printf("[relay] peer B connected — bridging")

	// ── Bridge ──
	return bridge(ctx, connA, connB, cfg.maxSessionTime)
}

// acceptWithToken accepts one connection and reads the auth token line.
// The token is validated only for format (prefix check), NOT content.
// This is intentional: zero-knowledge means we cannot verify content.
func acceptWithToken(ln net.Listener, tokenPrefix string) (net.Conn, error) {
	conn, err := ln.Accept()
	if err != nil {
		return nil, err
	}

	// Read the token line (max 128 bytes, 5-second deadline).
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 128)
	n, err := conn.Read(buf)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("reading token: %w", err)
	}
	token := strings.TrimSpace(string(buf[:n]))

	// Validate token format only — no signature verification on the relay.
	// The signaling server already authenticated both parties.
	if !strings.HasPrefix(token, tokenPrefix) {
		conn.Close()
		return nil, fmt.Errorf("invalid token format (got prefix: %q)", safePrefix(token, 4))
	}

	// Acknowledge acceptance.
	conn.SetReadDeadline(time.Time{}) // clear deadline
	_, _ = conn.Write([]byte("OK\n"))
	return conn, nil
}

// bridge pipes bytes bidirectionally between A and B until one closes.
// Uses io.Copy in goroutines — the most efficient Go approach.
// No buffering of content — immediate pass-through.
func bridge(ctx context.Context, connA, connB net.Conn, maxDuration time.Duration) error {
	// Apply hard session time limit.
	deadline := time.Now().Add(maxDuration)
	_ = connA.SetDeadline(deadline)
	_ = connB.SetDeadline(deadline)

	// Also respect context cancellation via a monitoring goroutine.
	go func() {
		<-ctx.Done()
		connA.Close()
		connB.Close()
	}()

	done := make(chan struct{}, 2)
	copyErr := make(chan error, 2)

	// A → B
	go func() {
		_, err := io.Copy(connB, connA)
		copyErr <- err
		closeWrite(connB) // signal EOF to B
		done <- struct{}{}
	}()

	// B → A
	go func() {
		_, err := io.Copy(connA, connB)
		copyErr <- err
		closeWrite(connA) // signal EOF to A
		done <- struct{}{}
	}()

	// Wait for both directions to finish.
	<-done
	<-done

	// Drain errors (we don't propagate EOF as an error).
	var lastErr error
	for i := 0; i < 2; i++ {
		if err := <-copyErr; err != nil && !isClosedErr(err) {
			lastErr = err
		}
	}
	return lastErr
}

// ─── Helpers ─────────────────────────────────────────────────────────────────

// closeWrite half-closes the write side of conn if it supports it (e.g. TCP),
// signaling EOF to the peer without tearing down the read side. Falls back to
// a full close for connection types that don't support half-close.
func closeWrite(conn net.Conn) {
	type writeCloser interface {
		CloseWrite() error
	}
	if wc, ok := conn.(writeCloser); ok {
		_ = wc.CloseWrite()
		return
	}
	_ = conn.Close()
}

// sanitizeAddr removes the port from an address for minimal logging.
// We log as little as possible to protect anonymity.
func sanitizeAddr(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return "[unknown]"
	}
	// Over Tor, remote addr is always 127.0.0.1 — this is expected.
	return host
}

func safePrefix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func isClosedErr(err error) bool {
	if err == nil || err == io.EOF {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "use of closed network connection") ||
		strings.Contains(msg, "connection reset by peer") ||
		strings.Contains(msg, "broken pipe")
}

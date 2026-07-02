# ─── Stage 1: Build ──────────────────────────────────────────────────────────
# Use the official Go image as the builder. The final image won't have Go.
FROM golang:1.22-alpine AS builder

WORKDIR /build

# Copy module files first for layer caching.
COPY go.mod .

# Copy source.
COPY main.go .

# Build a fully static binary:
# - CGO_ENABLED=0   → pure Go, no libc dependency
# - -trimpath       → remove build machine paths from binary
# - -ldflags        → strip debug symbols (-s) and DWARF (-w) for size
# - GOARCH/GOOS     → explicit for reproducibility
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build \
      -trimpath \
      -ldflags="-s -w" \
      -o /relay \
      .

# ─── Stage 2: Minimal Runtime ────────────────────────────────────────────────
# Use scratch (empty image) — contains ONLY our binary.
# This is safe because our binary is fully static.
# Final image size: ~3-5 MB (the binary itself).
FROM scratch

# Copy the static binary from the builder stage.
COPY --from=builder /relay /relay

# Copy TLS root certificates for any outbound TLS (future-proofing).
# In the current design the relay doesn't make outbound TLS connections,
# but including certs adds <500KB and prevents future breakage.
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/

# The relay port — overridden by the orchestrator via RELAY_PORT env var.
ENV RELAY_PORT=9001

# Expose the relay port (documentation only; actual port set at runtime).
EXPOSE 9001

# Run as the binary directly — no shell, no init process.
# The orchestrator sends SIGTERM for graceful shutdown.
ENTRYPOINT ["/relay"]

# ─── Stage 1: Build ──────────────────────────────────────────────────────────
FROM golang:1.22-alpine AS builder

# Install git for go mod download.
RUN apk add --no-cache git ca-certificates

WORKDIR /app

# Copy module files first (better layer caching).
COPY go.mod go.sum* ./

# Download dependencies. go.sum may not exist on first build.
RUN go mod download 2>/dev/null || true

# Copy source code.
COPY . .

# Build the static binary.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build \
      -trimpath \
      -ldflags="-s -w" \
      -o /manager \
      .

# ─── Stage 2: Minimal Runtime ────────────────────────────────────────────────
FROM alpine:3.20

# Install CA certificates and timezone data only.
RUN apk add --no-cache ca-certificates tzdata

# Create a non-root user.
RUN addgroup -g 1001 -S manager && \
    adduser  -u 1001 -S manager -G manager

WORKDIR /app

# Copy the binary and the tcp-relay build context (for image building).
COPY --from=builder /manager /app/manager
COPY tcp-relay/ /app/tcp-relay/

# Switch to non-root user.
USER manager

# Health check via the /health endpoint.
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -qO- http://localhost:8080/health || exit 1

EXPOSE 8080

ENTRYPOINT ["/app/manager"]

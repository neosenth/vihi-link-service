# Build stage
FROM golang:1.25.6-alpine3.23 AS builder

# Install build dependencies
RUN apk add --no-cache \
    git \
    make \
    ca-certificates

WORKDIR /build

# Copy go mod files
COPY go.mod go.sum ./
ENV GOPRIVATE=github.com/neosenth/* GONOSUMDB=github.com/neosenth/*
# The gen-go module path is github.com/neosenth/vihi-gen-go, but the canonical
# repo is neosenth/pivot-vihi-gen-go (the un-prefixed repo is a stale duplicate).
# Rewrite the fetch URL here so the build does not depend on host git config.
RUN git config --global \
      url."https://github.com/neosenth/pivot-vihi-gen-go".insteadOf \
      "https://github.com/neosenth/vihi-gen-go"
# Private modules auth via BuildKit secret (never baked into layers)
RUN --mount=type=secret,id=netrc,target=/root/.netrc go mod download

# Copy source code
COPY . .

# Build the application
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
    -ldflags="-s -w" \
    -o server \
    ./cmd/server

# Migrate stage - get golang-migrate binary
FROM migrate/migrate:v4.19.1 AS migrate

# Runtime stage
FROM alpine:3.23

# Install runtime dependencies
RUN apk add --no-cache \
    ca-certificates \
    tzdata \
    wget

# Create non-root user
RUN addgroup -g 1000 vihi && \
    adduser -D -u 1000 -G vihi vihi

WORKDIR /app

# Copy binary from builder
COPY --from=builder /build/server .
COPY --from=builder /build/public ./public

# Copy migrations and migrate binary for init container usage
COPY --from=builder /build/migrations ./migrations
COPY --from=migrate /usr/local/bin/migrate /usr/local/bin/migrate

# Change ownership
RUN chown -R vihi:vihi /app

# Switch to non-root user
USER vihi

# Expose port (link-service default)
EXPOSE 8010

# Health check
HEALTHCHECK --interval=30s --timeout=10s --start-period=5s --retries=3 \
    CMD wget --no-verbose --tries=1 --spider http://localhost:8010/health || exit 1

# Run the application
CMD ["./server"]

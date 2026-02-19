# Build stage
FROM cr.xsenth.com/library/golang:1.25.6-alpine3.23 AS builder

# Install build dependencies
RUN apk add --no-cache \
    git \
    make \
    ca-certificates

WORKDIR /build

# Copy .netrc for private repository access
COPY .netrc /root/.netrc
RUN chmod 600 /root/.netrc

# Copy go mod files
COPY go.mod go.sum ./
RUN go mod download

# Copy source code
COPY . .

# Build the application
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
    -ldflags="-s -w" \
    -o server \
    ./cmd/server

# Migrate stage - get golang-migrate binary
FROM cr.xsenth.com/library/migrate/migrate:v4.19.1 AS migrate

# Runtime stage
FROM cr.xsenth.com/library/alpine:3.23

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

# Expose port (share-link-service default)
EXPOSE 8010

# Health check
HEALTHCHECK --interval=30s --timeout=10s --start-period=5s --retries=3 \
    CMD wget --no-verbose --tries=1 --spider http://localhost:8010/health || exit 1

# Run the application
CMD ["./server"]

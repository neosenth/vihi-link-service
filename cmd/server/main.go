package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"

	"vihi-link-service/internal/accountdeletion"
	"vihi-link-service/internal/config"
	"vihi-link-service/internal/events"
	"vihi-link-service/internal/feedclient"
	"vihi-link-service/internal/handler"
	"vihi-link-service/internal/metrics"
	"vihi-link-service/internal/previewcache"
	"vihi-link-service/internal/repository"
	"vihi-link-service/internal/userclient"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	ctx := context.Background()
	pool, err := connectDB(ctx, cfg)
	if err != nil {
		log.Fatalf("database: %v", err)
	}
	defer pool.Close()

	repo := repository.New(pool)
	var feedClient *feedclient.Client
	if cfg.Dependencies.FeedServiceURL != "" {
		feedClient = feedclient.New(cfg.Dependencies.FeedServiceURL, cfg.Dependencies.FeedServiceTimeout)
		feedClient.SetCircuitBreaker(cfg.Dependencies.FeedCircuitFailureThreshold, cfg.Dependencies.FeedCircuitCooldown)
	}
	redisClient := connectRedis(ctx, cfg)
	var cache *previewcache.Cache
	if redisClient != nil {
		cache = previewcache.New(redisClient, cfg.Redis.KeyPrefix, cfg.Share.PreviewCacheTTL, cfg.Share.PreviewCacheStaleTTL)
	}
	publisher := events.NewPublisher(cfg.NATS.Servers, cfg.NATS.AuthToken, cfg.NATS.SubjectEvents)
	defer publisher.Close()
	contentInvalidations := events.NewInvalidationConsumer(cfg.NATS.Servers, cfg.NATS.AuthToken, cfg.NATS.SubjectContentEvents, cfg.NATS.Durable, cache)
	contentInvalidations.Start()
	defer contentInvalidations.Stop()
	userInvalidations := events.NewInvalidationConsumer(cfg.NATS.Servers, cfg.NATS.AuthToken, cfg.NATS.SubjectUserEvents, cfg.NATS.Durable, cache)
	userInvalidations.Start()
	defer userInvalidations.Stop()
	deletionWorkerCtx, deletionWorkerCancel := context.WithCancel(context.Background())
	defer deletionWorkerCancel()
	deletionWorker := accountdeletion.NewWorker(pool, cache, cfg.NATS.Servers, cfg.NATS.AuthToken, cfg.NATS.SubjectUserEvents)
	if err := deletionWorker.Start(deletionWorkerCtx); err != nil {
		slog.Warn("Account deletion worker disabled", "error", err)
	} else {
		defer deletionWorker.Stop()
		slog.Info("Account deletion worker started")
	}
	contentTombstoneWorker := accountdeletion.NewContentTombstoneWorker(pool, cache, cfg.NATS.Servers, cfg.NATS.AuthToken, cfg.NATS.SubjectContentEvents)
	if err := contentTombstoneWorker.Start(deletionWorkerCtx); err != nil {
		slog.Warn("Content tombstone share-link cleanup worker disabled", "error", err)
	} else {
		defer contentTombstoneWorker.Stop()
		slog.Info("Content tombstone share-link cleanup worker started")
	}
	metricsCollector := metrics.New()
	var userClient *userclient.Client
	if cfg.Dependencies.UserServiceURL != "" {
		userClient = userclient.New(cfg.Dependencies.UserServiceURL, cfg.Dependencies.UserServiceTimeout)
	}
	h := handler.New(cfg, repo, feedClient, userClient, cache, publisher, metricsCollector)
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/ready", func(w http.ResponseWriter, r *http.Request) {
		checks := []readinessCheck{
			readyCheck("database", func() error {
				ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
				defer cancel()
				return pool.Ping(ctx)
			}),
		}
		if cfg.Redis.Mode == "sentinel" || strings.TrimSpace(cfg.Redis.Addr) != "" {
			checks = append(checks, readyCheck("redis", func() error {
				if redisClient == nil {
					return fmt.Errorf("redis client unavailable")
				}
				ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
				defer cancel()
				return redisClient.Ping(ctx).Err()
			}))
		}
		writeReadiness(w, checks)
	})
	mux.Handle("/", h)
	addr := fmt.Sprintf("%s:%d", cfg.Service.Host, cfg.Service.Port)
	srv := &http.Server{
		Addr:              addr,
		Handler:           h2c.NewHandler(mux, &http2.Server{}),
		ReadHeaderTimeout: cfg.Service.ReadHeaderTimeout,
		ReadTimeout:       cfg.Service.ReadTimeout,
		WriteTimeout:      cfg.Service.WriteTimeout,
		IdleTimeout:       cfg.Service.IdleTimeout,
		MaxHeaderBytes:    cfg.Service.MaxHeaderBytes,
	}

	slog.Info("Starting vihi-link-service", "addr", addr, "base_url", cfg.Share.BaseURL)

	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("server error", "error", err)
			os.Exit(1)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	slog.Info("Shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("shutdown error", "error", err)
	}
	if redisClient != nil {
		_ = redisClient.Close()
	}
	slog.Info("Bye")
}

type readinessCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type readinessResponse struct {
	Status string           `json:"status"`
	Checks []readinessCheck `json:"checks"`
}

func connectDB(ctx context.Context, cfg *config.Config) (*pgxpool.Pool, error) {
	poolCfg, err := pgxpool.ParseConfig(cfg.Database.DSN())
	if err != nil {
		return nil, fmt.Errorf("parse db config: %w", err)
	}
	poolCfg.MaxConns = int32(cfg.Database.MaxOpenConns)
	// MinConns stays 0: pgxpool eagerly opens MinConns connections in the
	// background, which would wake Postgres at boot even with no ping.
	poolCfg.MinConns = 0
	poolCfg.MaxConnLifetime = cfg.Database.ConnMaxLifetime
	poolCfg.MaxConnIdleTime = cfg.Database.ConnMaxIdleTime
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, err
	}
	// No startup ping: on scale-to-zero a ping here means every bot that
	// cold-starts the container wakes Postgres before anyone asked for data.
	// The pool dials on first real query. See LAZY_DB_PLAN.md.
	return pool, nil
}

func connectRedis(ctx context.Context, cfg *config.Config) redis.UniversalClient {
	var client redis.UniversalClient
	if cfg.Redis.Mode == "sentinel" {
		if len(cfg.Redis.SentinelAddrs) == 0 {
			return nil
		}
		failoverOpts := &redis.FailoverOptions{
			MasterName:    cfg.Redis.MasterName,
			SentinelAddrs: cfg.Redis.SentinelAddrs,
			Password:      cfg.Redis.Password,
			DB:            cfg.Redis.DB,
			PoolSize:      cfg.Redis.PoolSize,
			MinIdleConns:  cfg.Redis.MinIdleConns,
		}
		if cfg.Redis.SentinelPassword != "" {
			failoverOpts.SentinelPassword = cfg.Redis.SentinelPassword
		}
		client = redis.NewFailoverClient(failoverOpts)
	} else {
		if cfg.Redis.Addr == "" {
			return nil
		}
		client = redis.NewClient(&redis.Options{
			Addr:         cfg.Redis.Addr,
			Password:     cfg.Redis.Password,
			DB:           cfg.Redis.DB,
			PoolSize:     cfg.Redis.PoolSize,
			MinIdleConns: cfg.Redis.MinIdleConns,
		})
	}
	if err := client.Ping(ctx).Err(); err != nil {
		slog.Warn("redis unavailable; preview cache disabled", "error", err)
		_ = client.Close()
		return nil
	}
	return client
}

func readyCheck(name string, fn func() error) readinessCheck {
	if err := fn(); err != nil {
		return readinessCheck{Name: name, Status: "fail", Detail: err.Error()}
	}
	return readinessCheck{Name: name, Status: "ok"}
}

func checkHTTPDependency(ctx context.Context, baseURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/health", nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return nil
}

func writeReadiness(w http.ResponseWriter, checks []readinessCheck) {
	status := http.StatusOK
	body := readinessResponse{Status: "ok", Checks: checks}
	for _, check := range checks {
		if check.Status != "ok" {
			status = http.StatusServiceUnavailable
			body.Status = "fail"
			break
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

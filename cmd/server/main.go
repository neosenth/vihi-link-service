package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"

	"vihi-share-link-service/internal/config"
	"vihi-share-link-service/internal/events"
	"vihi-share-link-service/internal/feedclient"
	"vihi-share-link-service/internal/handler"
	"vihi-share-link-service/internal/metrics"
	"vihi-share-link-service/internal/previewcache"
	"vihi-share-link-service/internal/repository"
	"vihi-share-link-service/internal/userclient"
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
	if err := pool.Ping(ctx); err != nil {
		log.Fatalf("database ping: %v", err)
	}
	slog.Info("Connected to database")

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
	invalidations := events.NewInvalidationConsumer(cfg.NATS.Servers, cfg.NATS.AuthToken, cfg.NATS.SubjectContentEvents, cfg.NATS.Durable, cache)
	invalidations.Start()
	defer invalidations.Stop()
	metricsCollector := metrics.New()
	var userClient *userclient.Client
	if cfg.Dependencies.ShareCreateAuthEnabled && cfg.Dependencies.UserServiceURL != "" {
		userClient = userclient.New(cfg.Dependencies.UserServiceURL, cfg.Dependencies.UserServiceTimeout)
	}
	h := handler.New(cfg, repo, feedClient, userClient, cache, publisher, metricsCollector)
	addr := fmt.Sprintf("%s:%d", cfg.Service.Host, cfg.Service.Port)
	srv := &http.Server{
		Addr:              addr,
		Handler:           h2c.NewHandler(h, &http2.Server{}),
		ReadHeaderTimeout: cfg.Service.ReadHeaderTimeout,
		ReadTimeout:       cfg.Service.ReadTimeout,
		WriteTimeout:      cfg.Service.WriteTimeout,
		IdleTimeout:       cfg.Service.IdleTimeout,
		MaxHeaderBytes:    cfg.Service.MaxHeaderBytes,
	}

	slog.Info("Starting vihi-share-link-service", "addr", addr, "base_url", cfg.Share.BaseURL)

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

func connectDB(ctx context.Context, cfg *config.Config) (*pgxpool.Pool, error) {
	poolCfg, err := pgxpool.ParseConfig(cfg.Database.DSN())
	if err != nil {
		return nil, fmt.Errorf("parse db config: %w", err)
	}
	poolCfg.MaxConns = int32(cfg.Database.MaxOpenConns)
	poolCfg.MinConns = int32(cfg.Database.MaxIdleConns)
	poolCfg.MaxConnLifetime = cfg.Database.ConnMaxLifetime
	poolCfg.MaxConnIdleTime = cfg.Database.ConnMaxIdleTime
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("database ping: %w", err)
	}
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

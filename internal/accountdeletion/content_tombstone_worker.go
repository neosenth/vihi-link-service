package accountdeletion

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"

	"vihi-share-link-service/internal/previewcache"
)

const eventTypeContentTombstoned = "content.tombstoned"

type ContentTombstoneWorker struct {
	pool    *pgxpool.Pool
	cache   *previewcache.Cache
	servers []string
	token   string
	subject string
	durable string
	nc      *nats.Conn
	sub     *nats.Subscription
}

func NewContentTombstoneWorker(pool *pgxpool.Pool, cache *previewcache.Cache, servers []string, token, subject string) *ContentTombstoneWorker {
	return &ContentTombstoneWorker{
		pool:    pool,
		cache:   cache,
		servers: servers,
		token:   token,
		subject: subject,
		durable: "vihi-share-link-service-content-tombstone-cleanup",
	}
}

func (w *ContentTombstoneWorker) Start(ctx context.Context) error {
	if w == nil || w.pool == nil || len(w.servers) == 0 || strings.TrimSpace(w.token) == "" || strings.TrimSpace(w.subject) == "" {
		return nil
	}
	nc, err := nats.Connect(strings.Join(w.servers, ","), nats.Token(w.token), nats.Name("vihi-share-link-service-content-tombstone-cleanup"))
	if err != nil {
		return fmt.Errorf("connect nats: %w", err)
	}
	js, err := nc.JetStream()
	if err != nil {
		nc.Close()
		return fmt.Errorf("jetstream: %w", err)
	}
	sub, err := js.Subscribe(w.subject, func(msg *nats.Msg) {
		if err := w.handleMessage(ctx, msg); err != nil {
			slog.Error("content tombstone share-link cleanup failed", "error", err)
			_ = msg.Nak()
			return
		}
		_ = msg.Ack()
	}, nats.Durable(w.durable), nats.ManualAck(), nats.DeliverNew(), nats.AckWait(30*time.Second))
	if err != nil {
		nc.Close()
		return fmt.Errorf("subscribe: %w", err)
	}
	w.nc = nc
	w.sub = sub
	go func() {
		<-ctx.Done()
		w.Stop()
	}()
	return nil
}

func (w *ContentTombstoneWorker) Stop() {
	if w.sub != nil {
		_ = w.sub.Drain()
	}
	if w.nc != nil {
		w.nc.Close()
	}
}

func (w *ContentTombstoneWorker) handleMessage(ctx context.Context, msg *nats.Msg) error {
	var envelope cloudEvent
	if err := json.Unmarshal(msg.Data, &envelope); err != nil {
		return fmt.Errorf("unmarshal cloudevent: %w", err)
	}
	if envelope.Type != eventTypeContentTombstoned {
		return nil
	}
	var payload struct {
		ContentID string `json:"content_id"`
	}
	if err := json.Unmarshal(envelope.Data, &payload); err != nil {
		return fmt.Errorf("unmarshal content tombstone payload: %w", err)
	}
	contentID, err := uuid.Parse(payload.ContentID)
	if err != nil {
		return fmt.Errorf("parse content_id: %w", err)
	}
	if _, err := w.pool.Exec(ctx, `
		DELETE FROM share_links
		WHERE content_id = $1
		   OR (target_type = 'content' AND target_id = $2)
	`, contentID, contentID.String()); err != nil {
		return err
	}
	if w.cache != nil && w.cache.Enabled() {
		_ = w.cache.Invalidate(ctx, contentID.String())
	}
	return nil
}

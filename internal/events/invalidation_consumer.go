package events

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"vihi-share-link-service/internal/previewcache"
)

type InvalidationConsumer struct {
	nc     *nats.Conn
	sub    *nats.Subscription
	cache  *previewcache.Cache
	stopCh chan struct{}
}

func NewInvalidationConsumer(servers []string, authToken, subjectEvents, durableName string, cache *previewcache.Cache) *InvalidationConsumer {
	if len(servers) == 0 || subjectEvents == "" || durableName == "" || cache == nil || !cache.Enabled() {
		return &InvalidationConsumer{}
	}
	natsServers := strings.Join(servers, ",")
	if natsServers == "" || strings.TrimSpace(authToken) == "" {
		return &InvalidationConsumer{}
	}
	nc, err := nats.Connect(natsServers, nats.Token(authToken), nats.Name("vihi-share-link-cache-invalidator"))
	if err != nil {
		slog.Warn("cache invalidator NATS connect failed", "error", err)
		return &InvalidationConsumer{}
	}
	js, err := nc.JetStream()
	if err != nil {
		nc.Close()
		slog.Warn("cache invalidator JetStream init failed", "error", err)
		return &InvalidationConsumer{}
	}
	durable := deriveDurableName(durableName, subjectEvents) + "-cache-invalidator"
	sub, err := js.PullSubscribe(
		subjectEvents,
		durable,
		nats.BindStream("JOB_SHARE_EVENTS"),
		nats.ManualAck(),
		nats.AckExplicit(),
		nats.AckWait(30*time.Second),
		nats.MaxDeliver(5),
	)
	if err != nil {
		nc.Close()
		slog.Warn("cache invalidator subscribe failed", "error", err, "subject", subjectEvents, "durable", durable)
		return &InvalidationConsumer{}
	}
	return &InvalidationConsumer{
		nc:     nc,
		sub:    sub,
		cache:  cache,
		stopCh: make(chan struct{}),
	}
}

func (c *InvalidationConsumer) Enabled() bool {
	return c != nil && c.sub != nil
}

func (c *InvalidationConsumer) Start() {
	if !c.Enabled() {
		return
	}
	go c.loop()
}

func (c *InvalidationConsumer) Stop() {
	if !c.Enabled() {
		return
	}
	close(c.stopCh)
	_ = c.sub.Drain()
	if c.nc != nil {
		c.nc.Close()
	}
}

func (c *InvalidationConsumer) loop() {
	for {
		select {
		case <-c.stopCh:
			return
		default:
		}
		msgs, err := c.sub.Fetch(1, nats.MaxWait(2*time.Second))
		if err != nil {
			if err != nats.ErrTimeout {
				slog.Warn("invalidation fetch failed", "error", err)
			}
			continue
		}
		for _, msg := range msgs {
			var payload struct {
				Type      string `json:"type"`
				ContentID string `json:"content_id"`
			}
			if err := json.Unmarshal(msg.Data, &payload); err == nil && payload.ContentID != "" && payload.Type == "feed.content.updated" {
				if invErr := c.cache.Invalidate(context.Background(), payload.ContentID); invErr != nil {
					slog.Warn("preview cache invalidate failed", "error", invErr, "content_id", payload.ContentID)
				}
			}
			if err := msg.Ack(); err != nil {
				slog.Warn("invalidation ack failed", "error", err)
			}
		}
	}
}

func deriveDurableName(base, subject string) string {
	switch subject {
	case "vihi.user.events.v1":
		return base + "-user"
	case "vihi.chat.events.v1":
		return base + "-chat"
	case "vihi.job.events.v1":
		return base + "-job"
	default:
		return base
	}
}

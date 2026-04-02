package events

import (
	"context"
	"encoding/json"
	"fmt"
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

type cloudEventEnvelope struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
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
	streamName, err := streamForSubject(subjectEvents)
	if err != nil {
		nc.Close()
		slog.Warn("cache invalidator stream resolution failed", "error", err, "subject", subjectEvents)
		return &InvalidationConsumer{}
	}
	durable := deriveDurableName(durableName, subjectEvents) + "-cache-invalidator"
	sub, err := js.PullSubscribe(
		subjectEvents,
		durable,
		nats.BindStream(streamName),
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
			if contentID, profileUserID := parseInvalidationTargets(msg.Data); contentID != "" || profileUserID != "" {
				if contentID != "" {
					if invErr := c.cache.Invalidate(context.Background(), contentID); invErr != nil {
						slog.Warn("preview cache invalidate failed", "error", invErr, "content_id", contentID)
					}
				}
				if profileUserID != "" {
					if invErr := c.cache.InvalidateProfile(context.Background(), profileUserID); invErr != nil {
						slog.Warn("profile preview cache invalidate failed", "error", invErr, "user_id", profileUserID)
					}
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
	case "vihi.content.events.v1":
		return base + "-content"
	case "vihi.user.events.v1":
		return base + "-user"
	case "vihi.chat.events.v1":
		return base + "-chat"
	case "vihi.gig.events.v1":
		return base + "-gig"
	default:
		return base
	}
}

func streamForSubject(subject string) (string, error) {
	switch subject {
	case "vihi.content.events.v1":
		return "CONTENT_EVENTS", nil
	case "vihi.user.events.v1", "vihi.chat.events.v1":
		return "USER_CHAT_EVENTS", nil
	case "vihi.share.events.v1", "vihi.gig.events.v1":
		return "GIG_SHARE_EVENTS", nil
	default:
		return "", fmt.Errorf("unknown stream for subject %q", subject)
	}
}

func parseInvalidationTargets(data []byte) (string, string) {
	var ce cloudEventEnvelope
	if err := json.Unmarshal(data, &ce); err == nil && strings.HasPrefix(strings.TrimSpace(ce.Type), "content.") {
		var payload struct {
			ContentID string `json:"content_id"`
		}
		if err := json.Unmarshal(ce.Data, &payload); err == nil && payload.ContentID != "" {
			if shouldInvalidateContentEvent(ce.Type) {
				return payload.ContentID, ""
			}
		}
	}
	if err := json.Unmarshal(data, &ce); err == nil {
		var payload struct {
			FollowingID string `json:"following_id"`
		}
		if err := json.Unmarshal(ce.Data, &payload); err == nil && payload.FollowingID != "" {
			if shouldInvalidateProfileEvent(ce.Type) {
				return "", payload.FollowingID
			}
		}
	}
	return "", ""
}

func parseInvalidationContentID(data []byte) (string, bool) {
	contentID, _ := parseInvalidationTargets(data)
	return contentID, contentID != ""
}

func shouldInvalidateContentEvent(eventType string) bool {
	switch strings.TrimSpace(eventType) {
	case "content.updated", "content.published", "content.archived", "content.tombstoned", "content.hero_media_changed", "content.gig_extension_updated":
		return true
	default:
		return false
	}
}

func shouldInvalidateProfileEvent(eventType string) bool {
	switch strings.TrimSpace(eventType) {
	case "vihi.user.follow.created", "vihi.user.unfollow.created":
		return true
	default:
		return false
	}
}

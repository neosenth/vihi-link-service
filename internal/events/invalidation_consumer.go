package events

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/segmentio/kafka-go"

	"vihi-share-link-service/internal/previewcache"
)

type InvalidationConsumer struct {
	reader *kafka.Reader
	cache  *previewcache.Cache
	stopCh chan struct{}
}

func NewInvalidationConsumer(brokers []string, topicEvents, consumerGroup string, cache *previewcache.Cache) *InvalidationConsumer {
	if len(brokers) == 0 || topicEvents == "" || consumerGroup == "" || cache == nil || !cache.Enabled() {
		return &InvalidationConsumer{}
	}
	reader := kafka.NewReader(kafka.ReaderConfig{
		Brokers: brokers,
		Topic:   topicEvents,
		GroupID: consumerGroup + "-cache-invalidator",
	})
	return &InvalidationConsumer{
		reader: reader,
		cache:  cache,
		stopCh: make(chan struct{}),
	}
}

func (c *InvalidationConsumer) Enabled() bool {
	return c != nil && c.reader != nil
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
	_ = c.reader.Close()
}

func (c *InvalidationConsumer) loop() {
	for {
		select {
		case <-c.stopCh:
			return
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		msg, err := c.reader.FetchMessage(ctx)
		cancel()
		if err != nil {
			continue
		}
		var payload struct {
			Type    string `json:"type"`
			VideoID string `json:"video_id"`
		}
		if err := json.Unmarshal(msg.Value, &payload); err == nil && payload.VideoID != "" && payload.Type == "feed.video.updated" {
			if invErr := c.cache.Invalidate(context.Background(), payload.VideoID); invErr != nil {
				slog.Warn("preview cache invalidate failed", "error", invErr, "video_id", payload.VideoID)
			}
		}
		if err := c.reader.CommitMessages(context.Background(), msg); err != nil {
			slog.Warn("invalidation commit failed", "error", err)
		}
	}
}

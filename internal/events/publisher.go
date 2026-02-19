package events

import (
	"context"
	"encoding/json"
	"time"

	"github.com/segmentio/kafka-go"
)

type Publisher struct {
	writer *kafka.Writer
}

func NewPublisher(brokers []string, topicEvents string) *Publisher {
	if len(brokers) == 0 {
		return &Publisher{}
	}
	return &Publisher{
		writer: &kafka.Writer{
			Addr:     kafka.TCP(brokers...),
			Topic:    topicEvents,
			Balancer: &kafka.LeastBytes{},
		},
	}
}

func (p *Publisher) Enabled() bool {
	return p != nil && p.writer != nil
}

func (p *Publisher) Close() error {
	if p == nil {
		return nil
	}
	if p.writer != nil {
		_ = p.writer.Close()
	}
	return nil
}

func (p *Publisher) PublishShareClicked(ctx context.Context, videoID, code string) error {
	if !p.Enabled() {
		return nil
	}
	return p.publish(ctx, map[string]interface{}{
		"type":      "share.link.clicked",
		"video_id":  videoID,
		"code":      code,
		"timestamp": time.Now().Unix(),
	})
}

func (p *Publisher) PublishShareCreated(ctx context.Context, videoID, code string) error {
	if !p.Enabled() {
		return nil
	}
	return p.publish(ctx, map[string]interface{}{
		"type":      "share.link.created",
		"video_id":  videoID,
		"code":      code,
		"timestamp": time.Now().Unix(),
	})
}

func (p *Publisher) publish(ctx context.Context, payload map[string]interface{}) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return p.writer.WriteMessages(ctx, kafka.Message{Value: b})
}

package events

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

type Publisher struct {
	nc      *nats.Conn
	js      nats.JetStreamContext
	subject string
}

func NewPublisher(servers []string, authToken, subjectEvents string) *Publisher {
	if len(servers) == 0 {
		return &Publisher{}
	}
	natsServers := strings.Join(servers, ",")
	if natsServers == "" {
		return &Publisher{}
	}
	natsOpts := []nats.Option{nats.Name("vihi-link-service-publisher")}
	if token := strings.TrimSpace(authToken); token != "" {
		natsOpts = append(natsOpts, nats.Token(token))
	}
	nc, err := nats.Connect(natsServers, natsOpts...)
	if err != nil {
		return &Publisher{}
	}
	js, err := nc.JetStream()
	if err != nil {
		nc.Close()
		return &Publisher{}
	}
	return &Publisher{
		nc:      nc,
		js:      js,
		subject: subjectEvents,
	}
}

func (p *Publisher) Enabled() bool {
	return p != nil && p.js != nil && p.subject != ""
}

func (p *Publisher) Close() error {
	if p == nil {
		return nil
	}
	if p.nc != nil {
		p.nc.Close()
	}
	return nil
}

func (p *Publisher) PublishShareClicked(ctx context.Context, targetType, targetID, code string) error {
	if !p.Enabled() {
		return nil
	}
	payload := map[string]interface{}{
		"type":        "share.link.clicked",
		"target_type": targetType,
		"target_id":   targetID,
		"code":        code,
		"timestamp":   time.Now().Unix(),
	}
	if strings.TrimSpace(targetType) == "content" {
		payload["content_id"] = targetID
	}
	return p.publish(ctx, payload)
}

func (p *Publisher) PublishShareCreated(ctx context.Context, targetType, targetID, code string) error {
	if !p.Enabled() {
		return nil
	}
	payload := map[string]interface{}{
		"type":        "share.link.created",
		"target_type": targetType,
		"target_id":   targetID,
		"code":        code,
		"timestamp":   time.Now().Unix(),
	}
	if strings.TrimSpace(targetType) == "content" {
		payload["content_id"] = targetID
	}
	return p.publish(ctx, payload)
}

func (p *Publisher) publish(ctx context.Context, payload map[string]interface{}) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	msg := &nats.Msg{
		Subject: p.subject,
		Data:    b,
	}
	if _, err := p.js.PublishMsg(msg, nats.Context(ctx)); err != nil {
		return fmt.Errorf("publish event: %w", err)
	}
	return nil
}

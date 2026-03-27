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
	if strings.TrimSpace(authToken) == "" {
		return &Publisher{}
	}
	nc, err := nats.Connect(natsServers, nats.Token(authToken), nats.Name("vihi-share-link-service-publisher"))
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

func (p *Publisher) PublishShareClicked(ctx context.Context, contentID, code string) error {
	if !p.Enabled() {
		return nil
	}
	return p.publish(ctx, map[string]interface{}{
		"type":       "share.link.clicked",
		"content_id": contentID,
		"code":       code,
		"timestamp":  time.Now().Unix(),
	})
}

func (p *Publisher) PublishShareCreated(ctx context.Context, contentID, code string) error {
	if !p.Enabled() {
		return nil
	}
	return p.publish(ctx, map[string]interface{}{
		"type":       "share.link.created",
		"content_id": contentID,
		"code":       code,
		"timestamp":  time.Now().Unix(),
	})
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

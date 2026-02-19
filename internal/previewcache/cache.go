package previewcache

import (
	"context"
	"encoding/json"
	"time"

	"github.com/redis/go-redis/v9"

	"vihi-share-link-service/internal/feedclient"
)

type Cache struct {
	rdb       redis.UniversalClient
	keyPrefix string
	ttl       time.Duration
	staleTTL  time.Duration
}

type cacheRecord struct {
	CachedAt int64                 `json:"cached_at"`
	Video    *feedclient.FeedVideo `json:"video"`
}

func New(rdb redis.UniversalClient, keyPrefix string, ttl, staleTTL time.Duration) *Cache {
	return &Cache{rdb: rdb, keyPrefix: keyPrefix, ttl: ttl, staleTTL: staleTTL}
}

func (c *Cache) Enabled() bool {
	return c != nil && c.rdb != nil
}

func (c *Cache) key(videoID string) string {
	prefix := c.keyPrefix
	if prefix == "" {
		prefix = "share-link"
	}
	return prefix + ":preview:" + videoID
}

func (c *Cache) Set(ctx context.Context, videoID string, video *feedclient.FeedVideo) error {
	if !c.Enabled() || video == nil {
		return nil
	}
	rec := cacheRecord{
		CachedAt: time.Now().Unix(),
		Video:    video,
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return c.rdb.Set(ctx, c.key(videoID), b, c.staleTTL).Err()
}

func (c *Cache) Get(ctx context.Context, videoID string) (video *feedclient.FeedVideo, stale bool, found bool, err error) {
	if !c.Enabled() {
		return nil, false, false, nil
	}
	raw, err := c.rdb.Get(ctx, c.key(videoID)).Bytes()
	if err == redis.Nil {
		return nil, false, false, nil
	}
	if err != nil {
		return nil, false, false, err
	}
	var rec cacheRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, false, false, err
	}
	if rec.Video == nil {
		return nil, false, false, nil
	}
	age := time.Since(time.Unix(rec.CachedAt, 0))
	return rec.Video, age > c.ttl, true, nil
}

func (c *Cache) Invalidate(ctx context.Context, videoID string) error {
	if !c.Enabled() {
		return nil
	}
	return c.rdb.Del(ctx, c.key(videoID)).Err()
}

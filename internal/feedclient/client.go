package feedclient

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	feedv1 "git.xsenth.com/neosenth/vihi-gen-go/feed/v1"
	"git.xsenth.com/neosenth/vihi-gen-go/feed/v1/feedv1connect"
	gigv1 "git.xsenth.com/neosenth/vihi-gen-go/gig/v1"
	"golang.org/x/net/http2"
)

type CreatorSummary struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	AvatarURL   string `json:"avatar_url"`
}

type GigSummary struct {
	GigID          string `json:"gig_id"`
	Title          string `json:"title"`
	EstimatedPrice int64  `json:"estimated_price"`
	AcceptedPrice  int64  `json:"accepted_price"`
	Currency       string `json:"currency"`
	GigStatus      string `json:"gig_status"`
	QuoteCount     int32  `json:"quote_count"`
	GigType        string `json:"gig_type"`
	LocationName   string `json:"location_name"`
	Urgency        string `json:"urgency"`
}

// FeedItem represents canonical feed-item payload from feed-service ConnectRPC.
type FeedItem struct {
	HeroMediaAssetID string          `json:"hero_media_asset_id"`
	ContentID        string          `json:"content_id"`
	CreatorID        string          `json:"creator_id"`
	Creator          *CreatorSummary `json:"creator"`
	HlsURL           string          `json:"hls_url"`
	ThumbnailURL     string          `json:"thumbnail_url"`
	Body             string          `json:"body"`
	ViewCount        int64           `json:"view_count"`
	LikeCount        int64           `json:"like_count"`
	CommentCount     int64           `json:"comment_count"`
	ShareCount       int64           `json:"share_count"`
	BookmarkCount    int64           `json:"bookmark_count"`
	Gig              *GigSummary     `json:"gig"`
}

type Client struct {
	client           feedv1connect.InternalFeedServiceClient
	mu               sync.Mutex
	failures         int
	circuitOpenUntil time.Time
	failureThreshold int
	cooldown         time.Duration
}

func New(baseURL string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	baseURL = strings.TrimSuffix(baseURL, "/")
	httpClient := &http.Client{
		Timeout: timeout,
		Transport: &http2.Transport{
			AllowHTTP: true,
			DialTLS: func(network, addr string, _ *tls.Config) (net.Conn, error) {
				return net.Dial(network, addr)
			},
		},
	}
	client := feedv1connect.NewInternalFeedServiceClient(httpClient, baseURL, connect.WithGRPC())
	return &Client{
		client:           client,
		failureThreshold: 5,
		cooldown:         20 * time.Second,
	}
}

// GetFeedItemByContentID returns canonical feed payload for a content_id.
func (c *Client) GetFeedItemByContentID(ctx context.Context, contentID string) (*FeedItem, error) {
	if err := c.checkCircuitOpen(); err != nil {
		return nil, err
	}
	req := connect.NewRequest(&feedv1.GetFeedItemByContentIdRequest{ContentId: contentID})
	req.Header().Set("X-Service-Name", "share-link-service")
	resp, err := c.client.GetFeedItemByContentId(ctx, req)
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			c.markSuccess()
			return nil, nil
		}
		c.markFailure()
		return nil, fmt.Errorf("feed GetFeedItemByContentID failed: %w", err)
	}
	c.markSuccess()
	if resp.Msg == nil || resp.Msg.Item == nil {
		return nil, nil
	}
	v := resp.Msg.Item
	out := &FeedItem{
		HeroMediaAssetID: v.HeroMediaAssetId,
		ContentID:        v.ContentId,
		CreatorID:        v.CreatorId,
		HlsURL:           v.GetHlsUrl(),
		ThumbnailURL:     v.GetThumbnailUrl(),
		Body:             localizedText(v.GetBody()),
		ViewCount:        v.ViewCount,
		LikeCount:        v.LikeCount,
		CommentCount:     v.CommentCount,
		ShareCount:       v.ShareCount,
		BookmarkCount:    v.BookmarkCount,
	}
	if v.Creator != nil {
		out.Creator = &CreatorSummary{
			ID:          v.Creator.Id,
			Username:    v.Creator.Username,
			DisplayName: v.Creator.DisplayName,
			AvatarURL:   v.Creator.AvatarUrl,
		}
	}
	if v.Gig != nil {
		out.Gig = &GigSummary{
			GigID:          v.Gig.GigId,
			Title:          localizedText(v.Gig.Title),
			EstimatedPrice: v.Gig.GetEstimatedPrice(),
			AcceptedPrice:  v.Gig.GetAcceptedPrice(),
			Currency:       v.Gig.Currency,
			GigStatus:      v.Gig.GigStatus,
			QuoteCount:     v.Gig.QuoteCount,
			GigType:        gigTypeString(v.Gig.GetGigType()),
			LocationName:   v.Gig.LocationName,
			Urgency:        gigUrgencyString(v.Gig.GetUrgency()),
		}
	}
	return out, nil
}

func localizedText(text interface {
	GetDisplayText() string
	GetSourceText() string
}) string {
	if text == nil {
		return ""
	}
	if display := strings.TrimSpace(text.GetDisplayText()); display != "" {
		return display
	}
	return strings.TrimSpace(text.GetSourceText())
}

func (c *Client) SetCircuitBreaker(failureThreshold int, cooldown time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if failureThreshold > 0 {
		c.failureThreshold = failureThreshold
	}
	if cooldown > 0 {
		c.cooldown = cooldown
	}
}

func (c *Client) checkCircuitOpen() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.circuitOpenUntil.After(time.Now()) {
		return fmt.Errorf("feed client circuit open")
	}
	return nil
}

func (c *Client) markFailure() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failures++
	if c.failures >= c.failureThreshold {
		c.circuitOpenUntil = time.Now().Add(c.cooldown)
		c.failures = 0
	}
}

func (c *Client) markSuccess() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failures = 0
	c.circuitOpenUntil = time.Time{}
}

// GetSharePreview retrieves the canonical feed projection for a shareable content item.
func (c *Client) GetSharePreview(ctx context.Context, contentID string) (*FeedItem, error) {
	item, err := c.GetFeedItemByContentID(ctx, contentID)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, nil
	}
	return item, nil
}

func (c *Client) GetSharePreviewWithRetry(ctx context.Context, contentID string, maxAttempts int) (*FeedItem, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var lastErr error
	for i := 0; i < maxAttempts; i++ {
		item, err := c.GetFeedItemByContentID(ctx, contentID)
		if err == nil {
			return item, nil
		}
		lastErr = err
		if i < maxAttempts-1 {
			backoff := time.Duration(i+1) * 120 * time.Millisecond
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, nil
}

func gigUrgencyString(value gigv1.GigUrgency) string {
	switch value {
	case gigv1.GigUrgency_GIG_URGENCY_REGULAR:
		return "regular"
	case gigv1.GigUrgency_GIG_URGENCY_HIGH_PRIORITY:
		return "high_priority"
	case gigv1.GigUrgency_GIG_URGENCY_URGENT:
		return "urgent"
	default:
		return ""
	}
}

func gigTypeString(value gigv1.GigType) string {
	switch value {
	case gigv1.GigType_GIG_TYPE_ONSITE:
		return "onsite"
	case gigv1.GigType_GIG_TYPE_REMOTE:
		return "remote"
	case gigv1.GigType_GIG_TYPE_HYBRID:
		return "hybrid"
	default:
		return ""
	}
}

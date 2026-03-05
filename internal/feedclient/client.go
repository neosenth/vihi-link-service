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
	"golang.org/x/net/http2"
)

type CreatorSummary struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	AvatarURL   string `json:"avatar_url"`
	IsVerified  bool   `json:"is_verified"`
}

type JobSummary struct {
	JobID        string   `json:"job_id"`
	Title        string   `json:"title"`
	Tags         []string `json:"tags"`
	EstimatedPrice int64  `json:"estimated_price"`
	AcceptedPrice  int64  `json:"accepted_price"`
	Currency     string   `json:"currency"`
	JobStatus    string   `json:"job_status"`
	BidCount     int32    `json:"bid_count"`
	JobType      string   `json:"job_type"`
	LocationName string   `json:"location_name"`
	Deadline     int64    `json:"deadline"`
	Urgency      string   `json:"urgency"`
}

// FeedVideo represents canonical feed-video payload from feed-service ConnectRPC.
type FeedVideo struct {
	VideoID       string          `json:"video_id"`
	CreatorID     string          `json:"creator_id"`
	Creator       *CreatorSummary `json:"creator"`
	HlsURL        string          `json:"hls_url"`
	ThumbnailURL  string          `json:"thumbnail_url"`
	VttURL        string          `json:"vtt_url"`
	Caption       string          `json:"caption"`
	PreviewURL    string          `json:"preview_url"`
	ViewCount     int64           `json:"view_count"`
	LikeCount     int64           `json:"like_count"`
	CommentCount  int64           `json:"comment_count"`
	ShareCount    int64           `json:"share_count"`
	BookmarkCount int64           `json:"bookmark_count"`
	IsJob         bool            `json:"is_job"`
	Job           *JobSummary     `json:"job"`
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

// GetFeedVideoByVideoID returns canonical feed-video payload for a video_id.
func (c *Client) GetFeedVideoByVideoID(ctx context.Context, videoID string) (*FeedVideo, error) {
	if err := c.checkCircuitOpen(); err != nil {
		return nil, err
	}
	req := connect.NewRequest(&feedv1.GetFeedVideoByVideoIdRequest{VideoId: videoID})
	req.Header().Set("X-Service-Name", "share-link-service")
	resp, err := c.client.GetFeedVideoByVideoId(ctx, req)
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			c.markSuccess()
			return nil, nil
		}
		c.markFailure()
		return nil, fmt.Errorf("feed GetFeedVideoByVideoID failed: %w", err)
	}
	c.markSuccess()
	if resp.Msg == nil || resp.Msg.Video == nil {
		return nil, nil
	}
	v := resp.Msg.Video
	out := &FeedVideo{
		VideoID:       v.VideoId,
		CreatorID:     v.CreatorId,
		HlsURL:        v.GetHlsUrl(),
		ThumbnailURL:  v.GetThumbnailUrl(),
		VttURL:        v.GetVttUrl(),
		Caption:       v.GetCaption(),
		PreviewURL:    v.GetPreviewUrl(),
		ViewCount:     v.ViewCount,
		LikeCount:     v.LikeCount,
		CommentCount:  v.CommentCount,
		ShareCount:    v.ShareCount,
		BookmarkCount: v.BookmarkCount,
		IsJob:         v.GetIsJob(),
	}
	if v.Creator != nil {
		out.Creator = &CreatorSummary{
			ID:          v.Creator.Id,
			Username:    v.Creator.Username,
			DisplayName: v.Creator.DisplayName,
			AvatarURL:   v.Creator.AvatarUrl,
			IsVerified:  v.Creator.IsVerified,
		}
	}
	if v.Job != nil {
		out.Job = &JobSummary{
			JobID:        v.Job.JobId,
			Title:        v.Job.Title,
			Tags:         v.Job.Tags,
			EstimatedPrice: v.Job.GetEstimatedPrice(),
			AcceptedPrice:  v.Job.GetAcceptedPrice(),
			Currency:     v.Job.Currency,
			JobStatus:    v.Job.JobStatus,
			BidCount:     v.Job.BidCount,
			JobType:      v.Job.JobType,
			LocationName: v.Job.LocationName,
			Deadline:     v.Job.Deadline,
			Urgency:      v.Job.Urgency,
		}
	}
	return out, nil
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

// GetSharePreview provides compatibility for existing callers by deriving from feed video payload.
func (c *Client) GetSharePreview(ctx context.Context, videoID string) (*FeedVideo, error) {
	video, err := c.GetFeedVideoByVideoID(ctx, videoID)
	if err != nil {
		return nil, err
	}
	if video == nil {
		return nil, nil
	}
	return video, nil
}

func (c *Client) GetSharePreviewWithRetry(ctx context.Context, videoID string, maxAttempts int) (*FeedVideo, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var lastErr error
	for i := 0; i < maxAttempts; i++ {
		video, err := c.GetFeedVideoByVideoID(ctx, videoID)
		if err == nil {
			return video, nil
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

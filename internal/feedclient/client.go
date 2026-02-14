package feedclient

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"
	feedv1 "git.xsenth.com/neosenth/vihi-gen-go/feed/v1"
	"git.xsenth.com/neosenth/vihi-gen-go/feed/v1/feedv1connect"
	"golang.org/x/net/http2"
)

const serviceNameHeader = "X-Service-Name"
const serviceName = "share-link-service"

// SharePreview holds aggregated share-preview data from feed service.
type SharePreview struct {
	ThumbnailURL     string
	Caption          string
	CreatorName      string
	CreatorAvatarURL string
	AppDeepLink      string
	LikeCount        int64
	CommentCount     int64
	ShareCount       int64
}

// Client calls InternalFeedService (e.g. GetSharePreview).
type Client struct {
	client feedv1connect.InternalFeedServiceClient
}

// New creates a client for InternalFeedService at baseURL (h2c).
func New(baseURL string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	httpClient := &http.Client{
		Timeout: timeout,
		Transport: &http2.Transport{
			AllowHTTP: true,
			DialTLS: func(network, addr string, _ *tls.Config) (net.Conn, error) {
				return net.Dial(network, addr)
			},
		},
	}
	baseURL = strings.TrimSuffix(baseURL, "/")
	client := feedv1connect.NewInternalFeedServiceClient(httpClient, baseURL, connect.WithGRPC())
	return &Client{client: client}
}

// GetSharePreview returns aggregated share-preview for the video. Returns (nil, nil) if not found.
func (c *Client) GetSharePreview(ctx context.Context, videoID string) (*SharePreview, error) {
	req := connect.NewRequest(&feedv1.GetSharePreviewRequest{VideoId: videoID})
	req.Header().Set(serviceNameHeader, serviceName)
	resp, err := c.client.GetSharePreview(ctx, req)
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("feed GetSharePreview: %w", err)
	}
	msg := resp.Msg
	return &SharePreview{
		ThumbnailURL:     msg.ThumbnailUrl,
		Caption:          msg.Caption,
		CreatorName:      msg.CreatorName,
		CreatorAvatarURL: msg.CreatorAvatarUrl,
		AppDeepLink:      msg.AppDeepLink,
		LikeCount:        msg.LikeCount,
		CommentCount:     msg.CommentCount,
		ShareCount:       msg.ShareCount,
	}, nil
}

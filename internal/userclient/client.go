package userclient

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"connectrpc.com/connect"
	userv1 "git.xsenth.com/neosenth/vihi-gen-go/user/v1"
	"git.xsenth.com/neosenth/vihi-gen-go/user/v1/userv1connect"
)

const serviceNameHeader = "X-Service-Name"
const serviceName = "share-link-service"

type ValidateTokenResult struct {
	UserID   string
	Username string
	Role     string
}

type Client struct {
	client userv1connect.InternalUserServiceClient
}

func New(baseURL string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	httpClient := &http.Client{Timeout: timeout}
	return &Client{
		client: userv1connect.NewInternalUserServiceClient(httpClient, baseURL, connect.WithGRPC()),
	}
}

func (c *Client) ValidateToken(ctx context.Context, token string) (*ValidateTokenResult, error) {
	req := connect.NewRequest(&userv1.ValidateTokenRequest{Token: token})
	req.Header().Set(serviceNameHeader, serviceName)
	resp, err := c.client.ValidateToken(ctx, req)
	if err != nil {
		if connect.CodeOf(err) == connect.CodeUnauthenticated {
			return nil, nil
		}
		return nil, fmt.Errorf("user validate token: %w", err)
	}
	if resp.Msg == nil || !resp.Msg.Valid || resp.Msg.UserId == "" {
		return nil, nil
	}
	return &ValidateTokenResult{
		UserID:   resp.Msg.UserId,
		Username: resp.Msg.Username,
		Role:     resp.Msg.Role,
	}, nil
}

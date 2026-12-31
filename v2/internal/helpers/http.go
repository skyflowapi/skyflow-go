package helpers

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/skyflowapi/skyflow-go/common/vaultclient"
	constants "github.com/skyflowapi/skyflow-go/v2/internal/constants"
	"github.com/skyflowapi/skyflow-go/v2/internal/generated/core"
)

// TokenRefreshMargin is how long before a cached bearer token expires a call generates a new one.
const TokenRefreshMargin = constants.TOKEN_REFRESH_MARGIN_SECONDS * time.Second

// WithoutURL returns the error under a *url.Error, which leaves out the request URL: its path
// and query can hold sensitive values. Any other error is returned as it is.
func WithoutURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// UnauthorizedHook wraps client to call onUnauthorized when a response is 401, so the
// cached bearer token the request was sent with isn't used again.
func UnauthorizedHook(client core.HTTPClient, onUnauthorized func()) core.HTTPClient {
	return unauthorizedHook{client: client, onUnauthorized: onUnauthorized}
}

type unauthorizedHook struct {
	client         core.HTTPClient
	onUnauthorized func()
}

func (c unauthorizedHook) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.client.Do(req)
	if resp != nil && resp.StatusCode == http.StatusUnauthorized {
		c.onUnauthorized()
	}
	return resp, err
}

// FinalResponseClient wraps client for the generated API client, which is set to make one
// attempt. It returns a response the generated client would retry (408, 429 or 5xx) as a
// *core.APIError, because the generated client otherwise sleeps before giving up,
// ignoring cancellation. The error's message and headers are the
// ones the generated client would have returned.
func FinalResponseClient(client core.HTTPClient) core.HTTPClient {
	return finalResponseClient{client}
}

type finalResponseClient struct {
	client core.HTTPClient
}

func (c finalResponseClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.client.Do(req)
	if err != nil || !vaultclient.ShouldRetry(resp.StatusCode) {
		return resp, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return nil, core.NewAPIError(resp.StatusCode, resp.Header, errors.New(string(raw)))
}

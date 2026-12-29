package helpers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	cfg "github.com/skyflowapi/skyflow-go/common/config"
	"github.com/skyflowapi/skyflow-go/common/vaultclient"
	constants "github.com/skyflowapi/skyflow-go/v2/internal/constants"
	"github.com/skyflowapi/skyflow-go/v2/internal/generated/core"
	common "github.com/skyflowapi/skyflow-go/v2/utils/common"
)

// DefaultCallTimeout bounds a vault or connection call, response body included, whose
// context has no deadline and whose client sets no Timeout. A variable so tests can
// shorten it.
var DefaultCallTimeout = constants.DEFAULT_TIMEOUT_SECONDS * time.Second

// TokenRefreshMargin is how long before a cached bearer token expires a call generates a new one.
const TokenRefreshMargin = constants.TOKEN_REFRESH_MARGIN_SECONDS * time.Second

// maxRedirects is how many redirects a call follows, as many as http.Client's default.
const maxRedirects = 10

// WithCallTimeout returns the context a vault or connection call runs in, bearer token
// included: ctx, bounded by the client's Timeout, else DefaultCallTimeout, unless ctx already
// has a deadline. A nil ctx is returned as it is, so the call fails as it always did.
func WithCallTimeout(ctx context.Context, c common.HttpConfig) (context.Context, context.CancelFunc) {
	if ctx == nil {
		return ctx, func() {}
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultCallTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

// WithoutURL returns the error under a *url.Error, which leaves out the request URL: its path
// and query can hold sensitive values. Any other error is returned as it is.
func WithoutURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// CommonHttpConfig is v2's client-level HttpConfig as the shared common/config type, for
// the Detect calls. Its retry fields stay unset: v2 has no retry settings.
func CommonHttpConfig(c common.HttpConfig) cfg.HttpConfig {
	return cfg.HttpConfig{
		Timeout:        c.Timeout,
		ConnectTimeout: c.ConnectTimeout,
		ReadTimeout:    c.ReadTimeout,
		WriteTimeout:   c.WriteTimeout,
	}
}

// CallClient sends vault and connection calls. Each call is made once, without retries.
type CallClient struct {
	// timeout bounds a call whose context has no deadline; zero means DefaultCallTimeout.
	timeout time.Duration
	// client sends the calls; nil means http.DefaultClient, read at each call.
	client *http.Client
}

// NewCallClient returns the client for vault and connection calls with the client-level
// HttpConfig. With no per-attempt timeout set, calls are sent with http.DefaultClient, so
// the settings an application gives it keep applying. Setting ConnectTimeout, ReadTimeout
// or WriteTimeout needs a transport of the SDK's own, built from http.DefaultTransport's
// settings.
func NewCallClient(c common.HttpConfig) CallClient {
	client := CallClient{timeout: c.Timeout}
	if c.ConnectTimeout > 0 || c.ReadTimeout > 0 || c.WriteTimeout > 0 {
		perAttempt := cfg.HttpConfig{ConnectTimeout: c.ConnectTimeout, ReadTimeout: c.ReadTimeout, WriteTimeout: c.WriteTimeout}
		client.client = vaultclient.NewHTTPClient(vaultclient.ResolveHttpConfig(perAttempt, cfg.HttpConfig{}, vaultclient.HttpDefaults{}))
	}
	return client
}

// Do sends req. A request whose context has no deadline is bounded by the client's
// Timeout, else DefaultCallTimeout, until its body is closed; a deadline the caller set is
// kept as it is, whether shorter or longer. Redirects are followed only to https URLs on the
// request's own host: a redirect elsewhere is returned as the response, so the credentials
// and data of the request never reach another host or travel unencrypted.
func (c CallClient) Do(req *http.Request) (*http.Response, error) {
	client := c.client
	if client == nil {
		client = http.DefaultClient
	}
	client = sameHostRedirects(client)
	if _, hasDeadline := req.Context().Deadline(); hasDeadline {
		return client.Do(req)
	}
	timeout := c.timeout
	if timeout <= 0 {
		timeout = DefaultCallTimeout
	}
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil || resp == nil || resp.Body == nil {
		cancel()
		return resp, err
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// sameHostRedirects returns a copy of client that follows a redirect only to an https URL
// on the host of the first request, then by client's own redirect policy.
func sameHostRedirects(client *http.Client) *http.Client {
	bounded := *client
	policy := client.CheckRedirect
	bounded.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != constants.SECURE_SCHEME || req.URL.Host != via[0].URL.Host {
			return http.ErrUseLastResponse
		}
		if policy != nil {
			return policy(req, via)
		}
		if len(via) >= maxRedirects {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &bounded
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

// cancelOnClose releases a response's deadline when its body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// FinalResponseClient wraps client for the generated API client, which is set to make one
// attempt. It returns a response the generated client would retry (408, 429 or 5xx) as a
// *core.APIError, because the generated client otherwise sleeps before giving up: outside
// the call's timeout and ignoring cancellation. The error's message and headers are the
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

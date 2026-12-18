package helpers

import (
	"errors"
	"io"
	"net/http"
	"time"

	cfg "github.com/skyflowapi/skyflow-go/common/config"
	"github.com/skyflowapi/skyflow-go/common/vaultclient"
	constants "github.com/skyflowapi/skyflow-go/v2/internal/constants"
	"github.com/skyflowapi/skyflow-go/v2/internal/generated/core"
	common "github.com/skyflowapi/skyflow-go/v2/utils/common"
)

// callDefaults apply to vault and connection calls when neither the vault config nor the
// client's HttpConfig sets a timeout. These calls are never retried: a repeated insert or
// connection call could act twice.
var callDefaults = vaultclient.HttpDefaults{
	Timeout: constants.DEFAULT_TIMEOUT_SECONDS * time.Second,
}

// CommonHttpConfig is v2's client-level HttpConfig as the shared common/config type. Its
// retry fields stay unset: v2 has no retry settings.
func CommonHttpConfig(c common.HttpConfig) cfg.HttpConfig {
	return cfg.HttpConfig{
		Timeout:        c.Timeout,
		ConnectTimeout: c.ConnectTimeout,
		ReadTimeout:    c.ReadTimeout,
		WriteTimeout:   c.WriteTimeout,
	}
}

// VaultHttpConfig returns the timeouts set on a vault config.
func VaultHttpConfig(c common.VaultConfig) common.HttpConfig {
	return common.HttpConfig{
		Timeout:        c.Timeout,
		ConnectTimeout: c.ConnectTimeout,
		ReadTimeout:    c.ReadTimeout,
		WriteTimeout:   c.WriteTimeout,
	}
}

// KeepUnsetTimeouts sets each timeout that updated leaves at zero to its value in current,
// so an update changes only the timeouts it sets.
func KeepUnsetTimeouts(updated *common.VaultConfig, current common.VaultConfig) {
	if updated.Timeout == 0 {
		updated.Timeout = current.Timeout
	}
	if updated.ConnectTimeout == 0 {
		updated.ConnectTimeout = current.ConnectTimeout
	}
	if updated.ReadTimeout == 0 {
		updated.ReadTimeout = current.ReadTimeout
	}
	if updated.WriteTimeout == 0 {
		updated.WriteTimeout = current.WriteTimeout
	}
}

// NewHTTPClient builds the client for one vault or connection call. Each timeout comes
// from vault, then client, then the SDK default; a connection call passes an empty vault.
// The call is made once, without retries.
func NewHTTPClient(vault, client common.HttpConfig) *http.Client {
	return vaultclient.NewHTTPClient(vaultclient.ResolveHttpConfig(CommonHttpConfig(vault), CommonHttpConfig(client), callDefaults))
}

// FinalResponseClient wraps client for the generated API client, which is set to make one
// attempt. It returns a response the generated client would retry (408, 429 or 5xx) as a
// *core.APIError, because the generated client otherwise sleeps before giving up: outside
// the call's timeout and ignoring cancellation. The error's message and headers are the
// ones the generated client would have returned.
func FinalResponseClient(client *http.Client) core.HTTPClient {
	return finalResponseClient{client}
}

type finalResponseClient struct {
	client *http.Client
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

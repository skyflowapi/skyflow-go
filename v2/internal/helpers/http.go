package helpers

import (
	"net/http"
	"time"

	cfg "github.com/skyflowapi/skyflow-go/common/config"
	"github.com/skyflowapi/skyflow-go/common/vaultclient"
	constants "github.com/skyflowapi/skyflow-go/v2/internal/constants"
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

package helpers_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	cfg "github.com/skyflowapi/skyflow-go/common/config"
	"github.com/skyflowapi/skyflow-go/v2/internal/helpers"
	"github.com/skyflowapi/skyflow-go/v2/utils/common"
)

var _ = Describe("HTTP timeouts", func() {
	It("bounds a vault or connection call at 60 seconds by default", func() {
		Expect(helpers.NewHTTPClient(common.HttpConfig{}, common.HttpConfig{}).Timeout).To(Equal(60 * time.Second))
	})

	It("takes the vault's Timeout, then the client's", func() {
		Expect(helpers.NewHTTPClient(common.HttpConfig{Timeout: 5 * time.Second}, common.HttpConfig{Timeout: 9 * time.Second}).Timeout).To(Equal(5 * time.Second))
		Expect(helpers.NewHTTPClient(common.HttpConfig{}, common.HttpConfig{Timeout: 9 * time.Second}).Timeout).To(Equal(9 * time.Second))
	})

	It("passes a vault config's timeouts to the shared config", func() {
		vault := common.VaultConfig{VaultId: "v", Timeout: 1, ConnectTimeout: 2, ReadTimeout: 3, WriteTimeout: 4}
		Expect(helpers.VaultHttpConfig(vault)).To(Equal(common.HttpConfig{Timeout: 1, ConnectTimeout: 2, ReadTimeout: 3, WriteTimeout: 4}))
		Expect(helpers.CommonVaultConfig(vault).HttpConfig()).To(Equal(cfg.HttpConfig{Timeout: 1, ConnectTimeout: 2, ReadTimeout: 3, WriteTimeout: 4}))
	})

	It("keeps each timeout an update leaves at zero, and takes the ones it sets", func() {
		updated := common.VaultConfig{VaultId: "v", Timeout: 10, ReadTimeout: 30}
		helpers.KeepUnsetTimeouts(&updated, common.VaultConfig{Timeout: 1, ConnectTimeout: 2, ReadTimeout: 3, WriteTimeout: 4})
		Expect(updated).To(Equal(common.VaultConfig{VaultId: "v", Timeout: 10, ConnectTimeout: 2, ReadTimeout: 30, WriteTimeout: 4}))

		unset := common.VaultConfig{VaultId: "v"}
		helpers.KeepUnsetTimeouts(&unset, common.VaultConfig{Timeout: 1, ConnectTimeout: 2, ReadTimeout: 3, WriteTimeout: 4})
		Expect(unset).To(Equal(common.VaultConfig{VaultId: "v", Timeout: 1, ConnectTimeout: 2, ReadTimeout: 3, WriteTimeout: 4}))
	})

	It("leaves the retry settings unset", func() {
		Expect(helpers.CommonHttpConfig(common.HttpConfig{Timeout: 1, ConnectTimeout: 2, ReadTimeout: 3, WriteTimeout: 4})).To(Equal(cfg.HttpConfig{Timeout: 1, ConnectTimeout: 2, ReadTimeout: 3, WriteTimeout: 4}))
	})
})

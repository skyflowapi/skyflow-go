package client

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	cfg "github.com/skyflowapi/skyflow-go/common/config"
	"github.com/skyflowapi/skyflow-go/v2/internal/vault/controller"
	"github.com/skyflowapi/skyflow-go/v2/utils/common"
	"github.com/skyflowapi/skyflow-go/v2/utils/logger"
)

var _ = Describe("Client timeouts", func() {
	httpConfig := common.HttpConfig{Timeout: 5 * time.Second, ConnectTimeout: time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 3 * time.Second}

	It("rejects a negative timeout", func() {
		client, err := NewSkyflow(WithHttpConfig(common.HttpConfig{ReadTimeout: -time.Second}))
		Expect(client).To(BeNil())
		Expect(err).ToNot(BeNil())
		Expect(err.GetMessage()).To(ContainSubstring("must not be negative"))
	})

	It("passes the client's timeouts to vault, connection and Detect calls", func() {
		client, err := NewSkyflow(
			WithVaults(common.VaultConfig{VaultId: "v1", ClusterId: "c1"}),
			WithConnections(common.ConnectionConfig{ConnectionId: "conn", ConnectionUrl: "https://conn.example.com"}),
			WithCredentials(common.Credentials{Token: "token"}),
			WithHttpConfig(httpConfig),
		)
		Expect(err).To(BeNil())

		vault, err := client.Vault("v1")
		Expect(err).To(BeNil())
		Expect(vault.controller.HttpConfig).To(Equal(httpConfig))
		connection, err := client.Connection("conn")
		Expect(err).To(BeNil())
		Expect(connection.controller.HttpConfig).To(Equal(httpConfig))
		detect, err := client.Detect("v1")
		Expect(err).To(BeNil())
		Expect(detect.base.ClientSettings().HttpConfig).To(Equal(cfg.HttpConfig{Timeout: 5 * time.Second, ConnectTimeout: time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 3 * time.Second}))
	})

	It("keeps a vault's timeouts, and updates only the ones an update sets", func() {
		client, err := NewSkyflow(WithVaults(common.VaultConfig{VaultId: "v1", ClusterId: "c1", Timeout: time.Second, ReadTimeout: 2 * time.Second}))
		Expect(err).To(BeNil())
		detect, _ := client.Detect("v1")
		Expect(detect.base.Config().Timeout).To(Equal(time.Second))
		Expect(detect.base.Config().ReadTimeout).To(Equal(2 * time.Second))
		held, _ := client.Vault("v1")

		Expect(client.UpdateVaultConfig(common.VaultConfig{VaultId: "v1", Timeout: 7 * time.Second, WriteTimeout: 8 * time.Second})).To(BeNil())

		config, _ := client.GetVaultConfig("v1")
		Expect(config.Timeout).To(Equal(7 * time.Second))
		Expect(config.ReadTimeout).To(Equal(2 * time.Second))
		Expect(config.WriteTimeout).To(Equal(8 * time.Second))
		Expect(config.ClusterId).To(Equal("c1"))
		// A service obtained before the update sees it on its next call.
		Expect(held.controller.Config.Timeout).To(Equal(7 * time.Second))
		Expect(held.controller.Config.WriteTimeout).To(Equal(8 * time.Second))
		Expect(detect.base.Config().Timeout).To(Equal(7 * time.Second))
		Expect(detect.base.Config().ReadTimeout).To(Equal(2 * time.Second))
		Expect(detect.base.Config().WriteTimeout).To(Equal(8 * time.Second))
		Expect(detect.base.Config().ConnectTimeout).To(BeZero())

		Expect(client.UpdateVaultConfig(common.VaultConfig{VaultId: "v1", ConnectTimeout: 9 * time.Second, ReadTimeout: 10 * time.Second})).To(BeNil())
		Expect(detect.base.Config().ConnectTimeout).To(Equal(9 * time.Second))
		Expect(detect.base.Config().ReadTimeout).To(Equal(10 * time.Second))
		config, _ = client.GetVaultConfig("v1")
		Expect(config.ConnectTimeout).To(Equal(9 * time.Second))
		Expect(config.Timeout).To(Equal(7 * time.Second))
	})

	It("rejects an update with a negative timeout and keeps the stored one", func() {
		client, err := NewSkyflow(WithVaults(common.VaultConfig{VaultId: "v1", ClusterId: "c1", Timeout: time.Second}))
		Expect(err).To(BeNil())
		Expect(client.UpdateVaultConfig(common.VaultConfig{VaultId: "v1", Timeout: -time.Second})).ToNot(BeNil())
		config, _ := client.GetVaultConfig("v1")
		Expect(config.Timeout).To(Equal(time.Second))
	})
})

var _ = Describe("Client shared by goroutines", func() {
	It("serves vaults and connections while configs are added, updated and removed", func() {
		client, err := NewSkyflow(
			WithVaults(common.VaultConfig{VaultId: "v1", ClusterId: "c1"}),
			WithConnections(common.ConnectionConfig{ConnectionId: "conn", ConnectionUrl: "https://conn.example.com"}),
			WithCredentials(common.Credentials{Token: "token"}),
		)
		Expect(err).To(BeNil())

		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(3)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				vault, err := client.Vault("v1")
				Expect(err).To(BeNil())
				Expect(vault.currentController()).ToNot(BeNil())
				connection, err := client.Connection("conn")
				Expect(err).To(BeNil())
				Expect(connection.currentController()).ToNot(BeNil())
				_, err = client.Detect("v1")
				Expect(err).To(BeNil())
				_, err = client.GetVaultConfig("v1")
				Expect(err).To(BeNil())
				_, err = client.GetConnectionConfig("conn")
				Expect(err).To(BeNil())
				_ = client.GetSkyflowCredentials()
				_ = client.GetLoglevel()
			}()
			go func(i int) {
				defer GinkgoRecover()
				defer wg.Done()
				Expect(client.UpdateVaultConfig(common.VaultConfig{VaultId: "v1", ClusterId: "c1", Credentials: common.Credentials{Token: "token"}, Timeout: time.Second})).To(BeNil())
				Expect(client.UpdateConnectionConfig(common.ConnectionConfig{ConnectionId: "conn", ConnectionUrl: "https://conn.example.com"})).To(BeNil())
				Expect(client.UpdateSkyflowCredentials(common.Credentials{Token: "token"})).To(BeNil())
				Expect(client.AddSkyflowCredentials(common.Credentials{Token: "token"})).To(BeNil())
				client.UpdateLogLevel(logger.ERROR)
			}(i)
			go func(i int) {
				defer GinkgoRecover()
				defer wg.Done()
				vaultId := fmt.Sprintf("extra-%d", i)
				connectionId := fmt.Sprintf("extra-conn-%d", i)
				Expect(client.AddVaultConfig(common.VaultConfig{VaultId: vaultId, ClusterId: "c2"})).To(BeNil())
				Expect(client.AddConnectionConfig(common.ConnectionConfig{ConnectionId: connectionId, ConnectionUrl: "https://conn.example.com"})).To(BeNil())
				Expect(client.RemoveVaultConfig(vaultId)).To(BeNil())
				Expect(client.RemoveConnectionConfig(connectionId)).To(BeNil())
			}(i)
		}
		wg.Wait()
	})
})

// unexpiredToken returns an unsigned JWT that expires in an hour. The SDK reads its expiry
// without checking the signature, and the test server accepts any token.
func unexpiredToken() string {
	encode := base64.RawURLEncoding.EncodeToString
	header := encode([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := encode([]byte(fmt.Sprintf(`{"exp":%d}`, time.Now().Add(time.Hour).Unix())))
	return header + "." + payload + ".unsigned"
}

// The real request-client builder, captured before any spec runs. Other specs in this
// package replace controller.CreateRequestClientFunc with mocks and leave them in place.
var realCreateRequestClient = controller.CreateRequestClientFunc

var _ = Describe("Calls through a held service while the client is updated", func() {
	var (
		server           *httptest.Server
		defaultTransport http.RoundTripper
		requests         atomic.Int64
	)
	// Vault and connection calls use http.DefaultTransport, which is swapped for one that
	// trusts the test server's certificate.
	BeforeEach(func() {
		requests.Store(0)
		server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"records":[]}`))
		}))
		defaultTransport = http.DefaultTransport
		http.DefaultTransport = server.Client().Transport
		previousCreateRequestClient := controller.CreateRequestClientFunc
		controller.CreateRequestClientFunc = realCreateRequestClient
		DeferCleanup(func() { controller.CreateRequestClientFunc = previousCreateRequestClient })
	})
	AfterEach(func() {
		http.DefaultTransport = defaultTransport
		server.Close()
	})

	It("keeps each call on one consistent config", func() {
		credentials := common.Credentials{Token: unexpiredToken()}
		client, err := NewSkyflow(
			WithVaults(common.VaultConfig{VaultId: "v1", BaseVaultURL: server.URL, Credentials: credentials}),
			WithConnections(common.ConnectionConfig{ConnectionId: "conn", ConnectionUrl: server.URL + "/conn", Credentials: credentials}),
		)
		Expect(err).To(BeNil())
		vault, err := client.Vault("v1")
		Expect(err).To(BeNil())
		connection, err := client.Connection("conn")
		Expect(err).To(BeNil())
		vaultController := vault.currentController()
		connectionController := connection.currentController()

		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(3)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				_, err := vault.Query(context.Background(), common.QueryRequest{Query: "select * from t"}, common.QueryOptions{})
				Expect(err).To(BeNil())
				_, err = connection.Invoke(context.Background(), common.InvokeConnectionRequest{Method: common.POST, Body: map[string]interface{}{"card": "4111"}})
				Expect(err).To(BeNil())
			}()
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				Expect(client.UpdateVaultConfig(common.VaultConfig{VaultId: "v1", BaseVaultURL: server.URL, Credentials: credentials, Timeout: 30 * time.Second})).To(BeNil())
				Expect(client.UpdateConnectionConfig(common.ConnectionConfig{ConnectionId: "conn", ConnectionUrl: server.URL + "/conn", Credentials: credentials})).To(BeNil())
				config, err := client.GetVaultConfig("v1")
				Expect(err).To(BeNil())
				Expect(config.BaseVaultURL).To(Equal(server.URL))
				connConfig, err := client.GetConnectionConfig("conn")
				Expect(err).To(BeNil())
				Expect(connConfig.ConnectionUrl).To(Equal(server.URL + "/conn"))
			}()
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				again, err := client.Vault("v1")
				Expect(err).To(BeNil())
				Expect(again.currentController()).To(BeIdenticalTo(vaultController))
				againConn, err := client.Connection("conn")
				Expect(err).To(BeNil())
				Expect(againConn.currentController()).To(BeIdenticalTo(connectionController))
			}()
		}
		wg.Wait()
		Expect(requests.Load()).To(Equal(int64(40)))
	})

	It("hands out copies of configs, which don't change the client", func() {
		newContext := func() map[string]interface{} {
			return map[string]interface{}{"user": "a", "nested": map[string]interface{}{"ids": []interface{}{"x"}}}
		}
		credentials := func() common.Credentials {
			return common.Credentials{Token: "token", Roles: []string{"role-a"}, Context: newContext()}
		}
		client, err := NewSkyflow(
			WithVaults(common.VaultConfig{VaultId: "v1", BaseVaultURL: server.URL, Credentials: credentials()}),
			WithConnections(common.ConnectionConfig{ConnectionId: "conn", ConnectionUrl: server.URL, Credentials: credentials()}),
		)
		Expect(err).To(BeNil())

		changeCredentials := func(c *common.Credentials) {
			c.Roles[0] = "role-b"
			ctx := c.Context.(map[string]interface{})
			ctx["user"] = "b"
			nested := ctx["nested"].(map[string]interface{})
			nested["ids"].([]interface{})[0] = "y"
		}
		config, _ := client.GetVaultConfig("v1")
		config.BaseVaultURL = "http://insecure.example.com"
		changeCredentials(&config.Credentials)
		connConfig, _ := client.GetConnectionConfig("conn")
		connConfig.ConnectionUrl = "http://insecure.example.com"
		changeCredentials(&connConfig.Credentials)

		config, _ = client.GetVaultConfig("v1")
		Expect(config.BaseVaultURL).To(Equal(server.URL))
		Expect(config.Credentials).To(Equal(credentials()))
		connConfig, _ = client.GetConnectionConfig("conn")
		Expect(connConfig.ConnectionUrl).To(Equal(server.URL))
		Expect(connConfig.Credentials).To(Equal(credentials()))
	})

	It("copies a credentials context that is not a map as it is", func() {
		Expect(copyContext(nil)).To(BeNil())
		Expect(copyContext(map[string]interface{}(nil))).To(BeNil())
		Expect(copyContext([]interface{}(nil))).To(BeNil())
		for _, value := range []interface{}{"ctx", 42, true} {
			Expect(copyContext(value)).To(Equal(value))
		}
	})

	It("copies a credentials context only up to maxContextDepth levels", func() {
		// A map that contains itself: copying it must stop instead of recursing forever.
		cyclic := map[string]interface{}{}
		cyclic["self"] = cyclic
		copied := copyContext(cyclic).(map[string]interface{})
		Expect(reflect.ValueOf(copied).Pointer()).NotTo(Equal(reflect.ValueOf(cyclic).Pointer()))

		level := copied
		for depth := 1; depth < maxContextDepth; depth++ {
			level = level["self"].(map[string]interface{})
			Expect(reflect.ValueOf(level).Pointer()).NotTo(Equal(reflect.ValueOf(cyclic).Pointer()))
		}
		// Below the limit the original map is shared.
		Expect(reflect.ValueOf(level["self"]).Pointer()).To(Equal(reflect.ValueOf(cyclic).Pointer()))

		// A typed map is not copied: it stays shared with the client.
		typed := map[string]string{"user": "a"}
		Expect(reflect.ValueOf(copyContext(typed)).Pointer()).To(Equal(reflect.ValueOf(typed).Pointer()))
	})

	It("keeps a connection's URL when an update before its first use sets only credentials", func() {
		client, err := NewSkyflow(
			WithConnections(common.ConnectionConfig{ConnectionId: "conn", ConnectionUrl: server.URL, Credentials: common.Credentials{Token: "token"}}),
		)
		Expect(err).To(BeNil())

		Expect(client.UpdateConnectionConfig(common.ConnectionConfig{ConnectionId: "conn", Credentials: common.Credentials{Token: "other"}})).To(BeNil())

		config, _ := client.GetConnectionConfig("conn")
		Expect(config.ConnectionUrl).To(Equal(server.URL))
		Expect(config.Credentials.Token).To(Equal("other"))
		connection, _ := client.Connection("conn")
		_, invokeErr := connection.Invoke(context.Background(), common.InvokeConnectionRequest{Method: common.POST, Body: map[string]interface{}{"card": "4111"}})
		Expect(invokeErr).To(BeNil())
		Expect(requests.Load()).To(Equal(int64(1)))
	})
})

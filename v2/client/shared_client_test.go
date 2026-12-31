package client

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/skyflowapi/skyflow-go/v2/internal/vault/controller"
	"github.com/skyflowapi/skyflow-go/v2/utils/common"
	skyflowError "github.com/skyflowapi/skyflow-go/v2/utils/error"
	"github.com/skyflowapi/skyflow-go/v2/utils/logger"
)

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
				Expect(vault.controller).ToNot(BeNil())
				connection, err := client.Connection("conn")
				Expect(err).To(BeNil())
				Expect(connection.controller).ToNot(BeNil())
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
				Expect(client.UpdateVaultConfig(common.VaultConfig{VaultId: "v1", ClusterId: "c1", Credentials: common.Credentials{Token: "token"}})).To(BeNil())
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

// unexpiredTokenWithSubject is unexpiredToken with a sub claim, so it differs from other tokens
// made in the same second.
func unexpiredTokenWithSubject(subject string) string {
	encode := base64.RawURLEncoding.EncodeToString
	header := encode([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := encode([]byte(fmt.Sprintf(`{"exp":%d,"sub":%q}`, time.Now().Add(time.Hour).Unix(), subject)))
	return header + "." + payload + ".unsigned"
}

// The real request-client builder, captured before any spec runs. Other specs in this
// package replace controller.CreateRequestClientFunc with mocks and leave them in place.
var realCreateRequestClient = controller.CreateRequestClientFunc
var realSetBearerTokenForConnection = controller.SetBearerTokenForConnectionControllerFunc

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
		previousSetBearerToken := controller.SetBearerTokenForConnectionControllerFunc
		controller.SetBearerTokenForConnectionControllerFunc = realSetBearerTokenForConnection
		DeferCleanup(func() { controller.SetBearerTokenForConnectionControllerFunc = previousSetBearerToken })
	})
	AfterEach(func() {
		http.DefaultTransport = defaultTransport
		server.Close()
	})

	// The token endpoint returns a token naming the ctx and scope it was asked for, and the
	// API records which token each call sent.
	DescribeTable("gets a new token when the credentials' context or roles are changed in place",
		func(level string) {
			key, keyErr := rsa.GenerateKey(rand.Reader, 2048)
			Expect(keyErr).To(BeNil())
			pkcs8, keyErr := x509.MarshalPKCS8PrivateKey(key)
			Expect(keyErr).To(BeNil())
			var tokenRequests atomic.Int64
			var sent atomic.Value
			api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if !strings.HasSuffix(r.URL.Path, "/token") {
					sent.Store(r.Header.Get("Authorization") + r.Header.Get("x-skyflow-authorization"))
					_, _ = w.Write([]byte(`{"records":[]}`))
					return
				}
				tokenRequests.Add(1)
				var body map[string]string
				_ = json.NewDecoder(r.Body).Decode(&body)
				claims, _ := base64.RawURLEncoding.DecodeString(strings.Split(body["assertion"], ".")[1])
				var claim struct{ Ctx map[string]string }
				_ = json.Unmarshal(claims, &claim)
				_, _ = fmt.Fprintf(w, `{"accessToken":%q,"tokenType":"Bearer"}`, unexpiredTokenWithSubject(claim.Ctx["user"]+body["scope"]))
			}))
			defer api.Close()
			http.DefaultTransport = api.Client().Transport
			subject := func() string {
				payload, _ := base64.RawURLEncoding.DecodeString(strings.Split(sent.Load().(string), ".")[1])
				var claim struct{ Sub string }
				_ = json.Unmarshal(payload, &claim)
				return claim.Sub
			}

			raw, _ := json.Marshal(map[string]string{
				"clientID": "c", "keyID": "k", "tokenURI": api.URL + "/token",
				"privateKey": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})),
			})
			user, roles := map[string]interface{}{"user": "alice"}, []string{"role-a"}
			credentials := common.Credentials{CredentialsString: string(raw), Context: user, Roles: roles}
			vaultConfig := common.VaultConfig{VaultId: "v1", BaseVaultUrl: api.URL}
			connectionConfig := common.ConnectionConfig{ConnectionId: "conn", ConnectionUrl: api.URL + "/conn"}
			options := []Option{}
			if level == "client" {
				options = append(options, WithCredentials(credentials))
			} else {
				vaultConfig.Credentials, connectionConfig.Credentials = credentials, credentials
			}
			client, err := NewSkyflow(append(options, WithVaults(vaultConfig), WithConnections(connectionConfig))...)
			Expect(err).To(BeNil())
			call := func() {
				GinkgoHelper()
				vault, err := client.Vault("v1")
				Expect(err).To(BeNil())
				_, err = vault.Query(context.Background(), common.QueryRequest{Query: "select * from t"}, common.QueryOptions{})
				Expect(err).To(BeNil())
				vaultSubject := subject()
				connection, err := client.Connection("conn")
				Expect(err).To(BeNil())
				_, err = connection.Invoke(context.Background(), common.InvokeConnectionRequest{Method: common.POST, Body: map[string]interface{}{"a": "b"}})
				Expect(err).To(BeNil())
				Expect(vaultSubject).To(Equal(subject()))
			}

			call()
			Expect(subject()).To(Equal("alice role:role-a"))
			call()
			Expect(tokenRequests.Load()).To(Equal(int64(2)), "unchanged credentials reuse the tokens")

			user["user"] = "bob"
			call()
			Expect(subject()).To(Equal("bob role:role-a"))

			roles[0] = "role-b"
			call()
			Expect(subject()).To(Equal("bob role:role-b"))
			Expect(tokenRequests.Load()).To(Equal(int64(6)))
		},
		Entry("client credentials", "client"),
		Entry("vault and connection credentials", "config"),
	)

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
		vaultController := vault.controller
		connectionController := connection.controller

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
				Expect(client.UpdateVaultConfig(common.VaultConfig{VaultId: "v1", BaseVaultURL: server.URL, Credentials: credentials})).To(BeNil())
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
				Expect(again.controller).To(BeIdenticalTo(vaultController))
				againConn, err := client.Connection("conn")
				Expect(err).To(BeNil())
				Expect(againConn.controller).To(BeIdenticalTo(connectionController))
			}()
		}
		wg.Wait()
		Expect(requests.Load()).To(Equal(int64(40)))
	})

	It("shares the cached token across calls of Vault and Connection", func() {
		fresh := unexpiredToken()
		client, err := NewSkyflow(
			WithVaults(common.VaultConfig{VaultId: "v1", BaseVaultURL: server.URL}),
			WithConnections(common.ConnectionConfig{ConnectionId: "conn", ConnectionUrl: server.URL + "/conn"}),
			WithCredentials(common.Credentials{Token: fresh}),
		)
		Expect(err).To(BeNil())
		query := func() {
			vault, err := client.Vault("v1")
			Expect(err).To(BeNil())
			_, err = vault.Query(context.Background(), common.QueryRequest{Query: "select * from t"}, common.QueryOptions{})
			Expect(err).To(BeNil())
		}
		invoke := func() {
			connection, err := client.Connection("conn")
			Expect(err).To(BeNil())
			_, err = connection.Invoke(context.Background(), common.InvokeConnectionRequest{Method: common.POST, Body: map[string]interface{}{"card": "4111"}})
			Expect(err).To(BeNil())
		}
		vault, err := client.Vault("v1")
		Expect(err).To(BeNil())
		connection, err := client.Connection("conn")
		Expect(err).To(BeNil())
		callHeld := func() {
			_, err := vault.Query(context.Background(), common.QueryRequest{Query: "select * from t"}, common.QueryOptions{})
			Expect(err).To(BeNil())
			_, err = connection.Invoke(context.Background(), common.InvokeConnectionRequest{Method: common.POST, Body: map[string]interface{}{"card": "4111"}})
			Expect(err).To(BeNil())
		}
		callHeld()
		vaultController := vault.controller
		connectionController := connection.controller
		Expect(vaultController.Token).To(Equal(fresh))
		Expect(connectionController.Token).To(Equal(fresh))

		// Calls through a held service reuse the cached token.
		cached := unexpiredTokenWithSubject("cached")
		vaultController.Token = cached
		connectionController.Token = cached
		callHeld()
		Expect(vaultController.Token).To(Equal(cached))
		Expect(connectionController.Token).To(Equal(cached))

		// A new call of Vault or Connection keeps it, so steady traffic doesn't keep
		// invalidating the token and queueing calls behind new token requests.
		query()
		invoke()
		Expect(vaultController.Token).To(Equal(cached))
		Expect(connectionController.Token).To(Equal(cached))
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

var _ = Describe("Client updates while a controller is busy", func() {
	It("keeps the client usable while an update waits for a token request", func() {
		started := make(chan struct{})
		release := make(chan struct{})
		previous := controller.CreateRequestClientFunc
		controller.CreateRequestClientFunc = func(v *controller.VaultController, _ map[common.CustomHeaderKey]string) *skyflowError.SkyflowError {
			close(started)
			<-release
			return skyflowError.NewSkyflowError(skyflowError.INVALID_INPUT_CODE, "stopped")
		}
		DeferCleanup(func() { controller.CreateRequestClientFunc = previous })

		client, err := NewSkyflow(
			WithVaults(common.VaultConfig{VaultId: "v1", ClusterId: "c1"}),
			WithConnections(common.ConnectionConfig{ConnectionId: "conn", ConnectionUrl: "https://conn.example.com"}),
			WithCredentials(common.Credentials{Token: "token"}),
		)
		Expect(err).To(BeNil())
		_, err = client.Connection("conn")
		Expect(err).To(BeNil())
		vault, err := client.Vault("v1")
		Expect(err).To(BeNil())

		// A call holds the vault controller's lock while it prepares its token.
		callDone := make(chan struct{})
		go func() {
			defer close(callDone)
			_, _ = vault.Query(context.Background(), common.QueryRequest{Query: "select * from t"}, common.QueryOptions{})
		}()
		<-started

		// These updates wait for that lock, without holding the client's.
		updatesDone := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(updatesDone)
			Expect(client.UpdateSkyflowCredentials(common.Credentials{Token: "token-new"})).To(BeNil())
			Expect(client.UpdateVaultConfig(common.VaultConfig{VaultId: "v1", ClusterId: "c2"})).To(BeNil())
		}()

		usable := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(usable)
			_, err := client.Vault("v1")
			Expect(err).To(BeNil())
			_, err = client.Detect("v1")
			Expect(err).To(BeNil())
			_, err = client.GetVaultConfig("v1")
			Expect(err).To(BeNil())
			Expect(client.GetLoglevel()).ToNot(BeNil())
			Expect(client.GetSkyflowCredentials()).ToNot(BeNil())
		}()
		Eventually(usable, 5*time.Second).Should(BeClosed())
		Consistently(updatesDone, 100*time.Millisecond).ShouldNot(BeClosed())

		close(release)
		Eventually(callDone, 5*time.Second).Should(BeClosed())
		Eventually(updatesDone, 5*time.Second).Should(BeClosed())

		Expect(client.GetSkyflowCredentials().Token).To(Equal("token-new"))
		config, _ := client.GetVaultConfig("v1")
		Expect(config.ClusterId).To(Equal("c2"))
		held := vault.controller
		Expect(held.CommonCreds.Token).To(Equal("token-new"))
		Expect(held.Config.ClusterId).To(Equal("c2"))
		Expect(client.connectionServices["conn"].controller.CommonCreds.Token).To(Equal("token-new"))
	})

	It("hands out a copy of the client credentials, which doesn't change the client", func() {
		empty, err := NewSkyflow()
		Expect(err).To(BeNil())
		Expect(empty.GetSkyflowCredentials()).To(BeNil())

		client, err := NewSkyflow(WithCredentials(common.Credentials{Token: "token", Roles: []string{"role-a"}, Context: map[string]interface{}{"user": "a"}}))
		Expect(err).To(BeNil())
		credentials := client.GetSkyflowCredentials()
		credentials.Token = "changed"
		credentials.Roles[0] = "role-b"
		credentials.Context.(map[string]interface{})["user"] = "b"

		Expect(*client.GetSkyflowCredentials()).To(Equal(common.Credentials{Token: "token", Roles: []string{"role-a"}, Context: map[string]interface{}{"user": "a"}}))
	})
})

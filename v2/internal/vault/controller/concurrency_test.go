package controller_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/skyflowapi/skyflow-go/v2/internal/helpers"
	. "github.com/skyflowapi/skyflow-go/v2/internal/vault/controller"
	. "github.com/skyflowapi/skyflow-go/v2/utils/common"
	skyflowError "github.com/skyflowapi/skyflow-go/v2/utils/error"
)

// echoServer answers a query with the x-request-id the call was sent with, so a test can
// tell whether each call went out with its own headers.
func echoServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"records":[{"fields":{"echo":%q}}]}`, r.Header.Get("x-request-id"))
	}))
}

// slowServer answers after delay, or as soon as the caller gives up. Tests give it a
// delay far longer than their bound, so only the timeout under test can end a call in time.
func slowServer(delay time.Duration) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server only notices that the caller hung up once the body has been read.
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(delay):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"records":[]}`))
		case <-r.Context().Done():
		}
	}))
}

var _ = Describe("VaultController shared by concurrent calls", func() {
	var original func(*VaultController, map[CustomHeaderKey]string) *skyflowError.SkyflowError
	query := QueryRequest{Query: "SELECT * FROM persons"}

	BeforeEach(func() {
		original = CreateRequestClientFunc
		CreateRequestClientFunc = CreateRequestClient
	})
	AfterEach(func() {
		CreateRequestClientFunc = original
	})

	It("sends each call with its own headers while the config is updated", func() {
		server := echoServer()
		defer server.Close()
		vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID", BaseVaultUrl: server.URL, Credentials: Credentials{ApiKey: "sky-token"}}}

		const calls = 40
		var wg sync.WaitGroup
		for i := 0; i < calls; i++ {
			wg.Add(1)
			go func(i int) {
				defer GinkgoRecover()
				defer wg.Done()
				id := fmt.Sprintf("call-%d", i)
				res, err := vault.Query(context.Background(), query, QueryOptions{CustomHeaders: map[CustomHeaderKey]string{RequestIdHeader: id}})
				Expect(err).To(BeNil())
				Expect(res.Fields).To(HaveLen(1))
				Expect(res.Fields[0]["echo"]).To(Equal(id))
			}(i)
		}
		for i := 0; i < calls; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				vault.SetCommonCredentials(&Credentials{ApiKey: "sky-token"})
				vault.ApplyConfigUpdate(VaultConfig{VaultId: "vaultID", BaseVaultUrl: server.URL, Credentials: Credentials{ApiKey: "sky-token"}})
			}()
		}
		wg.Wait()
	})

	It("drops the cached token when the credentials change", func() {
		vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID"}, Token: "old", ApiKey: "old-key"}
		vault.SetCommonCredentials(&Credentials{ApiKey: "new"})
		Expect(vault.Token).To(BeEmpty())
		Expect(vault.ApiKey).To(BeEmpty())
		Expect(vault.CommonCreds.ApiKey).To(Equal("new"))

		vault.Token, vault.ApiKey = "old", "old-key"
		vault.ApplyConfigUpdate(VaultConfig{VaultId: "vaultID", Credentials: Credentials{ApiKey: "vault-key"}})
		Expect(vault.Token).To(BeEmpty())
		Expect(vault.ApiKey).To(BeEmpty())
		Expect(vault.Config.Credentials.ApiKey).To(Equal("vault-key"))
	})

	It("applies only the fields an update sets, except Env", func() {
		vault := &VaultController{Config: &VaultConfig{
			VaultId: "vaultID", ClusterId: "c1", BaseVaultUrl: "https://one.example.com", Env: SANDBOX,
			Credentials: Credentials{ApiKey: "key"},
		}, Token: "kept"}

		vault.ApplyConfigUpdate(VaultConfig{VaultId: "vaultID"})
		Expect(*vault.Config).To(Equal(VaultConfig{
			VaultId: "vaultID", ClusterId: "c1", BaseVaultUrl: "https://one.example.com", Env: PROD,
			Credentials: Credentials{ApiKey: "key"},
		}))
		Expect(vault.Token).To(Equal("kept"))

		vault.ApplyConfigUpdate(VaultConfig{VaultId: "vaultID", ClusterId: "c2"})
		Expect(vault.Config.ClusterId).To(Equal("c2"))
		Expect(vault.Config.BaseVaultUrl).To(BeEmpty())

		vault.ApplyConfigUpdate(VaultConfig{VaultId: "vaultID", BaseVaultURL: "https://two.example.com"}) //nolint:staticcheck // the deprecated field is still honoured
		Expect(vault.Config.BaseVaultURL).To(Equal("https://two.example.com"))                            //nolint:staticcheck // the deprecated field is still honoured
		Expect(vault.Config.BaseVaultUrl).To(BeEmpty())
	})

	Describe("the default timeout", func() {
		var server *httptest.Server
		var previousTimeout time.Duration
		BeforeEach(func() {
			server = slowServer(time.Minute)
			previousTimeout = helpers.DefaultCallTimeout
			helpers.DefaultCallTimeout = 50 * time.Millisecond
		})
		AfterEach(func() {
			helpers.DefaultCallTimeout = previousTimeout
			server.Close()
		})

		It("bounds a call whose context has no deadline, with the code such a failure always had", func() {
			vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID", BaseVaultUrl: server.URL, Credentials: Credentials{ApiKey: "sky-token"}}}
			start := time.Now()
			_, err := vault.Query(context.Background(), query, QueryOptions{})
			Expect(err).ToNot(BeNil())
			Expect(err.GetHttpCode()).To(Equal(string(skyflowError.INVALID_INPUT_CODE)))
			Expect(time.Since(start)).To(BeNumerically("<", 10*time.Second))
		})

		It("bounds a call with the client's Timeout instead of the default", func() {
			helpers.DefaultCallTimeout = time.Minute
			vault := &VaultController{
				Config:     &VaultConfig{VaultId: "vaultID", BaseVaultUrl: server.URL, Credentials: Credentials{ApiKey: "sky-token"}},
				HttpConfig: HttpConfig{Timeout: 50 * time.Millisecond},
			}
			start := time.Now()
			_, err := vault.Query(context.Background(), query, QueryOptions{})
			Expect(err).ToNot(BeNil())
			Expect(time.Since(start)).To(BeNumerically("<", 10*time.Second))
		})

		It("leaves a call with its caller's deadline instead", func() {
			vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID", BaseVaultUrl: server.URL, Credentials: Credentials{ApiKey: "sky-token"}}}
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			start := time.Now()
			_, err := vault.Query(ctx, query, QueryOptions{})
			Expect(err).ToNot(BeNil())
			Expect(time.Since(start)).To(BeNumerically(">=", 250*time.Millisecond))
		})
	})

	// The vault calls make one attempt. An error response the generated client would retry
	// (408, 429, 5xx) returns at once, with the same error as one it doesn't retry (400).
	DescribeTable("an error response returns at once with the server's error",
		func(status int, httpStatus string) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Request-Id", "req-1")
				w.WriteHeader(status)
				_, _ = fmt.Fprintf(w, `{"error":{"grpc_code":14,"http_code":%d,"http_status":%q,"message":"try later","details":[]}}`, status, httpStatus)
			}))
			defer server.Close()
			vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID", BaseVaultUrl: server.URL, Credentials: Credentials{ApiKey: "sky-token"}}}

			start := time.Now()
			_, err := vault.Query(context.Background(), query, QueryOptions{})
			Expect(time.Since(start)).To(BeNumerically("<", 400*time.Millisecond))
			Expect(err).ToNot(BeNil())
			Expect(err.GetMessage()).To(Equal("Message: try later"))
			Expect(err.GetHttpCode()).To(Equal(fmt.Sprint(status)))
			Expect(err.GetHttpStatusCode()).To(Equal(httpStatus))
			Expect(err.GetRequestId()).To(Equal("req-1"))
		},
		Entry("503", http.StatusServiceUnavailable, "Service Unavailable"),
		Entry("500", http.StatusInternalServerError, "Internal Server Error"),
		Entry("429", http.StatusTooManyRequests, "Too Many Requests"),
		Entry("400, not retried", http.StatusBadRequest, "Bad Request"),
	)
})

var _ = Describe("ConnectionController shared by concurrent calls", func() {
	var original func(*ConnectionController) *skyflowError.SkyflowError
	request := InvokeConnectionRequest{Method: POST, Body: map[string]interface{}{"data": "test"}}

	BeforeEach(func() {
		original = SetBearerTokenForConnectionControllerFunc
		SetBearerTokenForConnectionControllerFunc = func(v *ConnectionController) *skyflowError.SkyflowError {
			v.Token = "token"
			return nil
		}
	})
	AfterEach(func() {
		SetBearerTokenForConnectionControllerFunc = original
	})

	It("reads the token and URL safely while the config is updated", func() {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer server.Close()
		connection := &ConnectionController{Config: &ConnectionConfig{ConnectionId: "conn", ConnectionUrl: server.URL + "/a"}}

		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(2)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				_, err := connection.Invoke(context.Background(), request)
				Expect(err).To(BeNil())
			}()
			go func() {
				defer wg.Done()
				connection.SetCommonCredentials(&Credentials{ApiKey: "sky-token"})
				connection.ApplyConfigUpdate(ConnectionConfig{ConnectionId: "conn", ConnectionUrl: server.URL + "/b", Credentials: Credentials{Token: "t"}})
			}()
		}
		wg.Wait()
		Expect(connection.Config.ConnectionUrl).To(Equal(server.URL + "/b"))
	})

	It("sends the API key when one is set, else the token", func() {
		var got string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.Header.Get("x-skyflow-authorization")
			_, _ = w.Write([]byte(`{}`))
		}))
		defer server.Close()
		connection := &ConnectionController{Config: &ConnectionConfig{ConnectionId: "conn", ConnectionUrl: server.URL}, ApiKey: "key"}
		_, err := connection.Invoke(context.Background(), request)
		Expect(err).To(BeNil())
		Expect(got).To(Equal("key"))

		connection.ApiKey = ""
		_, err = connection.Invoke(context.Background(), request)
		Expect(err).To(BeNil())
		Expect(got).To(Equal("token"))
	})

	It("keeps the URL and credentials an update leaves unset", func() {
		connection := &ConnectionController{Config: &ConnectionConfig{ConnectionId: "conn", ConnectionUrl: "https://one.example.com", Credentials: Credentials{ApiKey: "key"}}, Token: "kept"}
		connection.ApplyConfigUpdate(ConnectionConfig{ConnectionId: "conn"})
		Expect(connection.Config.ConnectionUrl).To(Equal("https://one.example.com"))
		Expect(connection.Config.Credentials.ApiKey).To(Equal("key"))
		Expect(connection.Token).To(Equal("kept"))
	})

	It("bounds a call with the client's Timeout", func() {
		server := slowServer(time.Minute)
		defer server.Close()
		connection := &ConnectionController{
			Config:     &ConnectionConfig{ConnectionId: "conn", ConnectionUrl: server.URL},
			HttpConfig: HttpConfig{Timeout: 50 * time.Millisecond},
		}
		start := time.Now()
		_, err := connection.Invoke(context.Background(), request)
		Expect(err).ToNot(BeNil())
		Expect(time.Since(start)).To(BeNumerically("<", 10*time.Second))
	})

	It("bounds a call with the default timeout", func() {
		server := slowServer(time.Minute)
		defer server.Close()
		previousTimeout := helpers.DefaultCallTimeout
		helpers.DefaultCallTimeout = 50 * time.Millisecond
		defer func() { helpers.DefaultCallTimeout = previousTimeout }()
		connection := &ConnectionController{Config: &ConnectionConfig{ConnectionId: "conn", ConnectionUrl: server.URL}}
		start := time.Now()
		_, err := connection.Invoke(context.Background(), request)
		Expect(err).ToNot(BeNil())
		Expect(time.Since(start)).To(BeNumerically("<", 10*time.Second))
	})
})

var _ = Describe("Token preparation with the call's context", func() {
	query := QueryRequest{Query: "SELECT * FROM persons"}
	invoke := InvokeConnectionRequest{Method: POST, Body: map[string]interface{}{"data": "test"}}
	var originalVault func(*VaultController, map[CustomHeaderKey]string) *skyflowError.SkyflowError
	var originalConnection func(*ConnectionController) *skyflowError.SkyflowError
	var release chan struct{}
	var started chan struct{}
	var requests atomic.Int64

	BeforeEach(func() {
		originalVault = CreateRequestClientFunc
		originalConnection = SetBearerTokenForConnectionControllerFunc
		release = make(chan struct{})
		started = make(chan struct{}, 10)
		requests.Store(0)
		// A token request that waits until the test releases it.
		CreateRequestClientFunc = func(v *VaultController, headers map[CustomHeaderKey]string) *skyflowError.SkyflowError {
			requests.Add(1)
			started <- struct{}{}
			<-release
			return CreateRequestClient(v, headers)
		}
		SetBearerTokenForConnectionControllerFunc = func(v *ConnectionController) *skyflowError.SkyflowError {
			requests.Add(1)
			started <- struct{}{}
			<-release
			v.Token = "token"
			return nil
		}
	})
	AfterEach(func() {
		CreateRequestClientFunc = originalVault
		SetBearerTokenForConnectionControllerFunc = originalConnection
	})

	expectCancelled := func(err *skyflowError.SkyflowError) {
		Expect(err).ToNot(BeNil())
		Expect(err.GetHttpCode()).To(Equal(string(skyflowError.INVALID_INPUT_CODE)))
		Expect(err.GetMessage()).To(ContainSubstring(skyflowError.BEARER_TOKEN_CANCELLED))
	}

	It("lets a vault call waiting for the token give up when its context ends", func() {
		server := echoServer()
		defer server.Close()
		vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID", BaseVaultUrl: server.URL, Credentials: Credentials{ApiKey: "sky-token"}}}

		first := make(chan *skyflowError.SkyflowError, 1)
		go func() {
			_, err := vault.Query(context.Background(), query, QueryOptions{})
			first <- err
		}()
		<-started

		// Waits for the lock the first call holds.
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := vault.Query(ctx, query, QueryOptions{})
		expectCancelled(err)
		Expect(time.Since(start)).To(BeNumerically("<", 10*time.Second))

		// An ended context never starts a token request.
		_, err = vault.Query(ctx, query, QueryOptions{})
		expectCancelled(err)
		Expect(requests.Load()).To(Equal(int64(1)))

		close(release)
		Expect(<-first).To(BeNil())
	})

	It("returns an error, not a panic, for a vault call with a nil context", func() {
		close(release)
		vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID", BaseVaultUrl: "https://example.com", Credentials: Credentials{ApiKey: "sky-token"}}}
		var ctx context.Context
		_, err := vault.Query(ctx, query, QueryOptions{})
		Expect(err).ToNot(BeNil())
		// The request itself refuses the nil context, as it did before the lock.
		Expect(err.GetMessage()).To(ContainSubstring("nil Context"))
		Expect(err.GetMessage()).NotTo(ContainSubstring(skyflowError.BEARER_TOKEN_CANCELLED))
	})

	It("returns a panic while preparing a call as an error, and frees the lock", func() {
		close(release)
		server := echoServer()
		defer server.Close()
		vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID", BaseVaultUrl: server.URL, Credentials: Credentials{ApiKey: "sky-token"}}}
		panicking := true
		CreateRequestClientFunc = func(v *VaultController, headers map[CustomHeaderKey]string) *skyflowError.SkyflowError {
			if panicking {
				panic("token request failed")
			}
			return CreateRequestClient(v, headers)
		}

		_, err := vault.Query(context.Background(), query, QueryOptions{})
		Expect(err).ToNot(BeNil())
		Expect(err.GetCode()).To(ContainSubstring(string(skyflowError.SERVER)))
		Expect(err.GetMessage()).To(ContainSubstring("token request failed"))

		panicking = false
		_, err = vault.Query(context.Background(), query, QueryOptions{})
		Expect(err).To(BeNil())
	})

	It("gives the token request its own copy of the call's headers", func() {
		server := echoServer()
		defer server.Close()
		vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID", BaseVaultUrl: server.URL, Credentials: Credentials{ApiKey: "sky-token"}}}
		headers := map[CustomHeaderKey]string{RequestIdHeader: "original"}
		seen := make(chan string, 1)
		CreateRequestClientFunc = func(v *VaultController, got map[CustomHeaderKey]string) *skyflowError.SkyflowError {
			started <- struct{}{}
			<-release
			if id, ok := got[RequestIdHeader]; ok {
				seen <- id
			}
			return CreateRequestClient(v, got)
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan *skyflowError.SkyflowError, 1)
		go func() {
			_, err := vault.Query(ctx, query, QueryOptions{CustomHeaders: headers})
			done <- err
		}()
		<-started
		cancel()
		expectCancelled(<-done)

		// The caller changes its map once its call has returned; the request still being
		// prepared doesn't see it.
		headers[RequestIdHeader] = "changed"
		close(release)
		res, err := vault.Query(context.Background(), query, QueryOptions{})
		Expect(err).To(BeNil())
		Expect(res).NotTo(BeNil())
		Expect(<-seen).To(Equal("original"))
	})

	It("lets a vault call give up during its own token request, and frees the lock after", func() {
		server := echoServer()
		defer server.Close()
		vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID", BaseVaultUrl: server.URL, Credentials: Credentials{ApiKey: "sky-token"}}}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan *skyflowError.SkyflowError, 1)
		go func() {
			_, err := vault.Query(ctx, query, QueryOptions{})
			done <- err
		}()
		<-started
		cancel()
		expectCancelled(<-done)

		close(release)
		_, err := vault.Query(context.Background(), query, QueryOptions{})
		Expect(err).To(BeNil())
	})

	It("lets a connection call give up during its token request, and frees the lock after", func() {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer server.Close()
		connection := &ConnectionController{Config: &ConnectionConfig{ConnectionId: "conn", ConnectionUrl: server.URL}}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan *skyflowError.SkyflowError, 1)
		go func() {
			_, err := connection.Invoke(ctx, invoke)
			done <- err
		}()
		<-started
		cancel()
		expectCancelled(<-done)

		_, err := connection.Invoke(ctx, invoke)
		expectCancelled(err)
		Expect(requests.Load()).To(Equal(int64(1)))

		close(release)
		_, err = connection.Invoke(context.Background(), invoke)
		Expect(err).To(BeNil())
	})
})

var _ = Describe("UploadFile through the per-call client", func() {
	var original func(*VaultController, map[CustomHeaderKey]string) *skyflowError.SkyflowError
	var file string

	BeforeEach(func() {
		original = CreateRequestClientFunc
		CreateRequestClientFunc = CreateRequestClient
		// A local file, so the specs need no credentials file or other fixture.
		file = filepath.Join(GinkgoT().TempDir(), "upload.txt")
		Expect(os.WriteFile(file, []byte("content"), 0o600)).To(Succeed())
	})
	AfterEach(func() {
		CreateRequestClientFunc = original
	})

	upload := func(status int, body string) (*FileUploadResponse, *skyflowError.SkyflowError, string) {
		var received string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if f, _, err := r.FormFile("file"); err == nil {
				raw, _ := io.ReadAll(f)
				received = string(raw)
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-request-id", "req-1")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		defer server.Close()
		vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID", BaseVaultUrl: server.URL, Credentials: Credentials{ApiKey: "sky-token"}}}
		res, err := vault.UploadFile(context.Background(), FileUploadRequest{Table: "table", ColumnName: "column", FilePath: file, SkyflowId: "skyflowid"}, FileUploadOptions{})
		return res, err, received
	}

	It("uploads the file and returns its skyflow ID", func() {
		res, err, received := upload(http.StatusOK, `{"skyflowID":"id"}`)
		Expect(err).To(BeNil())
		Expect(res.SkyflowId).To(Equal("id"))
		Expect(received).To(Equal("content"))
	})

	It("returns the vault's error", func() {
		res, err, _ := upload(http.StatusBadRequest, `{"error":{"message":"bad column","http_code":400}}`)
		Expect(res).To(BeNil())
		Expect(err).ToNot(BeNil())
		Expect(err.GetHttpCode()).To(Equal("400"))
		Expect(err.GetMessage()).To(ContainSubstring("bad column"))
		Expect(err.GetRequestId()).To(Equal("req-1"))
	})
})

// tokenExpiringIn returns an unsigned JWT that expires after d. The SDK reads its expiry
// without checking the signature, and the test servers accept any token.
func tokenExpiringIn(d time.Duration, subject string) string {
	encode := base64.RawURLEncoding.EncodeToString
	header := encode([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := encode([]byte(fmt.Sprintf(`{"exp":%d,"sub":%q}`, time.Now().Add(d).Unix(), subject)))
	return header + "." + payload + ".unsigned"
}

var _ = Describe("Token preparation failures and renewal", func() {
	query := QueryRequest{Query: "SELECT * FROM persons"}
	var original func(*VaultController, map[CustomHeaderKey]string) *skyflowError.SkyflowError
	BeforeEach(func() {
		original = CreateRequestClientFunc
	})
	AfterEach(func() {
		CreateRequestClientFunc = original
	})

	It("fails calls that waited for a failed token request together, without a request each", func() {
		var requests atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		CreateRequestClientFunc = func(*VaultController, map[CustomHeaderKey]string) *skyflowError.SkyflowError {
			if requests.Add(1) == 1 {
				close(started)
				<-release
			}
			return skyflowError.NewSkyflowError(skyflowError.SERVER, "token endpoint unavailable")
		}
		vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID"}}

		errs := make(chan *skyflowError.SkyflowError, 5)
		call := func() {
			_, err := vault.Query(context.Background(), query, QueryOptions{})
			errs <- err
		}
		go call()
		<-started
		for i := 0; i < 4; i++ {
			go call()
		}
		time.Sleep(100 * time.Millisecond) // lets the four start waiting for the lock
		close(release)
		for i := 0; i < 5; i++ {
			err := <-errs
			Expect(err).ToNot(BeNil())
			Expect(err.GetMessage()).To(ContainSubstring("token endpoint unavailable"))
		}
		Expect(requests.Load()).To(Equal(int32(1)))

		// A call that starts after the failure tries again.
		go call()
		Expect((<-errs).GetMessage()).To(ContainSubstring("token endpoint unavailable"))
		Expect(requests.Load()).To(Equal(int32(2)))
	})

	It("lets a call that waited try again when the credentials changed meanwhile", func() {
		var requests atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		CreateRequestClientFunc = func(*VaultController, map[CustomHeaderKey]string) *skyflowError.SkyflowError {
			if requests.Add(1) == 1 {
				close(started)
				<-release
			}
			return skyflowError.NewSkyflowError(skyflowError.SERVER, "token endpoint unavailable")
		}
		vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID"}}
		errs := make(chan *skyflowError.SkyflowError, 2)
		call := func() {
			_, err := vault.Query(context.Background(), query, QueryOptions{})
			errs <- err
		}
		go call()
		<-started
		// Calls waiting for the lock get it in the order they started waiting: the update
		// first, then the second call.
		updated := make(chan struct{})
		go func() {
			vault.SetCommonCredentials(&Credentials{ApiKey: "sky-new"})
			close(updated)
		}()
		time.Sleep(50 * time.Millisecond)
		go call()
		time.Sleep(50 * time.Millisecond)
		close(release)
		<-errs
		<-errs
		<-updated
		// The second call didn't take the failure, from the old credentials, as its own.
		Expect(requests.Load()).To(Equal(int32(2)))
	})

	It("bounds the wait for the token by the call's timeout", func() {
		release := make(chan struct{})
		returned := make(chan struct{})
		// The token request keeps running after the call gives up: it is let finish before
		// AfterEach restores CreateRequestClientFunc.
		defer func() {
			close(release)
			<-returned
		}()
		CreateRequestClientFunc = func(*VaultController, map[CustomHeaderKey]string) *skyflowError.SkyflowError {
			defer close(returned)
			<-release
			return nil
		}
		vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID"}, HttpConfig: HttpConfig{Timeout: 100 * time.Millisecond}}
		start := time.Now()
		_, err := vault.Query(context.Background(), query, QueryOptions{})
		Expect(err).ToNot(BeNil())
		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue())
		Expect(time.Since(start)).To(BeNumerically("<", 2*time.Second))
	})

	Describe("with the real request client", func() {
		var status atomic.Int32
		var server *httptest.Server
		BeforeEach(func() {
			CreateRequestClientFunc = CreateRequestClient
			status.Store(http.StatusOK)
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(int(status.Load()))
				if status.Load() == http.StatusOK {
					_, _ = w.Write([]byte(`{"records":[]}`))
					return
				}
				_, _ = w.Write([]byte(`{"error":{"grpc_code":16,"http_code":401,"http_status":"Unauthorized","message":"bad token","details":[]}}`))
			}))
		})
		AfterEach(func() {
			server.Close()
		})

		It("generates a new token once a call gets a 401", func() {
			fresh := tokenExpiringIn(time.Hour, "fresh")
			cached := tokenExpiringIn(time.Hour, "cached")
			vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID", BaseVaultUrl: server.URL}, CommonCreds: &Credentials{Token: fresh}, Token: cached}

			_, err := vault.Query(context.Background(), query, QueryOptions{})
			Expect(err).To(BeNil())
			Expect(vault.Token).To(Equal(cached))

			status.Store(http.StatusUnauthorized)
			_, err = vault.Query(context.Background(), query, QueryOptions{})
			Expect(err).ToNot(BeNil())
			Expect(err.GetHttpCode()).To(Equal("401"))

			status.Store(http.StatusOK)
			_, err = vault.Query(context.Background(), query, QueryOptions{})
			Expect(err).To(BeNil())
			Expect(vault.Token).To(Equal(fresh))
		})

		It("renews a cached token that expires within two minutes", func() {
			fresh := tokenExpiringIn(time.Hour, "fresh")
			vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID", BaseVaultUrl: server.URL}, CommonCreds: &Credentials{Token: fresh}, Token: tokenExpiringIn(time.Minute, "expiring")}
			_, err := vault.Query(context.Background(), query, QueryOptions{})
			Expect(err).To(BeNil())
			Expect(vault.Token).To(Equal(fresh))
		})
	})
})

var _ = Describe("Connection call failures", func() {
	request := InvokeConnectionRequest{Method: POST, Body: map[string]interface{}{"data": "test"}, PathParams: map[string]string{"card": "4111111111111111"}}
	var original func(*ConnectionController) *skyflowError.SkyflowError
	var generated atomic.Int32
	BeforeEach(func() {
		original = SetBearerTokenForConnectionControllerFunc
		generated.Store(0)
		SetBearerTokenForConnectionControllerFunc = func(v *ConnectionController) *skyflowError.SkyflowError {
			if v.Token == "" {
				generated.Add(1)
				v.Token = "token"
			}
			return nil
		}
	})
	AfterEach(func() {
		SetBearerTokenForConnectionControllerFunc = original
	})

	It("leaves the URL out of a transport error and keeps the cause", func() {
		previousTimeout := helpers.DefaultCallTimeout
		helpers.DefaultCallTimeout = 50 * time.Millisecond
		defer func() { helpers.DefaultCallTimeout = previousTimeout }()
		server := slowServer(time.Minute)
		defer server.Close()
		connection := &ConnectionController{Config: &ConnectionConfig{ConnectionId: "conn", ConnectionUrl: server.URL + "/{card}"}}
		_, err := connection.Invoke(context.Background(), request)
		Expect(err).ToNot(BeNil())
		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue())
		Expect(err.GetMessage()).ToNot(ContainSubstring("4111111111111111"))
		Expect(err.GetMessage()).ToNot(ContainSubstring(server.URL))
	})

	It("generates a new token once a call gets a 401", func() {
		var status atomic.Int32
		status.Store(http.StatusUnauthorized)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(int(status.Load()))
			_, _ = w.Write([]byte(`{}`))
		}))
		defer server.Close()
		connection := &ConnectionController{Config: &ConnectionConfig{ConnectionId: "conn", ConnectionUrl: server.URL}}
		_, _ = connection.Invoke(context.Background(), request)
		Expect(generated.Load()).To(Equal(int32(1)))
		status.Store(http.StatusOK)
		_, err := connection.Invoke(context.Background(), request)
		Expect(err).To(BeNil())
		Expect(generated.Load()).To(Equal(int32(2)))
		_, err = connection.Invoke(context.Background(), request)
		Expect(err).To(BeNil())
		Expect(generated.Load()).To(Equal(int32(2)))
	})
})

var _ = Describe("A call that ends while its response body is being read", func() {
	const timeout = 200 * time.Millisecond

	// stallingServer sends a status and the start of a body, then nothing until the caller gives up.
	stallingServer := func(status int, contentType string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"records":`))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
	}
	queryVault := func(ctx context.Context, url string, config HttpConfig) *skyflowError.SkyflowError {
		vault := &VaultController{Config: &VaultConfig{VaultId: "vaultID", BaseVaultUrl: url, Credentials: Credentials{ApiKey: "key"}}, HttpConfig: config}
		_, err := vault.Query(ctx, QueryRequest{Query: "SELECT * FROM persons"}, QueryOptions{})
		return err
	}
	invokeConnection := func(ctx context.Context, url string, config HttpConfig) *skyflowError.SkyflowError {
		connection := &ConnectionController{Config: &ConnectionConfig{ConnectionId: "conn", ConnectionUrl: url, Credentials: Credentials{ApiKey: "key"}}, HttpConfig: config}
		_, err := connection.Invoke(ctx, InvokeConnectionRequest{Method: POST, Body: map[string]interface{}{"data": "test"}})
		return err
	}

	var originalClient func(*VaultController, map[CustomHeaderKey]string) *skyflowError.SkyflowError
	var originalToken func(*ConnectionController) *skyflowError.SkyflowError
	BeforeEach(func() {
		originalClient, originalToken = CreateRequestClientFunc, SetBearerTokenForConnectionControllerFunc
		CreateRequestClientFunc = CreateRequestClient
		SetBearerTokenForConnectionControllerFunc = func(v *ConnectionController) *skyflowError.SkyflowError {
			v.Token = "token"
			return nil
		}
	})
	AfterEach(func() {
		CreateRequestClientFunc, SetBearerTokenForConnectionControllerFunc = originalClient, originalToken
	})

	type call func(context.Context, string, HttpConfig) *skyflowError.SkyflowError
	DescribeTable("keeps context.DeadlineExceeded as the cause of a timeout",
		func(send call, status int, contentType string) {
			server := stallingServer(status, contentType)
			defer server.Close()
			err := send(context.Background(), server.URL, HttpConfig{Timeout: timeout})
			Expect(err).ToNot(BeNil())
			Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue())
			Expect(err.GetHttpCode()).To(Equal("400"))
			Expect(err.GetMessage()).To(ContainSubstring("context deadline exceeded"))
			Expect(err.GetMessage()).ToNot(ContainSubstring(server.URL))
		},
		Entry("vault, 200", call(queryVault), http.StatusOK, "application/json"),
		Entry("vault, 400", call(queryVault), http.StatusBadRequest, "application/json"),
		Entry("vault, 500", call(queryVault), http.StatusInternalServerError, "application/json"),
		Entry("connection, 200", call(invokeConnection), http.StatusOK, "application/json"),
		Entry("connection, 500 JSON", call(invokeConnection), http.StatusInternalServerError, "application/json"),
		Entry("connection, 500 text", call(invokeConnection), http.StatusInternalServerError, "text/plain"),
		Entry("connection, 500 text with charset", call(invokeConnection), http.StatusInternalServerError, "text/plain; charset=utf-8"),
	)

	DescribeTable("keeps context.Canceled as the cause of a cancellation",
		func(send call, status int) {
			server := stallingServer(status, "application/json")
			defer server.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			timer := time.AfterFunc(timeout, cancel)
			defer timer.Stop()
			err := send(ctx, server.URL, HttpConfig{})
			Expect(err).ToNot(BeNil())
			Expect(errors.Is(err, context.Canceled)).To(BeTrue())
		},
		Entry("vault", call(queryVault), http.StatusOK),
		Entry("connection, 200", call(invokeConnection), http.StatusOK),
		Entry("connection, 500", call(invokeConnection), http.StatusInternalServerError),
	)

	It("still returns the server's error when a connection's error body is complete", func() {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"http_code":500,"message":"server failed"}}`))
		}))
		defer server.Close()
		err := invokeConnection(context.Background(), server.URL, HttpConfig{})
		Expect(err).ToNot(BeNil())
		Expect(err.GetHttpCode()).To(Equal("500"))
		Expect(err.GetMessage()).To(ContainSubstring("server failed"))
	})
})

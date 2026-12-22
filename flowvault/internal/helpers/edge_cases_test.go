package helpers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	fvconsts "github.com/skyflowapi/skyflow-go/flowvault/internal/constants"
	fvcommon "github.com/skyflowapi/skyflow-go/flowvault/utils/common"
)

var _ = Describe("URL, metadata and shared services", func() {
	DescribeTable("builds the vault URL for each environment",
		func(env fvcommon.Env, expected string) {
			Expect(GetURLWithEnv(env, "cluster")).To(Equal(expected))
		},
		Entry("dev", fvcommon.DEV, "https://cluster.skyvault.skyflowapis.dev"),
		Entry("stage", fvcommon.STAGE, "https://cluster.skyvault.skyflowapis.tech"),
		Entry("sandbox", fvcommon.SANDBOX, "https://cluster.skyvault.skyflowapis-preview.com"),
		Entry("prod", fvcommon.PROD, "https://cluster.skyvault.skyflowapis.com"),
	)

	It("describes the SDK and runtime in the metadata header, with the shared Skyflow SDK keys", func() {
		var metadata map[string]string
		Expect(json.Unmarshal([]byte(CreateSDKMetadata()), &metadata)).To(Succeed())
		Expect(metadata).To(HaveLen(4))
		Expect(metadata["sdk_name_version"]).To(HavePrefix("skyflow-flowvault-go@"))
		Expect(metadata["sdk_client_device_model"]).To(Equal(runtime.GOOS))
		Expect(metadata["sdk_client_os_details"]).To(Equal(runtime.GOOS + " " + runtime.GOARCH))
		Expect(metadata["sdk_runtime_details"]).To(Equal(runtime.Version()))
	})

	It("shares one authenticator and one config validator", func() {
		Expect(Auth()).ToNot(BeNil())
		Expect(Auth()).To(BeIdenticalTo(Auth()))
		Expect(Profile().Auth).To(BeIdenticalTo(Auth())) // the vault plumbing reuses the authenticator
		Expect(Auth().IsExpired("")).To(BeTrue())

		// The messages are raw (no "Message: " prefix), like every flowvault error.
		Expect(ConfigValidator().ValidateUpdateVaultConfig(fvcommon.VaultConfig{}).GetMessage()).
			To(Equal(fvconsts.SDK_PREFIX + " Initialization failed. Invalid vault ID. Vault ID must not be empty."))
		Expect(ConfigValidator().ValidateUpdateVaultConfig(fvcommon.VaultConfig{VaultId: "v"})).To(BeNil())
		Expect(ConfigValidator().ValidateVaultConfig(fvcommon.VaultConfig{VaultId: "v"}).GetMessage()).
			To(Equal(fvconsts.SDK_PREFIX + " Initialization failed. Specify either 'clusterId' or 'vaultURL'."))
		// Plain http is rejected for every host, localhost included.
		for _, url := range []string{"http://vault.example.com", "http://localhost:8080", "http://127.0.0.1:9000", "ftp://vault.example.com"} {
			err := ConfigValidator().ValidateUpdateVaultConfig(fvcommon.VaultConfig{VaultId: "v", VaultUrl: url})
			Expect(err.GetMessage()).To(Equal(fvconsts.SDK_PREFIX + " Initialization failed. Vault URL must start with 'https://'."))
		}
		_, err := Auth().GenerateBearerToken("", fvcommon.BearerTokenOptions{})
		Expect(err.GetMessage()).To(HavePrefix(fvconsts.SDK_PREFIX))
	})

	It("names the SDK as Skyflow FlowVault Go SDK with the version without its v", func() {
		Expect(fvconsts.SDK_PREFIX).To(Equal("Skyflow FlowVault Go SDK 1.0.0"))
		Expect(fvconsts.SDK_LOG_PREFIX).To(Equal("[Skyflow FlowVault Go SDK 1.0.0] "))
		var metadata map[string]string
		Expect(json.Unmarshal([]byte(CreateSDKMetadata()), &metadata)).To(Succeed())
		Expect(metadata["sdk_name_version"]).To(Equal("skyflow-flowvault-go@1.0.0"))
	})
})

// The retry transport itself is tested in common/vaultclient.
var _ = Describe("HTTP config, edge cases", func() {
	It("falls back to the client's retries", func() {
		clientRetries := 4
		resolved := ResolveHttpConfig(fvcommon.HttpConfig{}, fvcommon.HttpConfig{MaxRetries: &clientRetries})
		Expect(resolved.MaxRetries).To(Equal(4))
	})
})

var _ = Describe("Files, edge cases", func() {
	It("fails a PUT when the path disappeared or the URL is invalid", func() {
		status, msg := PutFile(context.Background(), http.DefaultClient, "https://127.0.0.1", ResolvedFile{Path: filepath.Join(GinkgoT().TempDir(), "gone.txt")})
		Expect(status).To(Equal(fvcommon.UploadStatusFailed))
		Expect(msg).To(HavePrefix("PUT failed: open "))

		status, msg = PutFile(context.Background(), http.DefaultClient, "://bad-url?signature=secret", ResolvedFile{Base64: "YQ==", DecodedSize: 1})
		Expect(status).To(Equal(fvcommon.UploadStatusFailed))
		Expect(msg).To(Equal(fvconsts.INSECURE_SIGNED_URL_ERROR))
		Expect(msg).NotTo(ContainSubstring("signature"))
	})

	DescribeTable("doesn't follow a redirect from the signed URL",
		func(code int, useTLSTarget bool) {
			var targetCalls int32
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&targetCalls, 1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(http.StatusOK)
			})
			var target *httptest.Server
			if useTLSTarget {
				target = httptest.NewTLSServer(handler)
			} else {
				target = httptest.NewServer(handler)
			}
			defer target.Close()
			signed := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				http.Redirect(w, r, target.URL+"/elsewhere", code)
			}))
			defer signed.Close()
			client := signed.Client()
			if useTLSTarget {
				// Trust both test certificates, so only the redirect rule can stop the call.
				client.Transport.(*http.Transport).TLSClientConfig.RootCAs.AddCert(target.Certificate())
			}

			// An empty file has a body the client could re-send, so a 307 isn't refused for
			// want of one: only the redirect rule stops it.
			empty := filepath.Join(GinkgoT().TempDir(), "empty.txt")
			Expect(os.WriteFile(empty, nil, 0o600)).To(Succeed())
			status, msg := PutFile(context.Background(), client, signed.URL+"/upload?signature=secret", ResolvedFile{Path: empty})
			Expect(status).To(Equal(fvcommon.UploadStatusFailed))
			Expect(msg).To(Equal(fmt.Sprintf(putFailedStatus, code)))
			Expect(atomic.LoadInt32(&targetCalls)).To(BeZero())
			// The caller's client is left as it was.
			Expect(client.CheckRedirect).To(BeNil())
		},
		// A 302 would otherwise be followed as a GET; a 307 would re-send an empty file.
		Entry("302 to another https host", http.StatusFound, true),
		Entry("302 to plain http", http.StatusFound, false),
		Entry("307 to another https host", http.StatusTemporaryRedirect, true),
		Entry("307 to plain http", http.StatusTemporaryRedirect, false),
	)

	DescribeTable("refuses a signed URL that isn't https, without sending the file or quoting the URL",
		func(signedURL string) {
			var calls int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&calls, 1)
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			signedURL = strings.ReplaceAll(signedURL, "SERVER", strings.TrimPrefix(server.URL, "http://"))

			// The path doesn't exist: a refused URL fails before the file is opened.
			status, msg := PutFile(context.Background(), server.Client(), signedURL, ResolvedFile{Path: filepath.Join(GinkgoT().TempDir(), "gone.txt")})
			Expect(status).To(Equal(fvcommon.UploadStatusFailed))
			Expect(msg).To(Equal(fvconsts.INSECURE_SIGNED_URL_ERROR))
			Expect(msg).NotTo(ContainSubstring("signature"))
			Expect(atomic.LoadInt32(&calls)).To(BeZero())
		},
		Entry("plain http", "http://SERVER/upload?signature=secret"),
		Entry("another scheme", "ftp://SERVER/upload?signature=secret"),
		Entry("no scheme", "SERVER/upload?signature=secret"),
		Entry("https without a host", "https:///upload?signature=secret"),
		Entry("https with only a port", "https://:443/upload?signature=secret"),
		Entry("an empty URL", ""),
	)

	It("accepts an https URL whatever the case of its scheme", func() {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		upper := "HTTPS" + strings.TrimPrefix(server.URL, "https")
		status, msg := PutFile(context.Background(), server.Client(), upper+"/upload", ResolvedFile{Base64: "YQ==", DecodedSize: 1})
		Expect(msg).To(BeEmpty())
		Expect(status).To(Equal(fvcommon.UploadStatusUploaded))
	})

	It("streams a pipe with an unknown length", func() {
		var length int64
		var body string
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			length, body = r.ContentLength, string(raw)
			w.WriteHeader(http.StatusCreated)
		}))
		defer server.Close()

		reader, writer, err := os.Pipe()
		Expect(err).To(BeNil())
		defer reader.Close()
		Expect(fileSize(reader)).To(Equal(int64(-1)))
		// A seekable file that isn't a regular file has no known length either.
		devNull, err := os.Open(os.DevNull)
		Expect(err).To(BeNil())
		defer devNull.Close()
		Expect(fileSize(devNull)).To(Equal(int64(-1)))
		go func() {
			_, _ = writer.WriteString("piped")
			_ = writer.Close()
		}()
		status, msg := PutFile(context.Background(), server.Client(), server.URL, ResolvedFile{Object: reader})
		Expect(msg).To(BeEmpty())
		Expect(status).To(Equal(fvcommon.UploadStatusUploaded))
		Expect(length).To(Equal(int64(-1)))
		Expect(body).To(Equal("piped"))
	})

	It("returns errors that carry no URL as they are", func() {
		plain := errors.New("plain")
		Expect(withoutURL(plain)).To(BeIdenticalTo(plain))
	})
})

var _ = Describe("Parsing, edge cases", func() {
	It("skips nil entries and stringifies non-string values", func() {
		tokens := ParseTokens(map[string]interface{}{
			"a": []interface{}{nil, 42},
			"b": nil,
			"c": map[string]interface{}{"token": 7, "path": nil},
		})
		Expect(tokens).To(Equal(map[string][]fvcommon.Token{
			"a": {{Token: "42"}},
			"c": {{Token: "7"}},
		}))

	})

	It("keeps a column whose token list is empty", func() {
		tokens := ParseTokens(map[string]interface{}{"email": []interface{}{}, "ssn": []interface{}{nil}, "gone": nil})
		Expect(tokens).To(HaveLen(2))
		Expect(tokens).To(HaveKeyWithValue("email", []fvcommon.Token{}))
		Expect(tokens["email"]).ToNot(BeNil())
		Expect(tokens).To(HaveKeyWithValue("ssn", []fvcommon.Token{}))
		Expect(tokens).ToNot(HaveKey("gone"))
	})

	It("reports an unexpected delete-files value as UNKNOWN with no raw status", func() {
		Expect(ParseDeleteFilesColumns(map[string]interface{}{"c": 1})).
			To(Equal([]fvcommon.DeleteFilesColumnResult{{Column: "c", Status: fvcommon.DeleteFilesStatusUnknown}}))
		Expect(RequestIdFor(nil, "boom")).To(BeEmpty())
	})
})

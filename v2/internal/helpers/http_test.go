package helpers_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	cfg "github.com/skyflowapi/skyflow-go/common/config"
	"github.com/skyflowapi/skyflow-go/v2/internal/generated/core"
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

// roundTrip answers every request with fn, without a network.
type roundTrip func(*http.Request) (*http.Response, error)

func (fn roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

// failingBody is a response body whose reads fail.
type failingBody struct{ closed bool }

func (b *failingBody) Read([]byte) (int, error) { return 0, errors.New("connection reset") }
func (b *failingBody) Close() error             { b.closed = true; return nil }

var _ = Describe("FinalResponseClient", func() {
	respond := func(status int, body io.ReadCloser) core.HTTPClient {
		return helpers.FinalResponseClient(&http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{"X-Request-Id": {"req-1"}}, Body: body, Request: req}, nil
		})})
	}
	request := func() *http.Request {
		req, err := http.NewRequest(http.MethodGet, "https://vault.example.com", nil)
		Expect(err).To(BeNil())
		return req
	}

	It("passes a response the generated client wouldn't retry through as it is", func() {
		for _, status := range []int{http.StatusOK, http.StatusBadRequest, http.StatusNotFound} {
			resp, err := respond(status, io.NopCloser(strings.NewReader("body"))).Do(request())
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(status))
			raw, _ := io.ReadAll(resp.Body)
			Expect(string(raw)).To(Equal("body"))
		}
	})

	It("returns a response the generated client would retry as an APIError, keeping its body and headers", func() {
		for _, status := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable} {
			resp, err := respond(status, io.NopCloser(strings.NewReader(`{"error":"busy"}`))).Do(request())
			Expect(resp).To(BeNil())
			var apiErr *core.APIError
			Expect(errors.As(err, &apiErr)).To(BeTrue())
			Expect(apiErr.StatusCode).To(Equal(status))
			Expect(apiErr.Header.Get("X-Request-Id")).To(Equal("req-1"))
			Expect(apiErr.Unwrap().Error()).To(Equal(`{"error":"busy"}`))
		}
	})

	It("returns a transport error as it is", func() {
		client := helpers.FinalResponseClient(&http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial failed")
		})})
		resp, err := client.Do(request())
		Expect(resp).To(BeNil())
		Expect(err).To(MatchError(ContainSubstring("dial failed")))
	})

	It("returns the read error, and closes the body, when a retryable response's body can't be read", func() {
		body := &failingBody{}
		resp, err := respond(http.StatusServiceUnavailable, body).Do(request())
		Expect(resp).To(BeNil())
		Expect(err).To(MatchError("connection reset"))
		Expect(body.closed).To(BeTrue())
	})
})

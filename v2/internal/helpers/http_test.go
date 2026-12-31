package helpers_test

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/skyflowapi/skyflow-go/v2/internal/generated/core"
	"github.com/skyflowapi/skyflow-go/v2/internal/helpers"
)

var _ = Describe("CallClient", func() {
	var (
		previousClient *http.Client
		deadlines      []bool
	)
	// http.DefaultClient is replaced, so the specs also show it is read at each call.
	useDefaultClient := func(fn func(*http.Request) (*http.Response, error)) {
		http.DefaultClient = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			_, hasDeadline := req.Context().Deadline()
			deadlines = append(deadlines, hasDeadline)
			return fn(req)
		})}
	}
	ok := func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("body")), Request: req}, nil
	}
	BeforeEach(func() {
		previousClient = http.DefaultClient
		deadlines = nil
	})
	AfterEach(func() {
		http.DefaultClient = previousClient
	})

	It("sends with http.DefaultClient, adding no deadline of its own", func() {
		useDefaultClient(ok)
		req, _ := http.NewRequest(http.MethodGet, "https://vault.example.com", nil)
		resp, err := helpers.CallClient{}.Do(req)
		Expect(err).To(BeNil())
		raw, err := io.ReadAll(resp.Body)
		Expect(err).To(BeNil())
		Expect(string(raw)).To(Equal("body"))
		Expect(resp.Body.Close()).To(Succeed())
		Expect(deadlines).To(Equal([]bool{false}))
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

var _ = Describe("CallClient redirects", func() {
	var previousClient *http.Client
	var hosts []string
	// redirectTo answers a request for from with a 307 to location, and any other with 200.
	redirectTo := func(from, location string) {
		http.DefaultClient = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			hosts = append(hosts, req.URL.String())
			if req.URL.String() == from {
				return &http.Response{StatusCode: http.StatusTemporaryRedirect, Header: http.Header{"Location": {location}}, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok")), Request: req}, nil
		})}
	}
	send := func() (*http.Response, error) {
		req, _ := http.NewRequest(http.MethodPost, "https://conn.example.com/a", strings.NewReader("card=4111"))
		return helpers.CallClient{}.Do(req)
	}
	BeforeEach(func() {
		previousClient = http.DefaultClient
		hosts = nil
	})
	AfterEach(func() {
		http.DefaultClient = previousClient
	})

	It("follows a redirect to https on the same host", func() {
		redirectTo("https://conn.example.com/a", "https://conn.example.com/b")
		resp, err := send()
		Expect(err).To(BeNil())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(hosts).To(Equal([]string{"https://conn.example.com/a", "https://conn.example.com/b"}))
	})

	DescribeTable("returns a redirect elsewhere as the response, without sending the request on",
		func(location string) {
			redirectTo("https://conn.example.com/a", location)
			resp, err := send()
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusTemporaryRedirect))
			Expect(hosts).To(Equal([]string{"https://conn.example.com/a"}))
		},
		Entry("another host", "https://other.example.com/b"),
		Entry("plain http", "http://conn.example.com/b"),
	)

	It("applies http.DefaultClient's own redirect policy after the host check", func() {
		redirectTo("https://conn.example.com/a", "https://conn.example.com/b")
		http.DefaultClient.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("no redirects here") }
		_, err := send()
		Expect(err).To(MatchError(ContainSubstring("no redirects here")))
	})

	It("stops after 10 redirects", func() {
		http.DefaultClient = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"https://conn.example.com/again"}}, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
		})}
		_, err := send()
		Expect(err).To(MatchError(ContainSubstring("stopped after 10 redirects")))
	})
})

var _ = Describe("WithoutURL", func() {
	It("drops the URL of a *url.Error and keeps other errors", func() {
		inner := errors.New("connection refused")
		Expect(helpers.WithoutURL(&url.Error{Op: "Post", URL: "https://conn.example.com/4111", Err: inner})).To(BeIdenticalTo(inner))
		Expect(helpers.WithoutURL(inner)).To(BeIdenticalTo(inner))
	})
})

var _ = Describe("UnauthorizedHook", func() {
	It("calls the hook only for a 401 response", func() {
		calls := 0
		status := http.StatusOK
		var sendErr error
		client := helpers.UnauthorizedHook(roundTripClient(func(req *http.Request) (*http.Response, error) {
			if sendErr != nil {
				return nil, sendErr
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
		}), func() { calls++ })
		req, _ := http.NewRequest(http.MethodGet, "https://vault.example.com", nil)

		_, _ = client.Do(req)
		Expect(calls).To(Equal(0))
		status = http.StatusUnauthorized
		_, _ = client.Do(req)
		Expect(calls).To(Equal(1))
		sendErr = errors.New("down")
		_, err := client.Do(req)
		Expect(err).To(MatchError("down"))
		Expect(calls).To(Equal(1))
	})
})

// roundTripClient is a core.HTTPClient that answers with fn.
type roundTripClient func(*http.Request) (*http.Response, error)

func (fn roundTripClient) Do(req *http.Request) (*http.Response, error) { return fn(req) }

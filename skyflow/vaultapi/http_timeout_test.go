/*
Copyright (c) 2026 Skyflow, Inc.
*/
package vaultapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/skyflowapi/skyflow-go/skyflow/common"
	"github.com/stretchr/testify/assert"
)

func TestVaultClientHasDefaultTimeout(t *testing.T) {
	assert.Equal(t, 60*time.Second, newHTTPClient().Timeout)
}

func TestWithDefaultTimeoutAddsTimeoutToACopy(t *testing.T) {
	transport := &http.Transport{}
	original := &http.Client{Transport: transport}

	bounded := withDefaultTimeout(original)

	assert.Equal(t, defaultHTTPTimeout, bounded.Timeout)
	assert.Same(t, transport, bounded.Transport)
	assert.NotSame(t, original, bounded)
	assert.Zero(t, original.Timeout)
}

func TestWithDefaultTimeoutKeepsCallerTimeout(t *testing.T) {
	original := &http.Client{Timeout: 5 * time.Second}

	assert.Same(t, original, withDefaultTimeout(original))
}

func TestInvokeConnectionStopsAtClientTimeout(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release)
	originalClient := http.DefaultClient
	slowClient := server.Client()
	slowClient.Timeout = 50 * time.Millisecond
	http.DefaultClient = slowClient
	defer func() { http.DefaultClient = originalClient }()

	configuration := common.ConnectionConfig{ConnectionURL: server.URL + "/card", MethodName: common.POST}
	invokeApi := InvokeConnectionApi{configuration, ""}
	start := time.Now()
	_, err := invokeApi.Post()

	assert.NotNil(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)
}

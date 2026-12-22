/*
Copyright (c) 2026 Skyflow, Inc.
*/
package util

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func generatedCreds(t *testing.T, tokenURI string) map[string]interface{} {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	return map[string]interface{}{
		"privateKey": string(pemKey),
		"clientID":   "client-id",
		"keyID":      "key-id",
		"tokenURI":   tokenURI,
	}
}

func TestTokenRequestTimeoutDefault(t *testing.T) {
	if tokenRequestTimeout != 60*time.Second {
		t.Fatalf("tokenRequestTimeout = %v, want 60s", tokenRequestTimeout)
	}
}

func TestTokenRequestReturnsServerToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"accessToken":"issued","tokenType":"Bearer"}`))
	}))
	defer server.Close()

	token, err := getSATokenFromCredsFile(generatedCreds(t, server.URL))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if token.AccessToken != "issued" {
		t.Fatalf("AccessToken = %q, want %q", token.AccessToken, "issued")
	}
	if token.TokenType != "Bearer" {
		t.Fatalf("TokenType = %q, want %q", token.TokenType, "Bearer")
	}
}

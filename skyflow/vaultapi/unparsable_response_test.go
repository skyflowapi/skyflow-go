/*
Copyright (c) 2026 Skyflow, Inc.
*/
package vaultapi

import (
	"bytes"
	"context"
	"fmt"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/skyflowapi/skyflow-go/commonutils/mocks"
	"github.com/skyflowapi/skyflow-go/skyflow/common"
	"github.com/stretchr/testify/assert"
)

const (
	unparsableBody      = "<html>upstream error: ssn=123-45-6789</html>"
	unparsableStatus    = 502
	unparsableRequestId = "req-unparsable-1"
	sensitiveToken      = "tok-4111-1111-1111-1111"
)

func mockUnparsableResponse() {
	mocks.GetDoFunc = func(*http.Request) (*http.Response, error) {
		header := http.Header{}
		header.Set("x-request-id", unparsableRequestId)
		return &http.Response{
			StatusCode: unparsableStatus,
			Header:     header,
			Body:       ioutil.NopCloser(bytes.NewReader([]byte(unparsableBody))),
		}, nil
	}
}

func expectedUnparsableDescription(tag string) string {
	return common.AppendRequestId(fmt.Sprintf(common.UNPARSABLE_RESPONSE, tag, unparsableStatus), unparsableRequestId)
}

func firstErrorDescription(t *testing.T, response map[string]interface{}) string {
	errs, ok := response["errors"].([]map[string]interface{})
	if !assert.True(t, ok, "response has no errors") || !assert.NotEmpty(t, errs) {
		return ""
	}
	errorObj := errs[0]["error"].(map[string]interface{})
	return errorObj["description"].(string)
}

func detokenizeRecords() map[string]interface{} {
	return map[string]interface{}{
		"records": []interface{}{map[string]interface{}{"token": sensitiveToken}},
	}
}

func assertNoSensitiveData(t *testing.T, description string) {
	assert.NotContains(t, description, unparsableBody)
	assert.NotContains(t, description, "123-45-6789")
	assert.NotContains(t, description, sensitiveToken)
}

func TestDetokenizeUnparsableResponseOmitsBody(t *testing.T) {
	for _, continueOnError := range []bool{false, true} {
		t.Run(fmt.Sprintf("continueOnError=%v", continueOnError), func(t *testing.T) {
			mockUnparsableResponse()
			configuration := common.Configuration{VaultID: "123", VaultURL: "https://www.google.com", TokenProvider: GetToken}
			detokenizeApi := DetokenizeApi{
				Configuration: configuration,
				Records:       detokenizeRecords(),
				Options:       common.DetokenizeOptions{ContinueOnError: continueOnError},
			}
			response, err := detokenizeApi.Get(context.TODO())
			assert.Nil(t, err)
			description := firstErrorDescription(t, response)
			assert.Equal(t, expectedUnparsableDescription(detokenizeTag), description)
			assertNoSensitiveData(t, description)
		})
	}
}

func TestDetokenizeServerErrorWithContinueOnError(t *testing.T) {
	mocks.GetDoFunc = func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 404,
			Header:     http.Header{},
			Body:       ioutil.NopCloser(bytes.NewReader([]byte(`{"error":{"http_code":404,"message":"Token not found"}}`))),
		}, nil
	}
	configuration := common.Configuration{VaultID: "123", VaultURL: "https://www.google.com", TokenProvider: GetToken}
	detokenizeApi := DetokenizeApi{
		Configuration: configuration,
		Records:       detokenizeRecords(),
		Options:       common.DetokenizeOptions{ContinueOnError: true},
	}
	response, err := detokenizeApi.Get(context.TODO())
	assert.Nil(t, err)
	assert.Equal(t, "Token not found", firstErrorDescription(t, response))
}

func TestDetokenizeSuccessWithContinueOnError(t *testing.T) {
	mocks.GetDoFunc = func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{},
			Body:       ioutil.NopCloser(bytes.NewReader([]byte(`{"records":[{"token":"` + sensitiveToken + `","valueType":"STRING","value":"v"}]}`))),
		}, nil
	}
	configuration := common.Configuration{VaultID: "123", VaultURL: "https://www.google.com", TokenProvider: GetToken}
	detokenizeApi := DetokenizeApi{
		Configuration: configuration,
		Records:       detokenizeRecords(),
		Options:       common.DetokenizeOptions{ContinueOnError: true},
	}
	response, err := detokenizeApi.Get(context.TODO())
	assert.Nil(t, err)
	assert.Nil(t, response["errors"])
	assert.Len(t, response["records"], 1)
}

func TestGetUnparsableResponseOmitsBody(t *testing.T) {
	mockUnparsableResponse()
	configuration := common.Configuration{VaultID: "123", VaultURL: "https://www.google.com", TokenProvider: GetToken}
	records := map[string]interface{}{
		"records": []interface{}{map[string]interface{}{
			"table": "cards", "redaction": common.PLAIN_TEXT, "ids": []interface{}{"id1"},
		}},
	}
	getApi := GetApi{Configuration: configuration, Records: records}
	response, err := getApi.GetRecords(context.TODO())
	assert.Nil(t, err)
	description := firstErrorDescription(t, response)
	assert.Equal(t, expectedUnparsableDescription(getTag), description)
	assertNoSensitiveData(t, description)
}

func TestGetByIdUnparsableResponseOmitsBody(t *testing.T) {
	mockUnparsableResponse()
	configuration := common.Configuration{VaultID: "123", VaultURL: "https://www.google.com", TokenProvider: GetToken}
	records := map[string]interface{}{
		"records": []interface{}{map[string]interface{}{
			"table": "cards", "redaction": common.PLAIN_TEXT, "ids": []interface{}{"id1"},
		}},
	}
	getByIdApi := GetByIdApi{Configuration: configuration, Records: records}
	response, err := getByIdApi.Get(context.TODO())
	assert.Nil(t, err)
	description := firstErrorDescription(t, response)
	assert.Equal(t, expectedUnparsableDescription(getByIdTag), description)
	assertNoSensitiveData(t, description)
}

func TestInsertUnparsableResponseOmitsBody(t *testing.T) {
	for _, continueOnError := range []bool{false, true} {
		t.Run(fmt.Sprintf("continueOnError=%v", continueOnError), func(t *testing.T) {
			mockUnparsableResponse()
			configuration := common.Configuration{VaultID: "123", VaultURL: "https://www.google.com", TokenProvider: GetToken}
			insertApi := InsertApi{
				Configuration: configuration,
				Records:       constructInsertRecords(),
				Options:       common.InsertOptions{ContinueOnError: continueOnError, Byot: common.DISABLE},
			}
			_, err := insertApi.Post(context.TODO(), "")
			if assert.NotNil(t, err) {
				assert.Equal(t, "Message: "+expectedUnparsableDescription(insertTag), err.GetMessage())
				assertNoSensitiveData(t, err.GetMessage())
			}
		})
	}
}

func TestInvokeConnectionUnparsableResponseOmitsBody(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-request-id", unparsableRequestId)
		w.WriteHeader(unparsableStatus)
		_, _ = w.Write([]byte(unparsableBody))
	}))
	defer server.Close()
	originalClient := http.DefaultClient
	http.DefaultClient = server.Client()
	defer func() { http.DefaultClient = originalClient }()

	configuration := common.ConnectionConfig{ConnectionURL: server.URL + "/card", MethodName: common.POST}
	invokeApi := InvokeConnectionApi{configuration, ""}
	_, err := invokeApi.Post()
	if assert.NotNil(t, err) {
		assert.Equal(t, "Message: "+expectedUnparsableDescription(connectionTag), err.GetMessage())
		assertNoSensitiveData(t, err.GetMessage())
	}
}

func TestDetokenizeTransportErrorWithContinueOnError(t *testing.T) {
	mocks.GetDoFunc = func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("connection refused")
	}
	configuration := common.Configuration{VaultID: "123", VaultURL: "https://www.google.com", TokenProvider: GetToken}
	detokenizeApi := DetokenizeApi{
		Configuration: configuration,
		Records:       detokenizeRecords(),
		Options:       common.DetokenizeOptions{ContinueOnError: true},
	}
	response, err := detokenizeApi.Get(context.TODO())
	assert.Nil(t, err)
	assert.Contains(t, firstErrorDescription(t, response), "connection refused")
}

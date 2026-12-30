package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"

	ce "github.com/skyflowapi/skyflow-go/common/errors"
	"github.com/skyflowapi/skyflow-go/common/vaultclient"
	constants "github.com/skyflowapi/skyflow-go/v2/internal/constants"
	"github.com/skyflowapi/skyflow-go/v2/internal/helpers"
	"github.com/skyflowapi/skyflow-go/v2/internal/validation"
	"github.com/skyflowapi/skyflow-go/v2/utils/common"
	errors "github.com/skyflowapi/skyflow-go/v2/utils/error"
	"github.com/skyflowapi/skyflow-go/v2/utils/logger"
	logs "github.com/skyflowapi/skyflow-go/v2/utils/messages"
)

const (
	formatValue    = "%v"
	intBase        = 10
	float32BitSize = 32
)

type ConnectionController struct {
	Config      *common.ConnectionConfig
	CommonCreds *common.Credentials
	Loglevel    *logger.LogLevel
	Token       string
	ApiKey      string
	// HttpConfig holds the client-level timeouts.
	HttpConfig common.HttpConfig
	// mu guards the token, the credentials and the config: concurrent calls share the
	// controller, and the client updates it in place.
	mu authLock
	// tokenStale is set by ResetToken, so the next call drops the cached token.
	tokenStale atomic.Bool
}

// prepare authenticates one call and returns its authorization header value and the
// connection URL, read together so a concurrent update can't mix two configs. It stops
// waiting for the lock or a bearer token when ctx ends.
func (v *ConnectionController) prepare(ctx context.Context) (string, string, *errors.SkyflowError) {
	type prepared struct{ authorization, url string }
	result, err := runLocked(ctx, &v.mu, func() (prepared, *errors.SkyflowError) {
		v.dropTokenIfStale()
		if err := SetBearerTokenForConnectionControllerFunc(v); err != nil {
			return prepared{}, err
		}
		authorization := v.Token
		if v.ApiKey != "" {
			authorization = v.ApiKey
		}
		return prepared{authorization: authorization, url: v.Config.ConnectionUrl}, nil
	})
	return result.authorization, result.url, err
}

// ResetToken drops the cached bearer token, so the next call generates a new one from the
// current credentials. A 401 response calls it, so a rejected token isn't sent again.
// It doesn't wait for a call in progress: the token is dropped when the next call prepares.
func (v *ConnectionController) ResetToken() {
	v.tokenStale.Store(true)
}

// dropTokenIfStale drops the cached token if ResetToken was called since the last call.
// It must be called while holding mu.
func (v *ConnectionController) dropTokenIfStale() {
	if v.tokenStale.Swap(false) {
		v.Token = ""
		v.ApiKey = ""
	}
}

// SetCommonCredentials replaces the client-level credentials and drops the cached token,
// so the next call authenticates with them.
func (v *ConnectionController) SetCommonCredentials(credentials *common.Credentials) {
	v.mu.lock()
	defer v.mu.unlock()
	v.CommonCreds = credentials
	v.Token = ""
	v.ApiKey = ""
	v.mu.forgetFailure()
}

// ApplyConfigUpdate merges an update into the connection config: new credentials, which
// drop the cached token, and a new URL. Fields left unset keep their values.
func (v *ConnectionController) ApplyConfigUpdate(updated common.ConnectionConfig) {
	v.mu.lock()
	defer v.mu.unlock()
	if !isCredentialsEmpty(updated.Credentials) {
		v.Config.Credentials = updated.Credentials
		v.Token = ""
		v.ApiKey = ""
		v.mu.forgetFailure()
	}
	if updated.ConnectionUrl != "" {
		v.Config.ConnectionUrl = updated.ConnectionUrl
	}
}

var SetBearerTokenForConnectionControllerFunc = setBearerTokenForConnectionController

// SetBearerTokenForConnectionController checks and updates the token if necessary.
func setBearerTokenForConnectionController(v *ConnectionController) *errors.SkyflowError {
	// Validate token or generate a new one if expired or not set.
	// check if apikey or token already initalised
	credToUse, err := setConnectionCredentials(v.Config, v.CommonCreds)
	if err != nil {
		return err
	}
	if v.Token == "" || helpers.Auth().ExpiresWithin(v.Token, helpers.TokenRefreshMargin) {
		logger.Info(logs.GENERATE_BEARER_TOKEN_TRIGGERED)
		token, err := GenerateToken(*credToUse)
		if err != nil {
			return err
		}
		v.Token = *token
	} else {
		logger.Info(logs.REUSE_BEARER_TOKEN)
	}
	return nil
}
func setConnectionCredentials(config *common.ConnectionConfig, builderCreds *common.Credentials) (*common.Credentials, *errors.SkyflowError) {
	// here if credentials are empty in the vaultapi config
	creds := common.Credentials{}
	if config == nil || isCredentialsEmpty(config.Credentials) {
		// here if builder credentials are available
		if builderCreds != nil && !isCredentialsEmpty(*builderCreds) {
			creds = *builderCreds
		} else if envCreds := vaultclient.EnvCredentials(); envCreds != "" {
			// SKYFLOW_CREDENTIALS from the environment, else from ./.env.
			creds.CredentialsString = envCreds
		} else {
			return nil, errors.NewSkyflowError(errors.ErrorCodesEnum(errors.INVALID_INPUT_CODE), errors.EMPTY_CREDENTIALS)
		}
	} else {
		creds = config.Credentials
	}
	return &creds, nil
}

func (v *ConnectionController) Invoke(ctx context.Context, request common.InvokeConnectionRequest) (*common.InvokeConnectionResponse, *errors.SkyflowError) {
	tag := constants.REQUEST_INVOKE_CONN
	logger.Info(logs.INVOKE_CONNECTION_TRIGGERED)
	// Step 1: Validate Configuration
	logger.Info(logs.VALIDATING_INVOKE_CONNECTION_REQUEST)
	er := validation.ValidateInvokeConnectionRequest(request)
	if er != nil {
		return nil, er
	}
	ctx, cancel := helpers.WithCallTimeout(ctx, v.HttpConfig)
	defer cancel()
	authorization, connectionUrl, err := v.prepare(ctx)
	if err != nil {
		return nil, err
	}

	// Step 2: Build Request URL
	requestUrl := buildRequestURL(
		connectionUrl,
		request.PathParams,
	)

	// Step 3: Prepare Request Body
	requestBody, err1 := prepareRequest(
		request,
		requestUrl,
	)
	if err1 != nil {
		logger.Error(fmt.Sprintf(logs.INVALID_REQUEST_HEADERS, tag))
		return nil, errors.NewSkyflowError(errors.INVALID_INPUT_CODE, fmt.Sprintf(errors.UNKNOWN_ERROR, err1.Error()))
	}
	requestBody = requestBody.WithContext(ctx)

	// Step 4: Set Query Params
	err2 := setQueryParams(requestBody, request.QueryParams)
	if err2 != nil {
		logger.Error(fmt.Sprintf(logs.INVALID_QUERY_PARAM, tag))
		return nil, err2
	}

	// Step 5: Set Headers
	setHeaders(requestBody, authorization, request)

	// Step 6: Send Request
	res, requestId, invokeErr := sendRequest(helpers.NewCallClient(v.HttpConfig), requestBody)
	if invokeErr != nil {
		logger.Error(logs.INVOKE_CONNECTION_REQUEST_REJECTED)
		return nil, connectionCallError(helpers.WithoutURL(invokeErr))
	}
	if res.StatusCode == http.StatusUnauthorized {
		v.ResetToken()
	}
	// Ensure response body is closed to prevent resource leaks
	if res.Body != nil {
		defer res.Body.Close()
	}

	metaData := map[string]interface{}{
		constants.REQUEST_ID_KEY:          requestId,
		constants.RESPONSE_KEY_REQUEST_ID: requestId,
	}

	logger.Info(logs.INVOKE_CONNECTION_REQUEST_RESOLVED)
	// Step 7: Parse Response
	if res.StatusCode >= http.StatusOK && res.StatusCode < http.StatusMultipleChoices {
		response := common.InvokeConnectionResponse{Metadata: metaData}
		if res.Body != nil {
			contentType := res.Header.Get("Content-Type")
			data, err := io.ReadAll(res.Body)
			if err != nil {
				logger.Error(logs.INVOKE_CONNECTION_REQUEST_REJECTED)
				return nil, connectionCallError(err)
			}
			if strings.Contains(contentType, string(common.APPLICATIONXML)) || strings.Contains(contentType, string(common.TEXTORXML)) {
				response.Data = string(data)
				return &response, nil
			} else if strings.Contains(contentType, string(common.APPLICATIONORJSON)) || contentType == "" {
				var jsonData interface{}
				err = json.Unmarshal(data, &jsonData)
				if err != nil {
					response.Data = string(data)
					return &response, nil
				} else {
					response.Data = jsonData
					return &response, nil
				}

			} else if strings.Contains(contentType, string(common.TEXTORPLAIN)) {
				response.Data = string(data)
				return &response, nil
			} else if strings.Contains(contentType, string(common.FORMURLENCODED)) {
				// Parse URL-encoded form data
				values, err := url.ParseQuery(string(data))
				if err != nil {
					return nil, errors.NewSkyflowError(errors.INVALID_INPUT_CODE, errors.INVALID_RESPONSE)
				}
				// Convert url.Values to map[string]interface{}
				result := make(map[string]interface{})
				for key, val := range values {
					if len(val) == 1 {
						result[key] = val[0]
					} else {
						result[key] = val
					}
				}
				response.Data = result
				return &response, nil
			} else if strings.Contains(contentType, string(common.FORMDATA)) {
				response.Data = string(data)
				return &response, nil
			} else if strings.Contains(contentType, string(common.TEXTHTML)) {
				response.Data = string(data)
				return &response, nil
			} else {
				response.Data = string(data)
				return &response, nil
			}
		}
		return &response, nil
	}
	if res.Body == nil {
		return nil, errors.SkyflowApiError(*res)
	}
	// SkyflowApiError doesn't report why reading the body failed, so the reader records it.
	body := &readErrorRecorder{ReadCloser: res.Body}
	res.Body = body
	apiErr := errors.SkyflowApiError(*res)
	if body.err != nil {
		logger.Error(logs.INVOKE_CONNECTION_REQUEST_REJECTED)
		return nil, connectionCallError(body.err)
	}
	return nil, apiErr
}

// connectionCallError is the error of a connection call that got no complete response, such
// as one that timed out. It keeps cause, so callers can match it with errors.Is.
func connectionCallError(cause error) *errors.SkyflowError {
	return ce.NewSkyflowErrorWithCause(errors.INVALID_INPUT_CODE, fmt.Sprintf(errors.UNKNOWN_ERROR, cause.Error()), cause)
}

// readErrorRecorder records the error, other than io.EOF, that ended reading a response body.
type readErrorRecorder struct {
	io.ReadCloser
	err error
}

func (r *readErrorRecorder) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

// Utility Functions
func buildRequestURL(baseURL string, pathParams map[string]string) string {
	for key, value := range pathParams {
		baseURL = strings.Replace(baseURL, fmt.Sprintf("{%s}", key), value, -1)
	}
	return baseURL
}
func prepareRequest(request common.InvokeConnectionRequest, url string) (*http.Request, error) {
	var body io.Reader
	var writer *multipart.Writer
	var contentType string
	shouldSetContentType := true

	contentType = detectContentType(request.Headers)

	// If no content-type and body is an object, default to JSON
	if contentType == string(common.APPLICATIONORJSON) && request.Body != nil {
		if _, ok := request.Body.(map[string]interface{}); ok {
			contentType = string(common.APPLICATIONORJSON)
		}
	}

	switch contentType {
	case string(common.APPLICATIONORJSON):
		if strBody, ok := request.Body.(string); ok {
			body = strings.NewReader(strBody)
		} else if bodyMap, ok := request.Body.(map[string]interface{}); ok {
			data, err := json.Marshal(bodyMap)
			if err != nil {
				return nil, err
			}
			body = strings.NewReader(string(data))
		} else if request.Body != nil {
			if strBody, ok := request.Body.(string); ok {
				body = strings.NewReader(strBody)
			} else {
				body = strings.NewReader(fmt.Sprintf(formatValue, request.Body))
			}
		}

	case string(common.FORMURLENCODED):
		if bodyMap, ok := request.Body.(map[string]interface{}); ok {
			urlParams := buildURLEncodedParams(bodyMap)
			body = strings.NewReader(urlParams.Encode())
		} else if strBody, ok := request.Body.(string); ok {
			body = strings.NewReader(strBody)
		} else if request.Body != nil {
			body = strings.NewReader(fmt.Sprintf(formatValue, request.Body))
		}

	case string(common.FORMDATA):
		buffer := new(bytes.Buffer)
		writer = multipart.NewWriter(buffer)

		if bodyMap, ok := request.Body.(map[string]interface{}); ok {
			for key, value := range bodyMap {
				if value == nil {
					continue
				}

				// Check if value is *os.File or io.Reader for file uploads
				if file, ok := value.(*os.File); ok {
					// Handle *os.File - create form file
					part, err := writer.CreateFormFile(key, file.Name())
					if err != nil {
						return nil, err
					}
					if _, err := io.Copy(part, file); err != nil {
						return nil, err
					}
				} else if reader, ok := value.(io.Reader); ok {
					// Handle io.Reader - create form file with generic name
					part, err := writer.CreateFormFile(key, key)
					if err != nil {
						return nil, err
					}
					if _, err := io.Copy(part, reader); err != nil {
						return nil, err
					}
				} else if nestedMap, ok := value.(map[string]interface{}); ok {
					// Check if value is a map/object - stringify it as JSON
					jsonData, err := json.Marshal(nestedMap)
					if err != nil {
						return nil, err
					}
					if err := writer.WriteField(key, string(jsonData)); err != nil {
						return nil, err
					}
				} else if arr, ok := value.([]interface{}); ok {
					// Handle arrays - stringify as JSON
					jsonData, err := json.Marshal(arr)
					if err != nil {
						return nil, err
					}
					if err := writer.WriteField(key, string(jsonData)); err != nil {
						return nil, err
					}
				} else {
					// Handle primitive values - convert to string
					if err := writer.WriteField(key, fmt.Sprintf(formatValue, value)); err != nil {
						return nil, err
					}
				}
			}
		} else if strBody, ok := request.Body.(string); ok {
			// If body is already a string, use it as-is (though this is unusual for multipart)
			body = strings.NewReader(strBody)
			writer = nil                 // Don't use multipart writer for string body
			shouldSetContentType = false // Keep user's content-type
		} else if request.Body != nil {
			// For other types, convert to string
			body = strings.NewReader(fmt.Sprintf(formatValue, request.Body))
			writer = nil
			shouldSetContentType = false
		}

		if writer != nil {
			writer.Close()
			body = buffer
			contentType = writer.FormDataContentType() // set with boundary
			shouldSetContentType = true                // Force set with boundary
		}

	case string(common.APPLICATIONXML), string(common.TEXTORXML):
		if strBody, ok := request.Body.(string); ok {
			// Body is already a string (raw XML)
			body = strings.NewReader(strBody)
		} else if bodyMap, ok := request.Body.(map[string]interface{}); ok {
			// Convert map to XML
			data, err := mapToXML(bodyMap)
			if err != nil {
				return nil, err
			}
			body = bytes.NewReader(data)
		} else {
			// throw error for unsupported body type
			return nil, errors.NewSkyflowError(errors.INVALID_INPUT_CODE, errors.INVALID_XML_FORMAT)
		}

	case string(common.TEXTORPLAIN):
		if strBody, ok := request.Body.(string); ok {
			body = strings.NewReader(strBody)
		} else if request.Body != nil {
			body = strings.NewReader(fmt.Sprintf(formatValue, request.Body))
		}
	case string(common.TEXTHTML):
		if strBody, ok := request.Body.(string); ok {
			body = strings.NewReader(strBody)
		} else if bodyMap, ok := request.Body.(map[string]interface{}); ok {
			// send map as json in body
			data, err := json.Marshal(bodyMap)
			if err != nil {
				return nil, err
			}
			body = strings.NewReader(string(data))
		} else if request.Body != nil {
			body = strings.NewReader(fmt.Sprintf(formatValue, request.Body))
		}

	default:
		if strBody, ok := request.Body.(string); ok {
			body = strings.NewReader(strBody)
		} else if request.Body != nil {
			if bodyMap, ok := request.Body.(map[string]interface{}); ok {
				data, err := json.Marshal(bodyMap)
				if err != nil {
					return nil, err
				}
				body = strings.NewReader(string(data))
			} else {
				body = strings.NewReader(fmt.Sprintf(formatValue, request.Body))
			}
		}
	}
	if request.Method == "" {
		request.Method = common.POST
	}

	request1, err := http.NewRequest(string(request.Method), url, body)
	if err != nil {
		return nil, err
	}

	// Set content-type header
	if shouldSetContentType && contentType != "" {
		request1.Header.Set("content-type", contentType)
	}
	return request1, nil
}

// buildURLEncodedParams converts a map to URL encoded params matching Node.js URLSearchParams behavior
func buildURLEncodedParams(data map[string]interface{}) *url.Values {
	params := url.Values{}

	for key, value := range data {
		if value == nil {
			continue
		}

		// Check if value is a map (nested object)
		if nestedMap, ok := value.(map[string]interface{}); ok {
			for nestedKey, nestedValue := range nestedMap {
				paramKey := fmt.Sprintf("%s[%s]", key, nestedKey)
				params.Add(paramKey, fmt.Sprintf(formatValue, nestedValue))
			}
		} else if arr, ok := value.([]interface{}); ok {
			// Handle arrays
			for _, item := range arr {
				params.Add(key, fmt.Sprintf(formatValue, item))
			}
		} else {
			// Handle primitive values
			params.Add(key, fmt.Sprintf(formatValue, value))
		}
	}

	return &params
}

func detectContentType(headers map[string]string) string {
	for key, value := range headers {
		if strings.ToLower(key) == constants.HEADER_CONTENT_TYPE {
			return value
		}
	}
	return string(common.APPLICATIONORJSON)
}
func setQueryParams(request *http.Request, queryParams map[string]interface{}) *errors.SkyflowError {
	query := request.URL.Query()
	for key, value := range queryParams {
		switch v := value.(type) {
		case int:
			query.Set(key, strconv.Itoa(v))
		case int8:
			query.Set(key, strconv.FormatInt(int64(v), intBase))
		case int16:
			query.Set(key, strconv.FormatInt(int64(v), intBase))
		case int32:
			query.Set(key, strconv.FormatInt(int64(v), intBase))
		case int64:
			query.Set(key, strconv.FormatInt(v, intBase))
		case uint:
			query.Set(key, strconv.FormatUint(uint64(v), intBase))
		case uint8:
			query.Set(key, strconv.FormatUint(uint64(v), intBase))
		case uint16:
			query.Set(key, strconv.FormatUint(uint64(v), intBase))
		case uint32:
			query.Set(key, strconv.FormatUint(uint64(v), intBase))
		case uint64:
			query.Set(key, strconv.FormatUint(v, intBase))
		case float32:
			query.Set(key, strconv.FormatFloat(float64(v), 'f', -1, float32BitSize))
		case float64:
			query.Set(key, strconv.FormatFloat(v, 'f', -1, 64))
		case string:
			query.Set(key, v)
		case bool:
			query.Set(key, strconv.FormatBool(v))
		default:
			return errors.NewSkyflowError(errors.INVALID_INPUT_CODE, errors.INVALID_QUERY_PARAM)
		}
	}
	request.URL.RawQuery = query.Encode()
	return nil
}
func setHeaders(request *http.Request, authorization string, invokeRequest common.InvokeConnectionRequest) {
	request.Header.Set(constants.HEADER_AUTHORIZATION, authorization)

	// Only set default content-type if not already set (preserve multipart boundary)
	if request.Header.Get(constants.HEADER_CONTENT_TYPE) == "" {
		request.Header.Set(constants.HEADER_CONTENT_TYPE, constants.CONTENT_TYPE_JSON)
	}

	for key, value := range invokeRequest.Headers {
		// Skip content-type from user headers to preserve the one set in prepareRequest (especially multipart boundaries)
		if strings.ToLower(key) == constants.HEADER_CONTENT_TYPE {
			continue
		}
		request.Header.Set(key, value)
	}
}

// sendRequest sends a connection request, bounded by the client's Timeout, else the SDK's
// default.
func sendRequest(client helpers.CallClient, request *http.Request) (*http.Response, string, error) {
	response, err := client.Do(request)
	requestId := ""
	if response != nil {
		requestId = response.Header.Get(constants.RESPONSE_HEADER_REQUEST_ID)
	}
	if err != nil {
		return nil, requestId, err
	}
	return response, requestId, nil
}

// mapToXML converts a map[string]interface{} to XML format
func mapToXML(data map[string]interface{}) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>")
	buf.WriteString("<request>")

	for key, value := range data {
		writeXMLElement(&buf, key, value)
	}

	buf.WriteString("</request>")
	return buf.Bytes(), nil
}

// writeXMLElement recursively writes XML elements with proper escaping
func writeXMLElement(buf *bytes.Buffer, key string, value interface{}) {
	if value == nil {
		buf.WriteString(fmt.Sprintf("<%s/>", key))
		return
	}

	switch v := value.(type) {
	case map[string]interface{}:
		buf.WriteString(fmt.Sprintf("<%s>", key))
		for k, val := range v {
			writeXMLElement(buf, k, val)
		}
		buf.WriteString(fmt.Sprintf("</%s>", key))
	case []interface{}:
		for _, item := range v {
			writeXMLElement(buf, key, item)
		}
	default:
		// Escape special XML characters
		escapedValue := escapeXML(fmt.Sprintf(formatValue, v))
		buf.WriteString(fmt.Sprintf("<%s>%s</%s>", key, escapedValue, key))
	}
}

// escapeXML escapes special XML characters
func escapeXML(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "\"", "&quot;")
	s = strings.ReplaceAll(s, "'", "&apos;")
	return s
}

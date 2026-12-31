package errors

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"

	ce "github.com/skyflowapi/skyflow-go/common/errors"
)

// SkyflowError is implemented once in skyflow-go/common/errors and shared by
// every SDK in this repository. The alias keeps it the same type under v2's
// import path, so existing v2 code and error handling are unaffected.
type SkyflowError = ce.SkyflowError

func NewSkyflowError(code ErrorCodesEnum, message string) *SkyflowError {
	return ce.NewSkyflowError(code, message)
}

func SkyflowApiError(responseHeaders http.Response) *SkyflowError {
	return ce.SkyflowApiError(responseHeaders)
}

// SkyflowErrorApi builds the error of a failed API call. A call that got no response, or
// whose response was cut off, such as one that timed out, keeps the network error as its
// cause, so callers can match it with errors.Is, e.g. context.DeadlineExceeded. Its message
// leaves out the request URL, whose path and query can hold sensitive values.
func SkyflowErrorApi(err error, header http.Header) *SkyflowError {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return ce.NewSkyflowErrorWithCause(INVALID_INPUT_CODE, urlErr.Err.Error(), urlErr.Err)
	}
	// An error while reading the response body isn't wrapped in a url.Error.
	var netErr net.Error
	if errors.As(err, &netErr) || errors.Is(err, context.Canceled) {
		return ce.NewSkyflowErrorWithCause(INVALID_INPUT_CODE, err.Error(), err)
	}
	return ce.SkyflowErrorApi(err, header)
}

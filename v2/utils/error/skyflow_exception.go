package errors

import (
	"errors"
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

// SkyflowErrorApi builds the error of a failed API call. A call that got no response, such
// as one that timed out, keeps the transport error as its cause, so callers can match it
// with errors.Is, e.g. context.DeadlineExceeded. Its message leaves out the request URL,
// whose path and query can hold sensitive values.
func SkyflowErrorApi(err error, header http.Header) *SkyflowError {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return ce.NewSkyflowErrorWithCause(INVALID_INPUT_CODE, urlErr.Err.Error(), urlErr.Err)
	}
	return ce.SkyflowErrorApi(err, header)
}

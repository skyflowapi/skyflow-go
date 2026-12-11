/*
Copyright (c) 2026 Skyflow, Inc.
*/
package common

// Log and error messages that identify a record by its position in the request
// and a response by its HTTP status. They never carry token values or raw
// response bodies, which can lead to or contain sensitive data.
const (
	DETOKENIZING_RECORD       string = "[skyflow] Interface: %s - Detokenizing the record at index %d"
	DETOKENIZE_RECORD_SUCCESS string = "[skyflow] Interface: %s - Successfully detokenized the record at index %d"
	DETOKENIZE_RECORD_FAILED  string = "[skyflow] Interface: %s - Detokenization failed for the record at index %d"
	UNPARSABLE_RESPONSE       string = "[skyflow] Interface: %s - Unable to parse the server response, HTTP status %d"
)

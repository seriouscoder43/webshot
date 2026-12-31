// Package common contains the shared OpenAPI types.
package common

// NewError wraps a public message for a failed request or capture job.
func NewError(message string) *ErrorEnvelope {
	e := new(ErrorEnvelope)
	e.Error.Message = message
	return e
}

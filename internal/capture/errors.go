package capture

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

var ErrSizeLimit = &Failure{Code: "size_limit"}

// Failure separates a public reason from diagnostics that may contain secrets.
type Failure struct {
	Code   string
	Detail string
	Cause  error
}

func (e *Failure) Error() string {
	if e.Cause != nil {
		return e.Cause.Error()
	}

	message, _ := FailureMessage(e.Code, e.Detail)
	return message
}

func (e *Failure) Unwrap() error {
	return e.Cause
}

var failureMessages = map[string]string{
	"crawler_failed":          "capture failed",
	"timeout":                 "capture timed out",
	"canceled":                "capture was canceled",
	"memory_limit":            "capture exceeded RAM limit",
	"scratch_limit":           "capture exceeded temporary storage limit",
	"size_limit":              "capture size limit exceeded",
	"network_limit":           "capture exceeded network traffic limit",
	"browser_start_failed":    "browser could not start",
	"browser_start_timeout":   "browser startup timed out",
	"browser_disconnected":    "browser disconnected during capture",
	"browser_command_timeout": "browser command timed out",
	"browser_event_limit":     "capture exceeded browser event limit",
	"worker_exited":           "capture Pod exited without submitting a result",
	"worker_evicted":          "capture Pod was evicted",
	"url_limit":               "capture encountered a URL exceeding the length limit",
	"invalid_url":             "capture encountered an invalid or disallowed URL",
	"body_missing":            "response body could not be captured",
	"invalid_utf8":            "main document is not UTF-8",
	"metadata_limit":          "capture exceeded metadata limit",
	"invalid_metadata":        "capture returned invalid response metadata",
	"https_required":          "non-HTTPS fetch blocked",
	"denylist":                "link matches a denylist rule",
	"allowlist":               "link matches no allowlist rule",
}

var navigationHTTP = regexp.MustCompile(`^navigation: HTTP [45][0-9]{2}$`)

// Only known browser error names and HTTP statuses can cross the public boundary.
// Free-form navigation text may include a URL, credentials or page content.
var navigationCodes = []string{
	"ERR_ABORTED", "ERR_ACCESS_DENIED", "ERR_ADDRESS_INVALID", "ERR_ADDRESS_UNREACHABLE",
	"ERR_BLOCKED_BY_CLIENT", "ERR_BLOCKED_BY_RESPONSE", "ERR_CACHE_MISS",
	"ERR_CERT_AUTHORITY_INVALID", "ERR_CERT_COMMON_NAME_INVALID", "ERR_CERT_DATE_INVALID",
	"ERR_CERT_INVALID", "ERR_CERT_REVOKED", "ERR_CONNECTION_ABORTED", "ERR_CONNECTION_CLOSED",
	"ERR_CONNECTION_FAILED", "ERR_CONNECTION_REFUSED", "ERR_CONNECTION_RESET", "ERR_CONNECTION_TIMED_OUT",
	"ERR_CONTENT_DECODING_FAILED", "ERR_CONTENT_LENGTH_MISMATCH", "ERR_EMPTY_RESPONSE",
	"ERR_FAILED", "ERR_HTTP2_PROTOCOL_ERROR", "ERR_HTTP_RESPONSE_CODE_FAILURE",
	"ERR_INSUFFICIENT_RESOURCES", "ERR_INTERNET_DISCONNECTED", "ERR_INVALID_RESPONSE",
	"ERR_NAME_NOT_RESOLVED", "ERR_NETWORK_CHANGED", "ERR_NETWORK_ACCESS_DENIED",
	"ERR_PROXY_CONNECTION_FAILED", "ERR_SSL_PROTOCOL_ERROR", "ERR_SSL_VERSION_OR_CIPHER_MISMATCH",
	"ERR_TIMED_OUT", "ERR_TOO_MANY_REDIRECTS", "ERR_TUNNEL_CONNECTION_FAILED",
	"ERR_UNSAFE_PORT", "ERR_UNSAFE_REDIRECT",
}

func safeNavigation(message string) bool {
	code, ok := strings.CutPrefix(message, "navigation: net::")
	return (ok && slices.Contains(navigationCodes, code)) || navigationHTTP.MatchString(message)
}

// FailureMessage returns only approved messages, including recognized navigation errors.
func FailureMessage(code, detail string) (string, bool) {
	if code == "navigation_failed" {
		if safeNavigation(detail) {
			return detail, true
		}

		return "page navigation failed", true
	}

	message, ok := failureMessages[code]
	return message, ok
}

// SafeFailureMessage checks persisted job text before it is exposed by the API.
func SafeFailureMessage(message string) bool {
	if message == "page navigation failed" || safeNavigation(message) {
		return true
	}

	for _, safe := range failureMessages {
		if message == safe {
			return true
		}
	}

	return false
}

func PolicyFailure(reason string) *Failure {
	code := "crawler_failed"
	switch reason {
	case "link matches a denylist rule":
		code = "denylist"
	case "link matches no allowlist rule":
		code = "allowlist"
	}

	return &Failure{Code: code, Cause: errors.New(reason)}
}

// PublicFailure maps an error chain to a stable code and approved message.
// The original error remains available to callers for diagnostics.
func PublicFailure(err error) (code, message string) {
	if failure, ok := errors.AsType[*Failure](err); ok {
		if message, ok := FailureMessage(failure.Code, failure.Detail); ok {
			return failure.Code, message
		}
	}

	code = "crawler_failed"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		code = "timeout"
	case errors.Is(err, context.Canceled):
		code = "canceled"
	case errors.Is(err, syscall.ENOSPC):
		code = "scratch_limit"
	case errors.Is(err, syscall.ENOMEM):
		code = "memory_limit"
	}

	message, _ = FailureMessage(code, "")
	return code, message
}

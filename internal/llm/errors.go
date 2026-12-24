package llm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
)

// Stable error codes shared with the Python backend.
const (
	CodeProviderError       = "PROVIDER_ERROR"
	CodeAPIKeyInvalid       = "API_KEY_INVALID"
	CodeAPIKeyMissing       = "API_KEY_MISSING"
	CodeProviderRateLimited = "PROVIDER_RATE_LIMITED"
	CodeProviderUnavailable = "PROVIDER_UNAVAILABLE"
	CodeModelNotFound       = "MODEL_NOT_FOUND"
)

// Upper-case aliases make the wire codes directly referenceable.
const (
	PROVIDER_ERROR        = CodeProviderError
	API_KEY_INVALID       = CodeAPIKeyInvalid
	API_KEY_MISSING       = CodeAPIKeyMissing
	PROVIDER_RATE_LIMITED = CodeProviderRateLimited
	PROVIDER_UNAVAILABLE  = CodeProviderUnavailable
	MODEL_NOT_FOUND       = CodeModelNotFound
)

// LLMError is a classified provider failure.
type LLMError struct {
	Code       string
	Message    string
	StatusCode int
	Cause      error
}

func (e *LLMError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

func (e *LLMError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is lets errors.Is(err, APIKeyMissingError) match by code.
func (e *LLMError) Is(target error) bool {
	if e == nil || target == nil {
		return false
	}
	var other *LLMError
	if errors.As(target, &other) && other != nil {
		return e.Code == other.Code
	}
	return false
}

// Sentinels for callers that prefer errors.Is.
var (
	ErrProviderError       = &LLMError{Code: CodeProviderError, Message: "provider error"}
	ErrAPIKeyInvalid       = &LLMError{Code: CodeAPIKeyInvalid, Message: "api key invalid"}
	ErrProviderRateLimited = &LLMError{Code: CodeProviderRateLimited, Message: "provider rate limited"}
	ErrProviderUnavailable = &LLMError{Code: CodeProviderUnavailable, Message: "provider unavailable"}
	ErrModelNotFound       = &LLMError{Code: CodeModelNotFound, Message: "model not found"}

	APIKeyMissingError = &LLMError{Code: CodeAPIKeyMissing, Message: "api_key required"}
)

// ClassifyError maps provider/network failures onto stable error codes,
// matching backend/services/llm_service.py classify_llm_error.
func ClassifyError(err error, statusCode int) *LLMError {
	if err == nil {
		return &LLMError{Code: CodeProviderError, Message: "unknown error"}
	}
	var existing *LLMError
	if errors.As(err, &existing) && existing != nil {
		return existing
	}

	effectiveStatus := statusCode
	message := err.Error()
	loweredMessage := strings.ToLower(message)
	errorName := strings.ToLower(fmt.Sprintf("%T", err))

	if effectiveStatus == 401 ||
		strings.Contains(errorName, "authenticationerror") ||
		strings.Contains(loweredMessage, "invalid api key") ||
		strings.Contains(loweredMessage, "incorrect api key") ||
		(strings.Contains(loweredMessage, "api key") &&
			(strings.Contains(loweredMessage, "invalid") || strings.Contains(loweredMessage, "expired"))) {
		return &LLMError{
			Code:       CodeAPIKeyInvalid,
			Message:    message,
			StatusCode: effectiveStatus,
			Cause:      err,
		}
	}

	if effectiveStatus == 404 ||
		strings.Contains(errorName, "notfounderror") ||
		strings.Contains(loweredMessage, "model not found") ||
		strings.Contains(loweredMessage, "unknown model") ||
		(strings.Contains(loweredMessage, "does not exist") && strings.Contains(loweredMessage, "model")) {
		return &LLMError{
			Code:       CodeModelNotFound,
			Message:    message,
			StatusCode: effectiveStatus,
			Cause:      err,
		}
	}

	if effectiveStatus == 429 ||
		strings.Contains(errorName, "ratelimiterror") ||
		strings.Contains(loweredMessage, "rate limit") ||
		strings.Contains(loweredMessage, "too many requests") ||
		strings.Contains(loweredMessage, "quota") {
		return &LLMError{
			Code:       CodeProviderRateLimited,
			Message:    message,
			StatusCode: effectiveStatus,
			Cause:      err,
		}
	}

	var netErr net.Error
	if effectiveStatus >= 500 ||
		strings.Contains(loweredMessage, "timeout") ||
		strings.Contains(loweredMessage, "timed out") ||
		strings.Contains(loweredMessage, "deadline exceeded") ||
		strings.Contains(loweredMessage, "connection") ||
		strings.Contains(loweredMessage, "unavailable") ||
		strings.Contains(loweredMessage, "temporarily down") ||
		strings.Contains(loweredMessage, "service unavailable") ||
		strings.Contains(errorName, "timeouterror") ||
		strings.Contains(errorName, "readtimeout") ||
		strings.Contains(errorName, "connecttimeout") ||
		strings.Contains(errorName, "apiconnectionerror") ||
		strings.Contains(errorName, "apierror") ||
		errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &netErr) && netErr.Timeout()) {
		return &LLMError{
			Code:       CodeProviderUnavailable,
			Message:    message,
			StatusCode: effectiveStatus,
			Cause:      err,
		}
	}

	return &LLMError{
		Code:       CodeProviderError,
		Message:    message,
		StatusCode: effectiveStatus,
		Cause:      err,
	}
}

// IsRetryable reports whether an error is transient (rate limit/unavailable).
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	classified := ClassifyError(err, 0)
	return classified.Code == CodeProviderRateLimited ||
		classified.Code == CodeProviderUnavailable
}

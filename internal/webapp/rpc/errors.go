package rpc

import (
	"errors"
	"net/http"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// ErrorBody is the inner payload of the uniform JSON error envelope.
type ErrorBody struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
}

// ErrorEnvelope is the uniform JSON error response returned by Router.
type ErrorEnvelope struct {
	Error ErrorBody `json:"error"`
}

// APIError is a typed HTTP error serialized into ErrorEnvelope.
type APIError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Error implements the error interface.
func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	return e.Code + ": " + e.Message
}

// NewAPIError constructs an APIError with the given HTTP status, code, and message.
func NewAPIError(status int, code, message string) *APIError {
	return &APIError{
		Status:  status,
		Code:    code,
		Message: message,
	}
}

// ErrBadRequest returns a 400 bad_request APIError.
func ErrBadRequest(message string) *APIError {
	return NewAPIError(http.StatusBadRequest, "bad_request", message)
}

// ErrUnauthorized returns a 401 unauthorized APIError.
func ErrUnauthorized(message string) *APIError {
	return NewAPIError(http.StatusUnauthorized, "unauthorized", message)
}

// ErrForbidden returns a 403 forbidden APIError.
func ErrForbidden(message string) *APIError {
	return NewAPIError(http.StatusForbidden, "forbidden", message)
}

// ErrNotFound returns a 404 not_found APIError.
func ErrNotFound(message string) *APIError {
	return NewAPIError(http.StatusNotFound, "not_found", message)
}

// ErrConflict returns a 409 conflict APIError.
func ErrConflict(message string) *APIError {
	return NewAPIError(http.StatusConflict, "conflict", message)
}

// ErrInternal returns a 500 internal APIError.
func ErrInternal(message string) *APIError {
	return NewAPIError(http.StatusInternalServerError, "internal", message)
}

// errPayloadTooLarge returns a 413 payload_too_large APIError.
func errPayloadTooLarge(message string) *APIError {
	return NewAPIError(http.StatusRequestEntityTooLarge, "payload_too_large", message)
}

// toAPIError converts any error to an *APIError without leaking unexpected internal errors.
func toAPIError(err error) *APIError {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr != nil {
		status := apiErr.Status
		if status == 0 {
			status = http.StatusInternalServerError
		}
		code := apiErr.Code
		if code == "" {
			code = "internal"
		}
		return &APIError{
			Status:  status,
			Code:    code,
			Message: apiErr.Message,
		}
	}
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return errPayloadTooLarge("request body exceeds maximum allowed size")
	}
	return ErrInternal("internal server error")
}

// writeError writes err as a uniform JSON ErrorEnvelope and returns the written HTTP status.
func writeError(w http.ResponseWriter, requestID string, err error) int {
	apiErr := toAPIError(err)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(apiErr.Status)
	_ = jsoncodec.NewEncoder(w).Encode(ErrorEnvelope{
		Error: ErrorBody{
			Code:      apiErr.Code,
			Message:   apiErr.Message,
			RequestID: requestID,
		},
	})
	return apiErr.Status
}

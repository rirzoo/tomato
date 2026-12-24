// Package web sets up the HTTP API: the router, /docs, /health and one error format.
package web

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
)

// Error is the only error shape clients ever see:
//
//	{"error": {"code": "illegal_move", "message": "...", "details": ["..."], "retryable": false}}
type Error struct {
	Body   ErrorBody `json:"error"`
	status int
}

type ErrorBody struct {
	Code    string   `json:"code" doc:"Short, stable name for programs to check" example:"illegal_move"`
	Message string   `json:"message" doc:"Explanation for people"`
	Details []string `json:"details" doc:"Each problem found, such as an invalid field; often empty"`
	// Otherwise a client can't tell "busy, come back" from "this will never work".
	Retryable bool `json:"retryable" doc:"Whether the same request may work later. When retrying an order, keep its Idempotency-Key"`
}

func (e *Error) Error() string  { return e.Body.Message }
func (e *Error) GetStatus() int { return e.status }

// Fail builds an error that a handler can return directly.
func Fail(status int, code, message string) error {
	return &Error{Body: ErrorBody{Code: code, Message: message, Details: []string{}, Retryable: retryable(status)}, status: status}
}

// retryable: too many requests, or a problem on our side. Everything else
// fails again until the client changes something.
func retryable(status int) bool { return status == http.StatusTooManyRequests || status >= 500 }

// Huma builds its own errors (invalid input, unexpected failures) through
// NewError. Replacing it gives those the same shape as ours.
func init() {
	huma.NewError = func(status int, message string, errs ...error) huma.StatusError {
		e := &Error{status: status, Body: ErrorBody{Message: message, Details: []string{}, Retryable: retryable(status)}}
		e.Body.Code = strings.ReplaceAll(strings.ToLower(http.StatusText(status)), " ", "_")
		if status == http.StatusUnprocessableEntity {
			e.Body.Code = "invalid_input"
		}
		if status >= 500 {
			// Log the cause, but never show internal details to the client.
			// A client that hung up isn't a failure of ours.
			if err := errors.Join(errs...); err != nil && !errors.Is(err, context.Canceled) {
				slog.Error("request failed", "status", status, "error", err.Error())
			}
			e.Body.Message = "Something went wrong on our side. Please try again."
			return e
		}
		for _, err := range errs {
			if err != nil {
				e.Body.Details = append(e.Body.Details, err.Error())
			}
		}
		return e
	}
}

// WriteError sends an error from code that runs outside a Huma handler.
func WriteError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(Fail(status, code, message))
}

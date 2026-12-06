// Package services — httpx.go: JSON request/response helpers.
package services

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
)

// APIError is the standard error envelope. Details carries machine-readable
// context (e.g. policy breaches) that the UI can render.
type APIError struct {
	Status  int            `json:"-"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

func (e *APIError) Error() string { return e.Message }

func BadRequest(msg string) *APIError {
	return &APIError{Status: http.StatusBadRequest, Code: "bad_request", Message: msg}
}
func Unauthorized(msg string) *APIError {
	return &APIError{Status: http.StatusUnauthorized, Code: "unauthorized", Message: msg}
}
func Forbidden(msg string) *APIError {
	return &APIError{Status: http.StatusForbidden, Code: "forbidden", Message: msg}
}
func NotFound(msg string) *APIError {
	return &APIError{Status: http.StatusNotFound, Code: "not_found", Message: msg}
}
func Conflict(msg string) *APIError {
	return &APIError{Status: http.StatusConflict, Code: "conflict", Message: msg}
}

// Error writes an error response. *APIError keeps its status/code;
// anything else becomes a 500 with a generic message (details are logged).
func Error(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		write(w, apiErr.Status, map[string]any{"error": apiErr})
		return
	}
	if strings.Contains(err.Error(), "SQLSTATE 23514") {
		message := err.Error()
		if index := strings.Index(message, "ERROR: "); index >= 0 {
			message = message[index+7:]
		}
		if index := strings.Index(message, " (SQLSTATE"); index >= 0 {
			message = message[:index]
		}
		write(w, http.StatusBadRequest, map[string]any{"error": BadRequest(message)})
		return
	}
	slog.Error("internal error", "path", r.URL.Path, "err", err)
	write(w, http.StatusInternalServerError, map[string]any{
		"error": &APIError{Status: http.StatusInternalServerError, Code: "internal_error", Message: "something went wrong"},
	})
}

// JSON writes a JSON body with the given status.
func JSON(w http.ResponseWriter, status int, v any) { write(w, status, v) }

// Decode decodes the request body into v, rejecting unknown fields.
func Decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return BadRequest("invalid request body: " + err.Error())
	}
	return nil
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Page holds pagination parameters parsed from the query string.
type Page struct {
	Limit  int
	Offset int
}

// ParsePage reads ?limit= and ?offset= with sane caps.
func ParsePage(r *http.Request) Page {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	return Page{Limit: limit, Offset: offset}
}

// IDFromPath extracts a path value (Go 1.22 mux pattern {id}).
func IDFromPath(r *http.Request, name string) string { return r.PathValue(name) }

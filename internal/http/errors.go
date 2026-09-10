package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/lorelum/agent-platform/internal/storage"
)

type apiErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"status"`
	TraceID string `json:"traceId"`
}

type apiErrorResponse struct {
	Error apiErrorBody `json:"error"`
}

var traceSequence atomic.Uint64

func newTraceID() string {
	return fmt.Sprintf("%x-%x", time.Now().UnixNano(), traceSequence.Add(1))
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	traceID := newTraceID()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Trace-ID", traceID)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(apiErrorResponse{Error: apiErrorBody{
		Code: code, Message: message, Status: status, TraceID: traceID,
	}})
}

func writeMappedAPIError(w http.ResponseWriter, err error) {
	status, code, message := classifyAPIError(err)
	writeAPIError(w, status, code, message)
}

func classifyAPIError(err error) (status int, code, message string) {
	if errors.Is(err, storage.ErrNotFound) {
		return http.StatusNotFound, "NOT_FOUND", "resource not found"
	}
	if errors.Is(err, storage.ErrConflict) {
		return http.StatusConflict, "CONFLICT", "resource conflict"
	}
	if errors.Is(err, storage.ErrInvalid) {
		return http.StatusUnprocessableEntity, "CONFIG_INVALID", "configuration is invalid"
	}
	return http.StatusInternalServerError, "INTERNAL", "internal server error"
}

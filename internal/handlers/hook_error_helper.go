package handlers

import (
	"errors"
	"net/http"

	"github.com/nlstn/go-odata/internal/hookerrors"
	"github.com/nlstn/go-odata/internal/response"
)

// extractHookErrorDetails checks if an error is a HookError and extracts the status code,
// message, and details. If it's a HookError, returns true with the extracted values.
// Otherwise returns false with default values.
func extractHookErrorDetails(err error, defaultStatus int, defaultCode string) (isHookErr bool, status int, message string, details string) {
	var hookErr *hookerrors.HookError
	if !errors.As(err, &hookErr) {
		return false, defaultStatus, defaultCode, err.Error()
	}

	status = hookErr.StatusCode
	if status == 0 {
		status = defaultStatus
	}

	message = hookErr.Message
	if message == "" {
		message = defaultCode
	}

	if hookErr.Err != nil {
		details = hookErr.Err.Error()
	}

	return true, status, message, details
}

// writeHookError writes structured ODataError and HookError responses, using
// the supplied defaults for errors that do not specify a status or message.
func (h *EntityHandler) writeHookError(w http.ResponseWriter, r *http.Request, err error, defaultStatus int, defaultCode string) {
	if err == nil {
		return
	}

	status, odataErr := response.BuildODataErrorResponse(err, defaultStatus, defaultCode)

	if writeErr := response.WriteODataError(w, r, status, odataErr); writeErr != nil {
		h.logger.Error("Error writing error response", "error", writeErr)
	}
}

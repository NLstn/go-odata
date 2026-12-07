package response

import (
	"net/http"
	"strings"

	"github.com/nlstn/go-odata/internal/version"
)

// RequiresSnapshotIsolation recognizes the request precondition defined in
// OData part 1 §8.2.6. Isolation takes precedence over its 4.0 spelling.
func RequiresSnapshotIsolation(header http.Header) bool {
	values := version.HeaderValues(header, "Isolation")
	if len(values) == 0 {
		values = version.HeaderValues(header, "OData-Isolation")
	}
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), "snapshot") {
			return true
		}
	}
	return false
}

// WriteUnsupportedSnapshot rejects the request before it is dispatched.
// A database-level transaction alone cannot guarantee snapshot semantics across pages.
func WriteUnsupportedSnapshot(w http.ResponseWriter, r *http.Request) error {
	return WriteError(w, r, http.StatusPreconditionFailed, "SnapshotIsolationNotSupported", "The service does not support snapshot isolation.")
}

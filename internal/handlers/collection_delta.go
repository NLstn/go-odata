package handlers

import (
	"net/http"

	"github.com/nlstn/go-odata/internal/etag"
	"github.com/nlstn/go-odata/internal/response"
	"github.com/nlstn/go-odata/internal/trackchanges"
	"github.com/nlstn/go-odata/internal/version"
)

// The change log is shared across authorization scopes and cannot reauthorize
// historical events (including deletes). Do not expose it under a policy.
func (h *EntityHandler) deltaAllowedByPolicy() bool {
	return h.policy == nil
}

func (h *EntityHandler) handleDeltaCollection(w http.ResponseWriter, r *http.Request, token string) {
	if !h.deltaAllowedByPolicy() {
		WriteError(w, r, http.StatusForbidden, "Authorization failed",
			"Change tracking is unavailable when an authorization policy is configured")
		return
	}

	if !h.supportsTrackChanges() {
		WriteError(w, r, http.StatusNotImplemented, ErrMsgNotImplemented,
			"Change tracking is not enabled for this entity set")
		return
	}

	entitySet, err := h.tracker.EntitySetFromToken(token)
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidQueryOptions,
			"Invalid $deltatoken value")
		return
	}

	if entitySet != h.metadata.EntitySetName {
		WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidQueryOptions,
			"Delta token does not match the requested entity set")
		return
	}

	events, newToken, err := h.tracker.ChangesSince(token)
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidQueryOptions, err.Error())
		return
	}

	entries := h.buildDeltaEntries(r, events)
	deltaLink := response.BuildDeltaLink(r, newToken)

	if err := response.WriteODataDeltaResponse(w, r, h.metadata.EntitySetName, entries, &deltaLink); err != nil {
		h.logger.Error("Error writing delta response", "error", err)
	}
}

func (h *EntityHandler) buildDeltaEntries(r *http.Request, events []trackchanges.ChangeEvent) []map[string]interface{} {
	metadataLevel := response.GetODataMetadataLevel(r)
	includeMetadata := metadataLevel != "none"
	baseURL := response.BuildBaseURL(r)
	entityTypeAnnotation := ""
	if metadataLevel != "none" {
		entityTypeAnnotation = "#" + h.qualifiedTypeName(h.metadata.EntityName)
	}

	entries := make([]map[string]interface{}, 0, len(events))

	for _, event := range events {
		entityID := response.BuildEntityID(h.metadata.EntitySetName, event.KeyValues)
		resourceID := baseURL + "/" + entityID

		switch event.Type {
		case trackchanges.ChangeTypeAdded, trackchanges.ChangeTypeUpdated:
			entry := make(map[string]interface{})
			for k, v := range event.Data {
				entry[k] = v
			}
			if includeMetadata {
				entry["@odata.id"] = resourceID
				if h.metadata.ETagProperty != nil {
					if etagValue := etag.Generate(event.Data, h.metadata); etagValue != "" {
						entry["@odata.etag"] = etagValue
					}
				}
				if entityTypeAnnotation != "" {
					entry["@odata.type"] = entityTypeAnnotation
				}
			}
			entries = append(entries, entry)
		case trackchanges.ChangeTypeDeleted:
			if version.GetVersion(r.Context()) == (version.Version{Major: 4}) {
				// OData 4.0 JSON §14.2 uses a deleted-entity object, not
				// the 4.01 removed control. Context and plain id are
				// mandatory even when metadata=none.
				entries = append(entries, map[string]interface{}{
					"@odata.context": "#" + h.metadata.EntitySetName + "/$deletedEntity",
					"id":             resourceID,
					"reason":         "deleted",
				})
				continue
			}
			entry := make(map[string]interface{})
			if includeMetadata {
				entry["@odata.id"] = resourceID
				if entityTypeAnnotation != "" {
					entry["@odata.type"] = entityTypeAnnotation
				}
			}
			if metadataLevel == response.MetadataFull {
				entry["@odata.context"] = "#" + h.metadata.EntitySetName + "/$deletedEntity"
			}
			entry["@odata.removed"] = map[string]string{"reason": "deleted"}
			for k, v := range event.KeyValues {
				entry[k] = v
			}
			entries = append(entries, entry)
		}
	}

	return entries
}

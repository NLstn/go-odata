package handlers

import (
	"net/http"
	"reflect"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/preference"
	"github.com/nlstn/go-odata/internal/query"
	"github.com/nlstn/go-odata/internal/response"
)

func (h *EntityHandler) collectionResponseWriter(w http.ResponseWriter, r *http.Request, pref *preference.Preference) func(*query.QueryOptions, interface{}, *int64, *string) error {
	return func(queryOptions *query.QueryOptions, results interface{}, totalCount *int64, nextLink *string) error {
		// Record result count in metrics
		if h.observability != nil {
			ctx := r.Context()
			count := int64(0)
			if results != nil {
				rv := reflect.ValueOf(results)
				if rv.Kind() == reflect.Slice {
					count = int64(rv.Len())
				}
			}
			h.observability.Metrics().RecordResultCount(ctx, h.metadata.EntitySetName, count)
		}

		var deltaLink *string
		if pref.TrackChangesRequested && h.deltaAllowedByPolicy() {
			if !h.supportsTrackChanges() {
				return &collectionRequestError{
					StatusCode: http.StatusNotImplemented,
					ErrorCode:  ErrMsgNotImplemented,
					Message:    "Change tracking is not enabled for this entity set",
				}
			}

			token, err := h.tracker.CurrentToken(h.metadata.EntitySetName)
			if err != nil {
				return &collectionRequestError{
					StatusCode: http.StatusInternalServerError,
					ErrorCode:  ErrMsgInternalError,
					Message:    err.Error(),
				}
			}

			link := response.BuildDeltaLink(r, token)
			deltaLink = &link
			pref.ApplyTrackChanges()
		}

		// Honor odata.allow-entityreferences: mark as applied when the preference is present.
		// The service may return @odata.id references for repeated entities (per OData v4 §8.2.8.1).
		if pref.AllowEntityReferences {
			pref.ApplyAllowEntityReferences()
		}

		// Honor odata.include-annotations: mark as applied when a filter pattern was specified.
		// The annotation filtering is applied during response serialization in the response package.
		if pref.IncludeAnnotations != nil {
			pref.ApplyIncludeAnnotations()
		}

		if pref.OmitValues != nil {
			pref.ApplyOmitValues(true)
		}

		if applied := pref.GetPreferenceApplied(); applied != "" {
			w.Header().Set(HeaderPreferenceApplied, applied)
		}

		selectedNavProps := selectedNavigationProps(queryOptions.Select, h.metadata)

		// Compute the context URL properties for the response.
		// $apply transformations produce a new output shape (e.g. grouped/aggregated properties).
		// $select narrows the shape of the base entity set.
		// Both cases require the context URL to list the output properties in parentheses.
		contextProps := query.ContextPropertiesFromApply(queryOptions.Apply)
		if len(contextProps) == 0 {
			contextProps = queryOptions.Select
		}

		skip := 0
		if queryOptions.Skip != nil {
			skip = *queryOptions.Skip
		}

		results = h.postgresWireTimes(results, h.metadata)
		metadataProvider := h.getMetadataAdapter()
		if err := response.WriteODataCollectionWithNavigationAndSelect(w, response.WithPropertySelectOptions(r, queryOptions, h.metadata), h.metadata.EntitySetName, results, totalCount, nextLink, deltaLink, metadataProvider, queryOptions.Expand, selectedNavProps, h.metadata, contextProps, skip); err != nil {
			h.logger.Error("Error writing OData response", "error", err)
		}

		return nil
	}
}

func selectedNavigationProps(selectedProps []string, entityMetadata *metadata.EntityMetadata) []string {
	if len(selectedProps) == 0 || entityMetadata == nil {
		return nil
	}

	navPropSet := make(map[string]bool)
	for _, propName := range selectedProps {
		propName = strings.TrimSpace(propName)
		if propName == "" {
			continue
		}

		navPropName := propName
		if strings.Contains(propName, "/") {
			parts := strings.SplitN(propName, "/", 2)
			navPropName = strings.TrimSpace(parts[0])
		}

		navProp := entityMetadata.FindNavigationProperty(navPropName)
		if navProp == nil {
			continue
		}

		navPropSet[navProp.Name] = true
		navPropSet[navProp.JsonName] = true
	}

	navProps := make([]string, 0, len(navPropSet))
	for prop := range navPropSet {
		navProps = append(navProps, prop)
	}

	return navProps
}

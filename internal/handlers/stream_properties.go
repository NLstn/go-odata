package handlers

import (
	"fmt"
	"io"
	"mime"
	"net/http"
	"reflect"
	"strings"

	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/response"
	"github.com/nlstn/go-odata/internal/version"
)

// HandleStreamProperty serves a named stream at its canonical property URL.
func (h *EntityHandler) HandleStreamProperty(w http.ResponseWriter, r *http.Request, entityKey string, propertyName string, isValue bool) {
	if isValue {
		WriteError(w, r, http.StatusBadRequest, "Invalid request", "Named stream properties do not support /$value")
		return
	}
	resource := buildEntityResourceDescriptor(h.metadata, entityKey, []string{propertyName})
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !authorizeRequest(w, r, h.policy, resource, auth.OperationRead, h.logger) {
			return
		}
		h.handleGetStreamProperty(w, r, entityKey, propertyName)
	case http.MethodPut:
		if !authorizeRequest(w, r, h.policy, resource, auth.OperationUpdate, h.logger) {
			return
		}
		h.handlePutStreamProperty(w, r, entityKey, propertyName)
	case http.MethodOptions:
		if !authorizeRequest(w, r, h.policy, resource, auth.OperationRead, h.logger) {
			return
		}
		w.Header().Set("Allow", "GET, HEAD, PUT, OPTIONS")
		w.WriteHeader(http.StatusOK)
	default:
		h.writeMethodNotAllowedError(w, r, r.Method, "stream property access", "GET, HEAD, PUT, OPTIONS")
	}
}

// handleGetStreamProperty handles GET requests for stream properties
func (h *EntityHandler) handleGetStreamProperty(w http.ResponseWriter, r *http.Request, entityKey string, propertyName string) {
	// Find and validate the stream property
	prop := h.findStreamProperty(propertyName)
	if prop == nil {
		h.writePropertyNotFoundError(w, r, propertyName)
		return
	}

	if h.metadata.IsVirtual || hasMediaReadOverwrite(h) {
		WriteError(w, r, http.StatusNotImplemented, "Custom stream source", "Named stream access requires native entity reads")
		return
	}

	// Fetch the entity
	entity := reflect.New(h.metadata.EntityType).Interface()
	db, err := h.buildKeyQuery(h.db.WithContext(r.Context()), entityKey)
	if err != nil {
		if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidKey, err.Error()); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}

	scope, opts, err := h.mediaNavigationReadScope(w, r, h.metadata)
	if err != nil {
		return
	}
	db = scope(db)

	if err := db.First(entity).Error; err != nil {
		h.handlePropertyFetchError(w, r, err, entityKey)
		return
	}

	if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptorWithEntity(h.metadata, entityKey, entity, []string{propertyName}), auth.OperationRead, h.logger) {
		return
	}
	if typeCast := GetTypeCast(r.Context()); typeCast != "" && !h.entityMatchesType(entity, typeCast) {
		WriteError(w, r, http.StatusNotFound, ErrMsgEntityNotFound, "The entity does not match the requested type")
		return
	}
	keys := buildKeyValuesFromEntity(h.metadata, entity)
	if !h.mediaNavigationAfterRead(w, r, h.metadata, opts, entity) {
		return
	}
	if !reflect.DeepEqual(keys, buildKeyValuesFromEntity(h.metadata, entity)) {
		WriteError(w, r, http.StatusForbidden, "Authorization failed", "The entity key changed during a read hook")
		return
	}

	// Get stream content and content type
	entityValue := reflect.ValueOf(entity).Elem()

	var content []byte
	var contentType string

	// Try to get stream content using GetStreamProperty method if available
	if method := reflect.ValueOf(entity).MethodByName("GetStreamProperty"); method.IsValid() {
		results := method.Call([]reflect.Value{reflect.ValueOf(propertyName)})
		if len(results) == 3 && results[2].Bool() {
			if results[0].Kind() == reflect.Slice && results[0].Type().Elem().Kind() == reflect.Uint8 {
				content = results[0].Bytes()
			}
			if results[1].Kind() == reflect.String {
				contentType = results[1].String()
			}
		}
	} else {
		// Fallback: read from fields directly
		if prop.StreamContentField != "" {
			contentField := entityValue.FieldByName(prop.StreamContentField)
			if contentField.IsValid() && contentField.Kind() == reflect.Slice {
				content = contentField.Bytes()
			}
		}
		if prop.StreamContentTypeField != "" {
			contentTypeField := entityValue.FieldByName(prop.StreamContentTypeField)
			if contentTypeField.IsValid() && contentTypeField.Kind() == reflect.String {
				contentType = contentTypeField.String()
			}
		}
	}

	if content == nil && contentType == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	negotiationRequest := r
	if version.GetVersion(r.Context()).Is402OrLater() {
		// Protocol 4.02 §11.2.4.1: $format is disregarded for named streams.
		negotiationRequest = r.Clone(r.Context())
		values := negotiationRequest.URL.Query()
		for key := range values {
			if strings.EqualFold(strings.TrimPrefix(key, "$"), "format") {
				values.Del(key)
			}
		}
		negotiationRequest.URL.RawQuery = values.Encode()
	}
	if !response.IsMediaStreamAcceptable(negotiationRequest, contentType) {
		WriteError(w, r, http.StatusNotAcceptable, "Not Acceptable", "The requested representation is not available for this stream")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		if _, err := w.Write(content); err != nil {
			h.logger.Error("Error writing stream content", "error", err)
		}
	}
}

// handlePutStreamProperty handles PUT requests to update stream property content
func (h *EntityHandler) handlePutStreamProperty(w http.ResponseWriter, r *http.Request, entityKey string, propertyName string) {
	// Find and validate the stream property
	prop := h.findStreamProperty(propertyName)
	if prop == nil {
		h.writePropertyNotFoundError(w, r, propertyName)
		return
	}

	content, err := io.ReadAll(r.Body)
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "Invalid stream", "Could not read stream content")
		return
	}

	// Get content type from header
	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	if _, _, err := mime.ParseMediaType(contentType); err != nil {
		WriteError(w, r, http.StatusBadRequest, "Invalid content type", "Invalid stream Content-Type")
		return
	}

	// Fetch the entity
	entity := reflect.New(h.metadata.EntityType).Interface()
	db, err := h.buildKeyQuery(h.db.WithContext(r.Context()), entityKey)
	if err != nil {
		if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidKey, err.Error()); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}

	scope, err := h.navigationPolicyFilter(w, r, h.metadata)
	if err != nil {
		return
	}
	db = scope(db)

	if err := db.First(entity).Error; err != nil {
		h.handlePropertyFetchError(w, r, err, entityKey)
		return
	}

	if typeCast := GetTypeCast(r.Context()); typeCast != "" && !h.entityMatchesType(entity, typeCast) {
		WriteError(w, r, http.StatusNotFound, ErrMsgEntityNotFound, "The entity does not match the requested type")
		return
	}

	// Authorize with entity data
	propertyPath := []string{propertyName}
	if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptorWithEntity(h.metadata, entityKey, entity, propertyPath), auth.OperationUpdate, h.logger) {
		return
	}

	// Update stream content using SetStreamProperty method if available
	entityValue := reflect.ValueOf(entity).Elem()
	if method := reflect.ValueOf(entity).MethodByName("SetStreamProperty"); method.IsValid() {
		results := method.Call([]reflect.Value{
			reflect.ValueOf(propertyName),
			reflect.ValueOf(content),
			reflect.ValueOf(contentType),
		})
		if len(results) > 0 && results[0].Kind() == reflect.Bool && !results[0].Bool() {
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, "Invalid stream property",
				fmt.Sprintf("Failed to set stream property '%s'", propertyName)); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return
		}
	} else {
		// Fallback: update fields directly
		if prop.StreamContentField != "" {
			contentField := entityValue.FieldByName(prop.StreamContentField)
			if contentField.IsValid() && contentField.CanSet() {
				contentField.SetBytes(content)
			}
		}
		if prop.StreamContentTypeField != "" {
			contentTypeField := entityValue.FieldByName(prop.StreamContentTypeField)
			if contentTypeField.IsValid() && contentTypeField.CanSet() {
				contentTypeField.SetString(contentType)
			}
		}
	}

	// Write only the registered stream backing fields; never save a partially
	// loaded entity or overwrite unrelated properties.
	columns := []string{}
	if prop.StreamContentField != "" {
		columns = append(columns, prop.StreamContentField)
	}
	if prop.StreamContentTypeField != "" {
		columns = append(columns, prop.StreamContentTypeField)
	}
	if len(columns) == 0 {
		WriteError(w, r, http.StatusNotImplemented, "Unsupported stream storage", "Stream properties require declared backing fields")
		return
	}
	updateDB, err := h.buildKeyQuery(h.db.WithContext(r.Context()).Model(entity), entityKey)
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidKey, err.Error())
		return
	}
	result := scope(updateDB).Select(columns).Updates(entity)
	if result.Error != nil {
		h.writeDatabaseError(w, r, result.Error)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

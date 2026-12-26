package handlers

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/response"
	"gorm.io/gorm"
)

// HandleMediaEntityValue handles GET, PUT, and OPTIONS requests for media entity binary content (e.g., MediaItems(1)/$value)
func (h *EntityHandler) HandleMediaEntityValue(w http.ResponseWriter, r *http.Request, entityKey string) {
	// Check if the entity is only accessible via navigation properties
	if h.metadata != nil && h.metadata.IsAccessibleOnlyViaNavigation {
		if err := response.WriteError(w, r, http.StatusNotFound, "Entity set not found",
			fmt.Sprintf("'%s' is not a top-level entity set; it can only be accessed via navigation from its parent entity", h.metadata.EntitySetName)); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	// Check if this is actually a media entity
	if !h.metadata.HasStream {
		if err := response.WriteError(w, r, http.StatusBadRequest, "Not a media entity",
			fmt.Sprintf("%s is not a media entity. Only media entities support /$value access", h.metadata.EntitySetName)); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	propertyPath := []string{"$value"}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, propertyPath), auth.OperationRead, h.logger) {
			return
		}
		h.handleGetMediaEntityValue(w, r, entityKey)
	case http.MethodPut:
		h.handlePutMediaEntityValue(w, r, entityKey)
	case http.MethodOptions:
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, propertyPath), auth.OperationRead, h.logger) {
			return
		}
		h.handleOptionsMediaEntityValue(w)
	default:
		if err := response.WriteMethodNotAllowed(w, r, "GET, HEAD, PUT, OPTIONS", ErrMsgMethodNotAllowed,
			fmt.Sprintf("Method %s is not supported for media entity $value", r.Method)); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
	}
}

// handleGetMediaEntityValue handles GET requests for media entity binary content
func (h *EntityHandler) handleGetMediaEntityValue(w http.ResponseWriter, r *http.Request, entityKey string) {
	// Fetch the entity
	entity := reflect.New(h.metadata.EntityType).Interface()
	db, err := h.buildKeyQuery(h.db, entityKey)
	if err != nil {
		if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidKey, err.Error()); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}

	if err := db.First(entity).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			if writeErr := response.WriteError(w, r, http.StatusNotFound, ErrMsgEntityNotFound,
				fmt.Sprintf("Entity with key %s not found", entityKey)); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
		} else {
			if writeErr := response.WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
				fmt.Sprintf("Database error: %v", err)); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
		}
		return
	}

	h.writeMediaEntityStream(w, r, entity)
}

// writeMediaEntityStream writes a resolved, authorized media entity's actual bytes.
func (h *EntityHandler) writeMediaEntityStream(w http.ResponseWriter, r *http.Request, entity interface{}) {
	// Get media content using GetMediaContent method
	var content []byte
	var contentType string

	entityValue := reflect.ValueOf(entity)
	if method := entityValue.MethodByName("GetMediaContent"); method.IsValid() {
		results := method.Call(nil)
		if len(results) > 0 && results[0].Kind() == reflect.Slice {
			content = results[0].Bytes()
		}
	}

	if method := entityValue.MethodByName("GetMediaContentType"); method.IsValid() {
		results := method.Call(nil)
		if len(results) > 0 && results[0].Kind() == reflect.String {
			contentType = results[0].String()
		}
	}

	if contentType == "" {
		contentType = "application/octet-stream"
	}

	// Match the available raw representation, not the structured entity format.
	if !response.IsMediaStreamAcceptable(r, contentType) {
		if err := response.WriteError(w, r, http.StatusNotAcceptable, "Not Acceptable", "The requested format is not supported by this media stream."); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	// Write binary response
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		if _, err := w.Write(content); err != nil {
			h.logger.Error("Error writing media content", "error", err)
		}
	}
}

// handlePutMediaEntityValue handles PUT requests to update media entity binary content
func (h *EntityHandler) handlePutMediaEntityValue(w http.ResponseWriter, r *http.Request, entityKey string) {
	// Read binary content from request body
	content := make([]byte, 0)
	buf := make([]byte, 4096)
	for {
		n, err := r.Body.Read(buf)
		if n > 0 {
			content = append(content, buf[:n]...)
		}
		if err != nil {
			break
		}
	}

	// Get content type from header
	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	// Fetch the entity
	entity := reflect.New(h.metadata.EntityType).Interface()
	db, err := h.buildKeyQuery(h.db, entityKey)
	if err != nil {
		if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidKey, err.Error()); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}

	if err := db.First(entity).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			if writeErr := response.WriteError(w, r, http.StatusNotFound, ErrMsgEntityNotFound,
				fmt.Sprintf("Entity with key %s not found", entityKey)); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
		} else {
			if writeErr := response.WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
				fmt.Sprintf("Database error: %v", err)); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
		}
		return
	}

	// Authorize with entity data
	propertyPath := []string{"$value"}
	if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptorWithEntity(h.metadata, entityKey, entity, propertyPath), auth.OperationUpdate, h.logger) {
		return
	}

	// Update media content using SetMediaContent and SetMediaContentType methods
	entityValue := reflect.ValueOf(entity)

	if method := entityValue.MethodByName("SetMediaContent"); method.IsValid() {
		method.Call([]reflect.Value{reflect.ValueOf(content)})
	}

	if method := entityValue.MethodByName("SetMediaContentType"); method.IsValid() {
		method.Call([]reflect.Value{reflect.ValueOf(contentType)})
	}

	// Save the updated entity back to the database
	// Reuse the existing db query with key-based WHERE clause
	// Use UpdateColumn for specific fields to avoid UNIQUE constraint issues
	// Extract the values we need to update
	entityVal := reflect.ValueOf(entity).Elem()
	updates := make(map[string]interface{})

	// Update Content, ContentType, Size, and ModifiedAt
	for i := 0; i < entityVal.NumField(); i++ {
		field := entityVal.Type().Field(i)
		jsonTag := field.Tag.Get("json")
		// Parse JSON tag to get field name (handle options like json:"field,omitempty")
		fieldName := strings.Split(jsonTag, ",")[0]
		// If JSON tag is "-" (excluded from JSON) or empty (no tag defined), use the struct field name.
		// This is important for fields like "Content" that have json:"-" to exclude them from serialization
		// but still need to be included in database updates.
		if fieldName == "-" || fieldName == "" {
			fieldName = field.Name
		}
		fieldValue := entityVal.Field(i).Interface()

		// Only update specific media-related fields (case-sensitive match)
		if fieldName == "Content" || fieldName == "ContentType" || fieldName == "Size" || fieldName == "ModifiedAt" {
			colName := toSnakeCase(fieldName)
			updates[colName] = fieldValue
		}
	}

	if len(updates) == 0 {
		if writeErr := response.WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
			"No fields to update"); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}

	// Build a fresh key query for the update to avoid any state from previous queries.
	// We use h.db.Model(entity) to specify the table and then build the WHERE clause.
	// Note: We cannot use h.db.Session(&gorm.Session{NewDB: true}) here because that would
	// lose the Model context and cause "WHERE conditions required" errors.
	updateDB, err := h.buildKeyQuery(h.db.Model(entity), entityKey)
	if err != nil {
		if writeErr := response.WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
			fmt.Sprintf("Failed to build update query: %v", err)); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}

	// Use Session with FullSaveAssociations=false to avoid association issues
	if err := updateDB.Session(&gorm.Session{FullSaveAssociations: false}).Updates(updates).Error; err != nil {
		if writeErr := response.WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
			fmt.Sprintf("Failed to update media entity: %v", err)); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// handleOptionsMediaEntityValue handles OPTIONS requests for media entity $value
func (h *EntityHandler) handleOptionsMediaEntityValue(w http.ResponseWriter) {
	w.Header().Set("Allow", "GET, HEAD, PUT, OPTIONS")
	w.WriteHeader(http.StatusOK)
}

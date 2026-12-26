package handlers

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"strconv"
	"time"

	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/response"
	"github.com/nlstn/go-odata/internal/version"
	"gorm.io/gorm"
)

// HandleStructuralProperty handles GET and OPTIONS requests for structural properties (e.g., Products(1)/Name)
// When isValue is true, returns the raw property value without JSON wrapper (e.g., Products(1)/Name/$value)
func (h *EntityHandler) HandleStructuralProperty(w http.ResponseWriter, r *http.Request, entityKey string, propertyName string, isValue bool) {
	propertyPath := []string{propertyName}
	if isValue {
		propertyPath = append(propertyPath, "$value")
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, propertyPath), auth.OperationRead, h.logger) {
			return
		}
		h.handleGetStructuralProperty(w, r, entityKey, propertyName, isValue)
	case http.MethodOptions:
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, propertyPath), auth.OperationRead, h.logger) {
			return
		}
		h.handleOptionsStructuralProperty(w)
	default:
		h.writeMethodNotAllowedError(w, r, r.Method, "property access", "GET, HEAD, OPTIONS")
	}
}

// handleGetStructuralProperty handles GET requests for structural properties
func (h *EntityHandler) handleGetStructuralProperty(w http.ResponseWriter, r *http.Request, entityKey string, propertyName string, isValue bool) {
	// Find and validate the structural property
	prop := h.findStructuralProperty(propertyName)
	if prop == nil {
		h.writePropertyNotFoundError(w, r, propertyName)
		return
	}

	if isValue && prop.IsStringCollection {
		WriteError(w, r, http.StatusBadRequest, "Invalid request", "$value is not supported on collection-valued properties")
		return
	}

	// Fetch property value
	fieldValue, contextPath, err := h.fetchPropertyValue(w, r, entityKey, prop)
	if err != nil {
		return // Error already written
	}

	// Single-valued nullable properties are represented by 204, including
	// raw $value and HEAD. Do not treat nil collection slices as null.
	if ((fieldValue.Kind() == reflect.Ptr || fieldValue.Kind() == reflect.Interface) && fieldValue.IsNil()) || isNullBinary(prop, fieldValue) {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if h.usesPostgresWireTime() {
		fieldValue = postgresWireDateTime(fieldValue, prop)
	}

	// Write response
	if isValue {
		h.writeRawPropertyValue(w, r, prop, fieldValue)
	} else {
		h.writePropertyResponse(w, r, contextPath, prop, fieldValue)
	}
}

// handleOptionsStructuralProperty handles OPTIONS requests for structural properties
func (h *EntityHandler) handleOptionsStructuralProperty(w http.ResponseWriter) {
	w.Header().Set("Allow", "GET, HEAD, OPTIONS")
	w.WriteHeader(http.StatusOK)
}

// fetchPropertyValue fetches a property value from an entity
func (h *EntityHandler) fetchPropertyValue(w http.ResponseWriter, r *http.Request, entityKey string, prop *metadata.PropertyMetadata) (reflect.Value, string, error) {
	entity := reflect.New(h.metadata.EntityType).Interface()

	var db *gorm.DB
	var err error

	// Handle singleton case where entityKey is empty
	if h.metadata.IsSingleton && entityKey == "" {
		// For singletons, we don't use a key query, just fetch the first (and only) record
		db = h.db
	} else {
		// For regular entities, build the key query
		db, err = h.buildKeyQuery(h.db, entityKey)
		if err != nil {
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidKey, err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return reflect.Value{}, "", err
		}
	}

	db = h.applyStructuralPropertySelect(db, prop)

	if err := db.First(entity).Error; err != nil {
		h.handlePropertyFetchError(w, r, err, entityKey)
		return reflect.Value{}, "", err
	}

	entityValue := reflect.ValueOf(entity).Elem()
	fieldValue := entityValue.FieldByName(prop.Name)
	if !fieldValue.IsValid() {
		if err := response.WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
			"Could not access property"); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return reflect.Value{}, "", fmt.Errorf("invalid field")
	}

	return fieldValue, h.propertyContextPath(r, entityKey, entity), nil
}

// handlePropertyFetchError handles errors when fetching a property
func (h *EntityHandler) handlePropertyFetchError(w http.ResponseWriter, r *http.Request, err error, entityKey string) {
	if err == gorm.ErrRecordNotFound {
		var errorMessage string
		if h.metadata.IsSingleton {
			errorMessage = fmt.Sprintf("Singleton '%s' not found", h.metadata.SingletonName)
		} else {
			errorMessage = fmt.Sprintf("Entity with key '%s' not found", entityKey)
		}

		if writeErr := response.WriteError(w, r, http.StatusNotFound, ErrMsgEntityNotFound, errorMessage); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
	} else {
		h.writeDatabaseError(w, r, err)
	}
}

// writePropertyResponse writes a property response with OData context
func (h *EntityHandler) writePropertyResponse(w http.ResponseWriter, r *http.Request, contextPath string, prop *metadata.PropertyMetadata, fieldValue reflect.Value) {
	format, ok := h.negotiatePropertyJSON(w, r)
	if !ok {
		return
	}
	metadataLevel := format.MetadataLevel
	value := propertyJSONValue(fieldValue, prop, format.IEEE754Compatible)
	odataResponse := map[string]interface{}{"value": value}

	// Only include @odata.context for minimal and full metadata (not for none)
	if metadataLevel != "none" {
		contextURL := fmt.Sprintf("%s/$metadata#%s/%s", response.BuildBaseURL(r), contextPath, prop.JsonName)
		odataResponse[ODataContextProperty] = contextURL
	}

	// Set Content-Type with dynamic metadata level
	w.Header().Set(HeaderContentType, format.ContentType)
	w.WriteHeader(http.StatusOK)

	// For HEAD requests, don't write the body
	if r.Method == http.MethodHead {
		return
	}

	if err := json.NewEncoder(w).Encode(odataResponse); err != nil {
		h.logger.Error("Error writing property response", "error", err)
	}
}

// negotiatePropertyJSON rejects an unsupported representation before writing a
// successful status or body.
func (h *EntityHandler) negotiatePropertyJSON(w http.ResponseWriter, r *http.Request) (response.PropertyJSONFormat, bool) {
	format := response.NegotiatePropertyJSON(r)
	if format.ContentType == "" {
		if err := response.WriteError(w, r, http.StatusNotAcceptable, "Not Acceptable", "The requested format is not supported by this property."); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return format, false
	}
	return format, true
}

func propertyJSONValue(value reflect.Value, prop *metadata.PropertyMetadata, ieee bool) interface{} {
	if prop != nil && prop.IsStringCollection {
		return response.StringCollectionJSONValue(value)
	}
	value = dereferenceValue(value)
	if !value.IsValid() {
		return nil
	}
	primitive, ok := prop.EffectivePrimitiveType()
	if !ok {
		if inferred, err := metadata.PrimitiveTypeFromGoType(value.Type()); err == nil {
			primitive = inferred
		}
	}
	if ieee && primitive == metadata.PrimitiveTypeInt64 {
		switch value.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return strconv.FormatInt(value.Int(), 10)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return strconv.FormatUint(value.Uint(), 10)
		}
	}
	return response.EncodeEdmBinary(normalizeDecimalForJSON(enumFieldValue(value, prop), ieee))
}

// propertyContextPath uses canonical, unescaped key literals for 4.02
// context fragments, regardless of how the request addressed the entity.
func (h *EntityHandler) propertyContextPath(r *http.Request, entityKey string, entity interface{}) string {
	if version.GetVersion(r.Context()).Is402OrLater() {
		if h.metadata.IsSingleton {
			return h.metadata.SingletonName
		}
		if path := response.BuildEntityIDFromEntity(h.metadata.EntitySetName, entity, h.metadata.KeyProperties); path != "" {
			return path
		}
	}
	return fmt.Sprintf("%s(%s)", h.metadata.EntitySetName, entityKey)
}

// A nil Edm.Binary is a single-valued null, unlike a nil collection.
func isNullBinary(prop *metadata.PropertyMetadata, value reflect.Value) bool {
	value = dereferenceValue(value)
	if !value.IsValid() || value.Kind() != reflect.Slice || !value.IsNil() || value.Type().Elem().Kind() != reflect.Uint8 {
		return false
	}
	if prop == nil {
		return value.Type() != metadata.JSONRawMessageType
	}
	primitive, ok := prop.EffectivePrimitiveType()
	return ok && primitive == metadata.PrimitiveTypeBinary
}

// writeRawPropertyValue writes a property value in raw format for /$value requests
func (h *EntityHandler) writeRawPropertyValue(w http.ResponseWriter, r *http.Request, prop *metadata.PropertyMetadata, fieldValue reflect.Value) {
	// A collection is not a single primitive value, even if it is empty.
	if prop != nil && prop.IsStringCollection {
		WriteError(w, r, http.StatusBadRequest, "Invalid request", "$value is not supported on collection-valued properties")
		return
	}
	// Nullable non-null pointers contain the primitive value; formatting the
	// pointer directly would return its address rather than its value.
	fieldValue = dereferenceValue(fieldValue)
	if !fieldValue.IsValid() || isNullBinary(prop, fieldValue) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Raw non-binary primitive values use text/plain. A time.Time must use
	// the DateTimeOffset lexical representation, not Go's diagnostic String().
	contentType := ContentTypePlainText
	var content []byte
	if fieldValue.Kind() == reflect.Slice && fieldValue.Type().Elem().Kind() == reflect.Uint8 {
		contentType = binaryRawContentType(prop)
		content = fieldValue.Bytes()
	} else if t, ok := fieldValue.Interface().(time.Time); ok {
		content = []byte(t.Format(time.RFC3339Nano))
	} else {
		content = []byte(rawPrimitiveText(fieldValue, prop))
	}

	// The bytes are already encoded; accept only the available representation.
	// This also applies $format precedence, exact q=0 exclusions and charset
	// negotiation consistently with raw media streams.
	if !response.IsMediaStreamAcceptable(r, contentType) {
		if err := response.WriteError(w, r, http.StatusNotAcceptable, "Not Acceptable", "The requested format is not supported by this property."); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}
	w.Header().Set(HeaderContentType, contentType)
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		if _, err := w.Write(content); err != nil {
			h.logger.Error("Error writing raw property value", "error", err)
		}
	}
}

// A constant Core.MediaType annotation is the protocol's declared default
// for Edm.Binary. Keep the existing contenttype struct tag as a fallback.
func binaryRawContentType(prop *metadata.PropertyMetadata) string {
	if prop != nil {
		for _, ann := range prop.Annotations.GetByTerm(metadata.CoreMediaType) {
			if value, ok := ann.Value.(string); ok && value != "" && ann.Qualifier == "" {
				return value
			}
		}
		if prop.ContentType != "" {
			return prop.ContentType
		}
	}
	return "application/octet-stream"
}

func rawPrimitiveText(value reflect.Value, prop *metadata.PropertyMetadata) string {
	edmType, ok := prop.EffectivePrimitiveType()
	if !ok {
		inferred, err := metadata.PrimitiveTypeFromGoType(value.Type())
		if err == nil {
			edmType = inferred
		}
	}
	if (edmType == metadata.PrimitiveTypeSingle || edmType == metadata.PrimitiveTypeDouble) &&
		(value.Kind() == reflect.Float32 || value.Kind() == reflect.Float64) {
		switch number := value.Float(); {
		case math.IsInf(number, 1):
			return "INF"
		case math.IsInf(number, -1):
			return "-INF"
		case math.IsNaN(number):
			return "NaN"
		}
	}
	return fmt.Sprint(value.Interface())
}

// applyStructuralPropertySelect applies SELECT clause to fetch only the structural property and key columns
func (h *EntityHandler) applyStructuralPropertySelect(db *gorm.DB, prop *metadata.PropertyMetadata) *gorm.DB {
	// Build select columns list: property + all key properties
	// Use struct field names - GORM will handle column name conversion
	selectColumns := []string{prop.Name}
	for _, keyProp := range h.metadata.KeyProperties {
		// Avoid duplicates if the property itself is a key
		if keyProp.Name != prop.Name {
			selectColumns = append(selectColumns, keyProp.Name)
		}
	}
	return db.Select(selectColumns)
}

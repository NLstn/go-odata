package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/etag"
	"github.com/nlstn/go-odata/internal/preference"
	"github.com/nlstn/go-odata/internal/query"
	"github.com/nlstn/go-odata/internal/response"
	"github.com/nlstn/go-odata/internal/trackchanges"
	"github.com/nlstn/go-odata/internal/version"
	"go.opentelemetry.io/otel/trace"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var errETagMismatch = errors.New("etag mismatch")
var errAuthorizationDenied = errors.New("authorization denied")

// prepareETagMutation checks the request against the fetched version and adds
// that version to the write predicate. The predicate closes the gap between
// the read and the mutation, even when both run inside a transaction.
func (h *EntityHandler) prepareETagMutation(w http.ResponseWriter, r *http.Request, tx *gorm.DB, entity interface{}) (*gorm.DB, error) {
	property := h.metadata.ETagProperty
	ifMatch := strings.TrimSpace(r.Header.Get(HeaderIfMatch))
	ifNoneMatch := strings.TrimSpace(r.Header.Get(HeaderIfNoneMatch))
	// The caller has already fetched an existing resource. Wildcard
	// preconditions test resource existence, not whether an ETag is exposed.
	if ifNoneMatch == "*" {
		return nil, h.writeETagConflict(w, r, http.StatusPreconditionFailed)
	}
	if property == nil {
		// An existing resource without a validator satisfies If-Match: *,
		// but cannot match a concrete validator.
		if ifMatch != "" && ifMatch != "*" {
			return nil, h.writeETagConflict(w, r, http.StatusPreconditionFailed)
		}
		return tx, nil
	}

	currentETag := etag.Generate(entity, h.metadata)
	if (ifMatch != "*" && !etag.Match(ifMatch, currentETag)) || !etag.NoneMatch(ifNoneMatch, currentETag) {
		return nil, h.writeETagConflict(w, r, http.StatusPreconditionFailed)
	}

	value := reflect.Indirect(reflect.ValueOf(entity)).FieldByName(property.FieldName)
	if !value.IsValid() || !value.CanInterface() || property.ColumnName == "" {
		return nil, fmt.Errorf("cannot read ETag property %q", property.FieldName)
	}
	return tx.Where(clause.Eq{Column: clause.Column{Name: property.ColumnName}, Value: value.Interface()}), nil
}

func (h *EntityHandler) verifyETagMutation(w http.ResponseWriter, r *http.Request, result *gorm.DB) error {
	if h.metadata.ETagProperty == nil || result.RowsAffected != 0 {
		return nil
	}
	if r.Header.Get(HeaderIfMatch) != "" || r.Header.Get(HeaderIfNoneMatch) != "" {
		return h.writeETagConflict(w, r, http.StatusPreconditionFailed)
	}
	return h.writeETagConflict(w, r, http.StatusConflict)
}

func (h *EntityHandler) writeETagConflict(w http.ResponseWriter, r *http.Request, status int) error {
	code, detail := ErrMsgPreconditionFailed, ErrDetailPreconditionFailed
	if status == http.StatusConflict {
		code, detail = "Conflict", "The entity changed while the request was being processed"
	}
	if err := response.WriteError(w, r, status, code, detail); err != nil {
		h.logger.Error("Error writing error response", "error", err)
	}
	return newTransactionHandledError(errETagMismatch)
}

// handleDeleteEntity handles DELETE requests for individual entities
func (h *EntityHandler) handleDeleteEntity(w http.ResponseWriter, r *http.Request, entityKey string) {
	ctx := r.Context()

	// Start tracing span for delete operation
	var span trace.Span
	if h.observability != nil {
		tracer := h.observability.Tracer()
		ctx, span = tracer.StartEntityDelete(ctx, h.metadata.EntitySetName, entityKey)
		defer span.End()
		r = r.WithContext(ctx)
	}

	// Check if there's an overwrite handler
	if h.overwrite.hasDelete() {
		if !h.enforceDeleteRestrictions(w, r) {
			return
		}
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, nil), auth.OperationDelete, h.logger) {
			return
		}
		h.handleDeleteEntityOverwrite(w, r, entityKey)
		return
	}

	// Check if this is a virtual entity without overwrite handler
	if h.metadata.IsVirtual {
		if err := response.WriteMethodNotAllowed(w, r, "GET, HEAD, DELETE, PATCH, PUT, OPTIONS", ErrMsgMethodNotAllowed,
			"Virtual entities require an overwrite handler for Delete operation"); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	if !h.enforceDeleteRestrictions(w, r) {
		return
	}

	var (
		entity       interface{}
		changeEvents []changeEvent
	)

	if err := h.runInTransaction(ctx, r, func(tx *gorm.DB, hookReq *http.Request) error {
		fetched, err := h.fetchAndVerifyEntity(tx, entityKey, w, r)
		if err != nil {
			return newTransactionHandledError(err)
		}
		entity = fetched

		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptorWithEntity(h.metadata, entityKey, entity, nil), auth.OperationDelete, h.logger) {
			return newTransactionHandledError(errAuthorizationDenied)
		}

		mutationDB, err := h.prepareETagMutation(w, r, tx, entity)
		if err != nil {
			return err
		}

		if err := h.callBeforeDelete(entity, hookReq); err != nil {
			h.writeHookError(w, r, err, http.StatusForbidden, "Authorization failed")
			return newTransactionHandledError(err)
		}

		// SQL Server does not support GORM's composite-key tuple IN predicate.
		// Keep the normal GORM delete (including hooks and soft-delete clauses).
		if mutationDB.Name() == "sqlserver" {
			mutationDB = mutationDB.Clauses(sqlServerDeleteWhere{})
		}
		result := mutationDB.Delete(entity)
		if result.Error != nil {
			h.writeDeleteDatabaseError(w, r, result.Error)
			return newTransactionHandledError(result.Error)
		}
		if err := h.verifyETagMutation(w, r, result); err != nil {
			return err
		}

		if err := h.callAfterDelete(entity, hookReq); err != nil {
			h.logger.Error("AfterDelete hook failed", "error", err)
		}

		changeEvents = append(changeEvents, changeEvent{entity: entity, changeType: trackchanges.ChangeTypeDeleted})
		return nil
	}); err != nil {
		if isTransactionHandled(err) {
			return
		}
		h.writeDatabaseError(w, r, err)
		return
	}

	h.finalizeChangeEvents(ctx, changeEvents)

	// Invalidate the entity cache so that subsequent reads reflect the deletion.
	h.invalidateCache()

	w.WriteHeader(http.StatusNoContent)
}

// handlePatchEntity handles PATCH requests for individual entities
func (h *EntityHandler) handlePatchEntity(w http.ResponseWriter, r *http.Request, entityKey string) {
	ctx := r.Context()

	// Start tracing span for patch operation
	var span trace.Span
	if h.observability != nil {
		tracer := h.observability.Tracer()
		ctx, span = tracer.StartEntityPatch(ctx, h.metadata.EntitySetName, entityKey)
		defer span.End()
		r = r.WithContext(ctx)
	}

	// Check if there's an overwrite handler
	if h.overwrite.hasUpdate() {
		if !h.enforceUpdateRestrictions(w, r, "PATCH") {
			return
		}
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, nil), auth.OperationUpdate, h.logger) {
			return
		}
		h.handleUpdateEntityOverwrite(w, r, entityKey, false)
		return
	}

	// Check if this is a virtual entity without overwrite handler
	if h.metadata.IsVirtual {
		if err := response.WriteMethodNotAllowed(w, r, "GET, HEAD, DELETE, PATCH, PUT, OPTIONS", ErrMsgMethodNotAllowed,
			"Virtual entities require an overwrite handler for Update operation"); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	if !h.enforceUpdateRestrictions(w, r, "PATCH") {
		return
	}

	// Validate Content-Type header
	if err := validateContentType(w, r); err != nil {
		return
	}

	pref := preference.ParsePrefer(r)
	if pref.ShouldReturnContent(false) && !response.IsAcceptableFormat(r) {
		WriteError(w, r, http.StatusNotAcceptable, "Not Acceptable", "The requested format is not supported. Only application/json and application/atom+xml are supported for data responses.")
		return
	}

	var (
		entity       interface{}
		changeEvents []changeEvent
	)

	if err := h.runInTransaction(ctx, r, func(tx *gorm.DB, hookReq *http.Request) error {
		entity = reflect.New(h.metadata.EntityType).Interface()

		db, err := h.buildKeyQuery(tx, entityKey)
		if err != nil {
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidKey, err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}

		if err := db.First(entity).Error; err != nil {
			h.handleFetchError(w, r, err, entityKey)
			return newTransactionHandledError(err)
		}

		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptorWithEntity(h.metadata, entityKey, entity, nil), auth.OperationUpdate, h.logger) {
			return newTransactionHandledError(errAuthorizationDenied)
		}

		mutationDB, err := h.prepareETagMutation(w, r, tx, entity)
		if err != nil {
			return err
		}

		updateData, err := h.parsePatchRequestBody(r, w)
		if err != nil {
			return newTransactionHandledError(err)
		}

		if err := h.decodeBinaryPropertiesInPlace(updateData); err != nil {
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidRequestBody, err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}

		if err := h.validateKeyPropertiesNotUpdated(updateData, w, r); err != nil {
			return newTransactionHandledError(err)
		}

		if err := h.validatePropertiesExistForUpdate(updateData, w, r); err != nil {
			return newTransactionHandledError(err)
		}

		pendingBindings, err := h.processODataBindAnnotationsForUpdate(ctx, entity, updateData, tx)
		if err != nil {
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, "Invalid @odata.bind annotation", err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}

		// Process deep update: update related entities with inline navigation property data
		navPropsToRemove, err := h.processDeepUpdateNavigationProperties(ctx, entity, updateData, tx)
		if err != nil {
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, "Failed to deep update related entity", err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}

		h.removeODataBindAnnotations(updateData)

		// Remove processed navigation property keys so GORM does not treat them as columns
		for _, key := range navPropsToRemove {
			delete(updateData, key)
		}

		if err := h.validateDataTypes(updateData); err != nil {
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, "Invalid data type", err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}

		if err := h.validateRequiredFieldsNotNull(updateData); err != nil {
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, "Invalid value for required property", err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}

		if err := h.validateMaxLength(updateData); err != nil {
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, "Invalid property value", err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}

		if err := h.callBeforeUpdate(entity, hookReq); err != nil {
			h.writeHookError(w, r, err, http.StatusForbidden, "Authorization failed")
			return newTransactionHandledError(err)
		}

		h.setPatchETag(mutationDB, entity, updateData)

		result := mutationDB.Model(entity).Updates(updateData)
		if result.Error != nil {
			h.writeDatabaseError(w, r, result.Error)
			return newTransactionHandledError(result.Error)
		}
		if err := h.verifyETagMutation(w, r, result); err != nil {
			return err
		}

		if err := h.applyPendingCollectionBindings(ctx, tx, entity, pendingBindings); err != nil {
			if writeErr := response.WriteError(w, r, http.StatusInternalServerError, "Failed to bind navigation properties", err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}

		if err := h.callAfterUpdate(entity, hookReq); err != nil {
			h.logger.Error("AfterUpdate hook failed", "error", err)
		}

		if err := tx.First(entity).Error; err != nil {
			h.logger.Error("Error refreshing entity for change tracking", "error", err)
		} else {
			changeEvents = append(changeEvents, changeEvent{entity: entity, changeType: trackchanges.ChangeTypeUpdated})
		}

		return nil
	}); err != nil {
		if isTransactionHandled(err) {
			return
		}
		h.writeDatabaseError(w, r, err)
		return
	}

	h.finalizeChangeEvents(ctx, changeEvents)

	// Invalidate the entity cache so that subsequent reads reflect the update.
	h.invalidateCache()

	db, err := h.buildKeyQuery(h.db.WithContext(ctx), entityKey)
	if err != nil {
		h.writeDatabaseError(w, r, err)
		return
	}

	h.writeUpdateResponse(w, r, pref, db)
}

// writeUpdateResponse writes the response for PATCH/PUT operations based on preferences
func (h *EntityHandler) writeUpdateResponse(w http.ResponseWriter, r *http.Request, pref *preference.Preference, db *gorm.DB) {

	if applied := pref.GetPreferenceApplied(); applied != "" {
		w.Header().Set(HeaderPreferenceApplied, applied)
	}

	if pref.ShouldReturnContent(false) {
		h.returnUpdatedEntity(w, r, db)
	} else {
		// For 204 No Content responses, we need to include OData-EntityId header
		// Fetch the entity to build its entity-id
		if db != nil {
			entity := reflect.New(h.metadata.EntityType).Interface()
			if err := db.First(entity).Error; err == nil {
				entityId := h.buildEntityLocation(r, entity)
				// Using helper function to preserve exact capitalization
				SetODataHeader(w, HeaderODataEntityId, entityId)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// returnUpdatedEntity fetches and returns the updated entity
func (h *EntityHandler) returnUpdatedEntity(w http.ResponseWriter, r *http.Request, db *gorm.DB) {
	updatedEntity := reflect.New(h.metadata.EntityType).Interface()
	if err := db.First(updatedEntity).Error; err != nil {
		h.writeDatabaseError(w, r, err)
		return
	}

	h.writeEntityResponseWithETag(w, r, updatedEntity, "", http.StatusOK, nil, nil)
}

// handlePutEntity handles PUT requests for individual entities.
// PUT performs a complete replacement (OData v4 spec section 11.4.3).
// Per OData v4 spec, PUT to non-existent entity returns 404 (not 201 create).
// Use POST to create new entities.
func (h *EntityHandler) handlePutEntity(w http.ResponseWriter, r *http.Request, entityKey string) {
	// Check if there's an overwrite handler
	if h.overwrite.hasUpdate() {
		if !h.enforceUpdateRestrictions(w, r, "PUT") {
			return
		}
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, nil), auth.OperationUpdate, h.logger) {
			return
		}
		h.handleUpdateEntityOverwrite(w, r, entityKey, true)
		return
	}

	// Check if this is a virtual entity without overwrite handler
	if h.metadata.IsVirtual {
		if err := response.WriteMethodNotAllowed(w, r, "GET, HEAD, DELETE, PATCH, PUT, OPTIONS", ErrMsgMethodNotAllowed,
			"Virtual entities require an overwrite handler for Update operation"); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	if !h.enforceUpdateRestrictions(w, r, "PUT") {
		return
	}

	// Validate Content-Type header
	if err := validateContentType(w, r); err != nil {
		return
	}

	pref := preference.ParsePrefer(r)
	if pref.ShouldReturnContent(false) && !response.IsAcceptableFormat(r) {
		WriteError(w, r, http.StatusNotAcceptable, "Not Acceptable", "The requested format is not supported. Only application/json and application/atom+xml are supported for data responses.")
		return
	}

	var changeEvents []changeEvent

	ctx := r.Context()
	if err := h.runInTransaction(ctx, r, func(tx *gorm.DB, hookReq *http.Request) error {
		entity := reflect.New(h.metadata.EntityType).Interface()

		db, err := h.buildKeyQuery(tx, entityKey)
		if err != nil {
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidKey, err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}

		fetchErr := db.First(entity).Error
		if fetchErr != nil && fetchErr != gorm.ErrRecordNotFound {
			// Real database error – not just a missing record
			h.writeDatabaseError(w, r, fetchErr)
			return newTransactionHandledError(fetchErr)
		}

		if fetchErr == gorm.ErrRecordNotFound {
			// Per OData v4 spec, PUT to non-existent entity returns 404
			h.handleFetchError(w, r, fetchErr, entityKey)
			return newTransactionHandledError(fetchErr)
		}

		// Entity exists - perform full replacement
		// Parse the replacement entity from the request body via an intermediate
		// map so that Edm.Binary properties can be normalized (see
		// decodeBinaryPropertiesInPlace) before being unmarshaled into the
		// strongly-typed entity struct.
		var replacementData map[string]interface{}
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		if err := decoder.Decode(&replacementData); err != nil {
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidRequestBody,
				fmt.Sprintf(ErrDetailFailedToParseJSON, err.Error())); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}

		if err := normalizeWriteNumbers(replacementData, h.metadata, false); err != nil {
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidRequestBody,
				fmt.Sprintf(ErrDetailFailedToParseJSON, err.Error())); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}
		if err := h.validatePutProperties(replacementData); err != nil {
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidRequestBody, err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}

		if err := h.decodeBinaryPropertiesInPlace(replacementData); err != nil {
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidRequestBody, err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}

		replacementEntity := reflect.New(h.metadata.EntityType).Interface()
		replacementJSON, err := json.Marshal(replacementData)
		if err != nil {
			if writeErr := response.WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError, err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}
		if err := json.Unmarshal(replacementJSON, replacementEntity); err != nil {
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidRequestBody,
				fmt.Sprintf(ErrDetailFailedToParseJSON, err.Error())); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}

		// Authorize the update operation
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptorWithEntity(h.metadata, entityKey, entity, nil), auth.OperationUpdate, h.logger) {
			return newTransactionHandledError(errAuthorizationDenied)
		}

		mutationDB, err := h.prepareETagMutation(w, r, tx, entity)
		if err != nil {
			return err
		}

		if err := h.preserveKeyProperties(entity, replacementEntity); err != nil {
			if writeErr := response.WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError, err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return newTransactionHandledError(err)
		}

		// Preserve server-managed timestamp fields (like CreatedAt) to avoid MySQL zero datetime issues
		h.preserveTimestampFields(entity, replacementEntity)

		// Preserve immutable properties (annotated with Core.Immutable)
		h.preserveImmutableProperties(entity, replacementEntity)

		if err := h.callBeforeUpdate(entity, hookReq); err != nil {
			h.writeHookError(w, r, err, http.StatusForbidden, "Authorization failed")
			return newTransactionHandledError(err)
		}

		mutationDB = h.setReplacementETag(mutationDB, entity, replacementEntity)

		result := mutationDB.Model(entity).Select("*").Updates(replacementEntity)
		if result.Error != nil {
			h.writeDatabaseError(w, r, result.Error)
			return newTransactionHandledError(result.Error)
		}
		if err := h.verifyETagMutation(w, r, result); err != nil {
			return err
		}

		if err := h.callAfterUpdate(entity, hookReq); err != nil {
			h.logger.Error("AfterUpdate hook failed", "error", err)
		}

		if err := tx.First(entity).Error; err != nil {
			h.logger.Error("Error refreshing entity for change tracking", "error", err)
		} else {
			changeEvents = append(changeEvents, changeEvent{entity: entity, changeType: trackchanges.ChangeTypeUpdated})
		}

		return nil
	}); err != nil {
		if isTransactionHandled(err) {
			return
		}
		h.writeDatabaseError(w, r, err)
		return
	}

	h.finalizeChangeEvents(ctx, changeEvents)

	// Invalidate the entity cache so that subsequent reads reflect the change.
	h.invalidateCache()

	// 204 No Content (or 200 OK) response for the update
	db, err := h.buildKeyQuery(h.db.WithContext(ctx), entityKey)
	if err != nil {
		h.writeDatabaseError(w, r, err)
		return
	}

	h.writeUpdateResponse(w, r, pref, db)
}

// preserveKeyProperties copies key property values from source to destination
func (h *EntityHandler) preserveKeyProperties(source, destination interface{}) error {
	sourceVal := reflect.ValueOf(source).Elem()
	destVal := reflect.ValueOf(destination).Elem()

	for _, keyProp := range h.metadata.KeyProperties {
		sourceField := sourceVal.FieldByName(keyProp.Name)
		destField := destVal.FieldByName(keyProp.Name)

		if !sourceField.IsValid() || !destField.IsValid() {
			return fmt.Errorf("key property '%s' not found", keyProp.Name)
		}

		if !destField.CanSet() {
			return fmt.Errorf("cannot set key property '%s'", keyProp.Name)
		}

		destField.Set(sourceField)
	}

	return nil
}

// preserveTimestampFields copies time.Time and *time.Time fields from source to destination if destination has zero value
// This prevents MySQL/MariaDB errors with zero datetime values ('0000-00-00')
func (h *EntityHandler) preserveTimestampFields(source, destination interface{}) {
	sourceVal := reflect.ValueOf(source).Elem()
	destVal := reflect.ValueOf(destination).Elem()

	// Iterate over all fields in the destination struct
	for i := 0; i < destVal.NumField(); i++ {
		destField := destVal.Field(i)
		fieldType := destVal.Type().Field(i)

		// Handle time.Time fields
		if destField.Type() == reflect.TypeOf(time.Time{}) && destField.CanSet() {
			// Check if destination field is zero (safe type assertion)
			destTime, ok := destField.Interface().(time.Time)
			if ok && destTime.IsZero() {
				// Get corresponding source field
				sourceField := sourceVal.FieldByName(fieldType.Name)
				if sourceField.IsValid() && sourceField.Type() == reflect.TypeOf(time.Time{}) {
					// Copy the non-zero value from source (safe type assertion)
					sourceTime, ok := sourceField.Interface().(time.Time)
					if ok && !sourceTime.IsZero() {
						destField.Set(sourceField)
					}
				}
			}
		}

		// Handle *time.Time fields
		if destField.Type() == reflect.TypeOf((*time.Time)(nil)) && destField.CanSet() {
			// Check if destination field is nil or points to zero time
			shouldPreserve := false
			if destField.IsNil() {
				shouldPreserve = true
			} else {
				destTimePtr, ok := destField.Interface().(*time.Time)
				if ok && destTimePtr != nil && destTimePtr.IsZero() {
					shouldPreserve = true
				}
			}

			if shouldPreserve {
				// Get corresponding source field
				sourceField := sourceVal.FieldByName(fieldType.Name)
				if sourceField.IsValid() && sourceField.Type() == reflect.TypeOf((*time.Time)(nil)) {
					// Copy the non-nil, non-zero value from source
					if !sourceField.IsNil() {
						sourceTimePtr, ok := sourceField.Interface().(*time.Time)
						if ok && sourceTimePtr != nil && !sourceTimePtr.IsZero() {
							destField.Set(sourceField)
						}
					}
				}
			}
		}
	}
}

// parsePatchRequestBody parses the JSON request body for PATCH operations
func (h *EntityHandler) parsePatchRequestBody(r *http.Request, w http.ResponseWriter) (map[string]interface{}, error) {
	var updateData map[string]interface{}
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	err := decoder.Decode(&updateData)
	if err == nil {
		err = normalizeWriteNumbers(updateData, h.metadata, true)
	}
	if err != nil {
		if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidRequestBody,
			fmt.Sprintf(ErrDetailFailedToParseJSON, err.Error())); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return nil, err
	}
	return updateData, nil
}

// validateKeyPropertiesNotUpdated validates that key properties are not being updated
func (h *EntityHandler) validateKeyPropertiesNotUpdated(updateData map[string]interface{}, w http.ResponseWriter, r *http.Request) error {
	for _, keyProp := range h.metadata.KeyProperties {
		if _, exists := updateData[keyProp.JsonName]; exists {
			err := fmt.Errorf("key property '%s' cannot be modified", keyProp.JsonName)
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, "Cannot update key property", err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return err
		}
		// Also check using the struct field name
		if _, exists := updateData[keyProp.Name]; exists {
			err := fmt.Errorf("key property '%s' cannot be modified", keyProp.Name)
			if writeErr := response.WriteError(w, r, http.StatusBadRequest, "Cannot update key property", err.Error()); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return err
		}
	}
	return nil
}

// validatePropertiesExistForUpdate validates that all properties in updateData are valid entity properties
// This version allows @odata.bind annotations for navigation properties
func (h *EntityHandler) validatePropertiesExistForUpdate(updateData map[string]interface{}, w http.ResponseWriter, r *http.Request) error {
	// Use shared validation function with checkAutoProperties=true and checkImmutableProperties=true
	// Computed properties are ignored; other auto and immutable properties cannot be updated by clients.
	return h.validatePropertiesExist(updateData, w, r, true, true)
}

// removeODataBindAnnotations removes @odata.bind annotations and all other instance annotations
// from the update data as they are not actual entity properties and should not be passed to GORM
func (h *EntityHandler) removeODataBindAnnotations(updateData map[string]interface{}) {
	// Pre-allocate with small initial capacity; annotations are typically a small fraction of update data
	keysToRemove := make([]string, 0, 8)
	for key := range updateData {
		// Remove entity-level annotations (starting with @)
		if strings.HasPrefix(key, "@") {
			keysToRemove = append(keysToRemove, key)
			continue
		}
		// Remove property-level annotations (property@annotation format)
		// Check if @ appears and the part before @ is a valid property name
		// Use pre-built propertyMap for O(1) property name lookup instead of scanning all properties
		if idx := strings.Index(key, "@"); idx > 0 {
			propertyPart := key[:idx]
			if _, ok := h.propertyMap[propertyPart]; ok {
				keysToRemove = append(keysToRemove, key)
			}
		}
	}
	for _, key := range keysToRemove {
		delete(updateData, key)
	}
}

func (h *EntityHandler) setPatchETag(db *gorm.DB, entity interface{}, updates map[string]interface{}) {
	property := h.metadata.ETagProperty
	if property == nil {
		return
	}
	h.advanceETagProperty(db, entity)
	if field := reflect.ValueOf(entity).Elem().FieldByName(property.FieldName); field.IsValid() && field.CanInterface() {
		updates[property.ColumnName] = field.Interface()
	}
}

func (h *EntityHandler) setReplacementETag(db *gorm.DB, entity, replacement interface{}) *gorm.DB {
	timestamp := h.advanceETagProperty(db, entity)
	h.copyETagProperty(entity, replacement)
	if !timestamp.IsZero() {
		// GORM's struct update uses NowFunc for auto-update timestamp fields.
		return db.Session(&gorm.Session{NowFunc: func() time.Time { return timestamp }})
	}
	return db
}

// advanceETagProperty advances integer versions and timestamp-based versions.
func (h *EntityHandler) advanceETagProperty(db *gorm.DB, entity interface{}) time.Time {
	if h.metadata.ETagProperty == nil {
		return time.Time{}
	}
	field := reflect.ValueOf(entity).Elem().FieldByName(h.metadata.ETagProperty.FieldName)
	if !field.IsValid() || !field.CanSet() {
		h.logger.Error("Cannot advance ETag property", "property", h.metadata.ETagProperty.FieldName)
		return time.Time{}
	}

	switch field.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		field.SetInt(field.Int() + 1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		field.SetUint(field.Uint() + 1)
	case reflect.Struct:
		if previous, ok := field.Interface().(time.Time); ok {
			// Milliseconds survive the default timestamp precision of supported databases.
			next := db.NowFunc().Truncate(time.Millisecond)
			if !next.After(previous.Truncate(time.Millisecond)) {
				next = previous.Truncate(time.Millisecond).Add(time.Millisecond)
			}
			field.Set(reflect.ValueOf(next))
			return next
		}
	}
	return time.Time{}
}

// copyETagProperty copies the ETag property value from source to destination
func (h *EntityHandler) copyETagProperty(source, destination interface{}) {
	if h.metadata.ETagProperty == nil {
		return
	}

	sourceVal := reflect.ValueOf(source).Elem()
	destVal := reflect.ValueOf(destination).Elem()

	sourceField := sourceVal.FieldByName(h.metadata.ETagProperty.FieldName)
	destField := destVal.FieldByName(h.metadata.ETagProperty.FieldName)

	if !sourceField.IsValid() || !destField.IsValid() || !destField.CanSet() {
		h.logger.Error("Cannot copy ETag property", "property", h.metadata.ETagProperty.FieldName)
		return
	}

	destField.Set(sourceField)
}

// preserveImmutableProperties copies immutable property values from source to destination
// This ensures that immutable properties annotated with Core.Immutable cannot be changed in PUT operations
func (h *EntityHandler) preserveImmutableProperties(source, destination interface{}) {
	sourceVal := reflect.ValueOf(source).Elem()
	destVal := reflect.ValueOf(destination).Elem()

	// Iterate over all properties to find immutable ones
	for _, prop := range h.metadata.Properties {
		// Skip if not immutable
		if prop.Annotations == nil || !prop.Annotations.Has("Org.OData.Core.V1.Immutable") {
			continue
		}

		// Get the source and destination fields
		sourceField := sourceVal.FieldByName(prop.FieldName)
		destField := destVal.FieldByName(prop.FieldName)

		if !sourceField.IsValid() || !destField.IsValid() || !destField.CanSet() {
			h.logger.Warn("Cannot preserve immutable property", "property", prop.FieldName)
			continue
		}

		// Copy the value from source to destination to preserve it
		destField.Set(sourceField)
	}
}

// handleDeleteEntityOverwrite handles DELETE entity requests using the overwrite handler
func (h *EntityHandler) handleDeleteEntityOverwrite(w http.ResponseWriter, r *http.Request, entityKey string) {
	keyValues, err := h.parseOverwriteEntityKeyValues(entityKey)
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "Invalid entity key", err.Error())
		return
	}
	// Create overwrite context with empty query options (DELETE doesn't use query options,
	// but we provide a consistent context interface across all operations)
	ctx := &OverwriteContext{
		QueryOptions:    &query.QueryOptions{},
		EntityKey:       entityKey,
		EntityKeyValues: keyValues,
		Request:         r,
	}

	// Call the overwrite handler
	if err := h.overwrite.delete(ctx); err != nil {
		if IsNotFoundError(err) {
			WriteError(w, r, http.StatusNotFound, ErrMsgEntityNotFound,
				fmt.Sprintf("Entity with key '%s' not found", entityKey))
			return
		}
		h.writeHookError(w, r, err, http.StatusInternalServerError, "Error deleting entity")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// handleUpdateEntityOverwrite handles PATCH/PUT entity requests using the overwrite handler
func (h *EntityHandler) handleUpdateEntityOverwrite(w http.ResponseWriter, r *http.Request, entityKey string, isFullReplace bool) {
	if err := validateContentType(w, r); err != nil {
		return
	}
	queryOptions, err := h.parseModificationQueryOptions(r)
	if err != nil {
		h.writeRequestError(w, r, err, http.StatusBadRequest, ErrMsgInvalidQueryOptions)
		return
	}

	pref := preference.ParsePrefer(r)
	if pref.ShouldReturnContent(false) && !response.IsAcceptableFormat(r) {
		WriteError(w, r, http.StatusNotAcceptable, "Not Acceptable", "The requested format is not supported. Only application/json and application/atom+xml are supported for data responses.")
		return
	}

	// Parse the request body
	var updateData map[string]interface{}
	decoder := json.NewDecoder(r.Body)
	if h.isDynamicEntity() {
		decoder.UseNumber()
	}
	if err := decoder.Decode(&updateData); err != nil {
		WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidRequestBody,
			fmt.Sprintf(ErrDetailFailedToParseJSON, err.Error()))
		return
	}

	if err := validateJSONRequestAnnotations(updateData, version.GetRequestVersion(r.Context())); err != nil {
		WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidRequestBody, err.Error())
		return
	}

	if err := h.decodeBinaryPropertiesInPlace(updateData); err != nil {
		WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidRequestBody, err.Error())
		return
	}
	if err := h.normalizeDynamicPropertyValues(updateData, r); err != nil {
		WriteError(w, r, http.StatusBadRequest, "Invalid property value", err.Error())
		return
	}
	if !isFullReplace {
		if err := h.validateKeyPropertiesNotUpdated(updateData, w, r); err != nil {
			return
		}
	}
	if err := h.validatePropertiesExistForUpdate(updateData, w, r); err != nil {
		return
	}
	if isFullReplace {
		if err := h.validateRequiredProperties(updateData); err != nil {
			WriteError(w, r, http.StatusBadRequest, "Missing required properties", err.Error())
			return
		}
	}
	if err := h.validateRequiredFieldsNotNull(updateData); err != nil {
		WriteError(w, r, http.StatusBadRequest, "Invalid null value", err.Error())
		return
	}
	if err := h.validateMaxLength(updateData); err != nil {
		WriteError(w, r, http.StatusBadRequest, "Invalid property value", err.Error())
		return
	}
	if err := h.validateDataTypes(updateData); err != nil {
		WriteError(w, r, http.StatusBadRequest, "Invalid property value", err.Error())
		return
	}
	keyValues, err := h.parseOverwriteEntityKeyValues(entityKey)
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "Invalid entity key", err.Error())
		return
	}

	// Create overwrite context
	ctx := &OverwriteContext{
		QueryOptions:    queryOptions,
		EntityKey:       entityKey,
		EntityKeyValues: keyValues,
		Request:         r,
	}

	// Call the overwrite handler
	result, err := h.overwrite.update(ctx, updateData, isFullReplace)
	if err != nil {
		if IsNotFoundError(err) {
			WriteError(w, r, http.StatusNotFound, ErrMsgEntityNotFound,
				fmt.Sprintf("Entity with key '%s' not found", entityKey))
			return
		}
		h.writeHookError(w, r, err, http.StatusInternalServerError, "Error updating entity")
		return
	}

	// Build response
	if applied := pref.GetPreferenceApplied(); applied != "" {
		w.Header().Set(HeaderPreferenceApplied, applied)
	}

	if pref.ShouldReturnContent(false) {
		if result != nil {
			if len(queryOptions.Select) > 0 {
				result = query.ApplySelectToEntity(result, queryOptions.Select, h.metadata, queryOptions.Expand)
			}
			h.writeEntityResponseWithETag(w, r, result, "", http.StatusOK, queryOptions.Expand, queryOptions.Select)
		} else {
			// If no result was returned but content was requested, return 204
			w.WriteHeader(http.StatusNoContent)
		}
	} else {
		// For 204 No Content, include OData-EntityId if we have the result
		if result != nil {
			entityId := h.buildEntityLocation(r, result)
			SetODataHeader(w, HeaderODataEntityId, entityId)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

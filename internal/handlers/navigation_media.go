package handlers

import (
	"fmt"
	"net/http"
	"reflect"

	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/query"
	"gorm.io/gorm"
)

// HandleNavigationMediaValue reads the stream addressed by a direct, single-
// valued navigation property. Resolve the parent and its related entity under
// their policy scopes before writing any representation; do not turn a client
// navigation path into an unscoped top-level key lookup.
func (h *EntityHandler) HandleNavigationMediaValue(w http.ResponseWriter, r *http.Request, entityKey, navigationProperty string) {
	if h.metadata.IsAccessibleOnlyViaNavigation {
		WriteError(w, r, http.StatusNotFound, "Entity set not found", "The parent entity set is accessible only through navigation")
		return
	}
	navName, targetKey := h.parseNavigationPropertyWithKey(navigationProperty)
	nav := h.findNavigationProperty(navName)
	if nav == nil {
		WriteError(w, r, http.StatusNotFound, "Navigation property not found", "The requested navigation property does not exist")
		return
	}
	if nav.NavigationIsArray || targetKey != "" {
		WriteError(w, r, http.StatusBadRequest, "Invalid request", "$value requires a single-valued media navigation property")
		return
	}

	if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, []string{navName, "$value"}), auth.OperationRead, h.logger) {
		return
	}

	// A target type with multiple possible entity sets must not cause policy
	// checks against an arbitrary set. Fail closed if its binding is ambiguous.
	target, err := h.uniqueMediaNavigationTarget(nav.NavigationTarget)
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "Invalid media navigation target", err.Error())
		return
	}
	if !target.HasStream {
		WriteError(w, r, http.StatusBadRequest, "Not a media entity", "Only media entities support /$value access")
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		WriteMethodNotAllowed(w, r, "GET, HEAD", ErrMsgMethodNotAllowed, "Media navigation streams support GET and HEAD")
		return
	}

	if h.metadata.IsVirtual || target.IsVirtual || hasMediaReadOverwrite(h) || hasMediaReadOverwrite(h.entityHandlers[target.EntitySetName]) {
		WriteError(w, r, http.StatusNotImplemented, "Custom media source", "Media navigation streams require native entity reads")
		return
	}

	parentScope, parentOpts, err := h.mediaNavigationReadScope(w, r, h.metadata)
	if err != nil {
		return
	}
	targetScope, targetOpts, err := h.mediaNavigationReadScope(w, r, target)
	if err != nil {
		return
	}

	parentDB := h.db.WithContext(r.Context())
	if !h.metadata.IsSingleton || entityKey != "" {
		parentDB, err = h.buildKeyQuery(parentDB, entityKey)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidKey, err.Error())
			return
		}
	}
	parent := reflect.New(h.metadata.EntityType).Interface()
	if err := parentScope(parentDB).Preload(nav.Name, targetScope).First(parent).Error; err != nil {
		h.handleFetchError(w, r, err, entityKey)
		return
	}

	if typeCast := GetTypeCast(r.Context()); typeCast != "" && !h.entityMatchesType(parent, typeCast) {
		WriteError(w, r, http.StatusNotFound, ErrMsgEntityNotFound, "The parent entity does not match the requested type")
		return
	}
	// Capture the scoped relationship before read hooks can mutate data.
	original := h.extractNavigationField(parent, nav.Name)
	if !original.IsValid() {
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError, "Could not access media navigation property")
		return
	}
	if original.IsZero() {
		WriteError(w, r, http.StatusNotFound, ErrMsgEntityNotFound, "The navigation property has no accessible media entity")
		return
	}
	entity, ok := mediaNavigationEntity(original, target)
	if !ok {
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError, "Could not resolve the media entity")
		return
	}
	resource := buildEntityResourceDescriptorWithEntity(target, "", entity, []string{"$value"})
	if len(resource.KeyValues) != len(target.KeyProperties) || len(resource.KeyValues) == 0 && !target.IsSingleton {
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError, "Could not identify the media entity")
		return
	}
	for _, key := range resource.KeyValues {
		if key == nil {
			WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError, "Could not identify the media entity")
			return
		}
	}
	if !h.mediaNavigationAfterRead(w, r, h.metadata, parentOpts, parent) {
		return
	}
	// Do not permit a parent hook to replace the already policy-scoped target.
	related := h.extractNavigationField(parent, nav.Name)
	current, ok := mediaNavigationEntity(related, target)
	if !ok || !sameMediaEntity(current, entity) || !reflect.DeepEqual(resource.KeyValues, buildKeyValuesFromEntity(target, current)) {
		WriteError(w, r, http.StatusForbidden, "Authorization failed", "The media navigation target changed during a read hook")
		return
	}
	if !authorizeRequest(w, r, h.policy, resource, auth.OperationRead, h.logger) {
		return
	}
	if !h.mediaNavigationAfterRead(w, r, target, targetOpts, entity) {
		return
	}
	if !reflect.DeepEqual(resource.KeyValues, buildKeyValuesFromEntity(target, entity)) {
		WriteError(w, r, http.StatusForbidden, "Authorization failed", "The media entity key changed during a read hook")
		return
	}

	h.writeMediaEntityStream(w, r, entity)
}

// A raw stream has no structured projection. Hooks can restrict the source
// with filters or deny the read; do not silently ignore other query changes.
func (h *EntityHandler) mediaNavigationReadScope(w http.ResponseWriter, r *http.Request, meta *metadata.EntityMetadata) (collectionPolicyScope, *query.QueryOptions, error) {
	policyScope, err := h.navigationPolicyFilter(w, r, meta)
	if err != nil {
		return nil, nil, err
	}
	opts := &query.QueryOptions{}
	if err := callBeforeReadEntity(meta, r, opts); err != nil {
		h.writeHookError(w, r, err, http.StatusForbidden, "Authorization failed")
		return nil, nil, err
	}
	other := *opts
	other.Filter = nil
	if !reflect.DeepEqual(other, query.QueryOptions{}) {
		err := fmt.Errorf("structured query changes are not supported for media streams")
		WriteError(w, r, http.StatusNotImplemented, "Unsupported read hook", err.Error())
		return nil, nil, err
	}
	filter, err := query.PrepareSourcePolicyFilter(h.db, opts.Filter, meta)
	if err != nil {
		WriteError(w, r, http.StatusForbidden, "Authorization failed", err.Error())
		return nil, nil, err
	}
	return func(db *gorm.DB) *gorm.DB { return query.ApplyFilterOnly(policyScope(db), filter, meta, h.logger) }, opts, nil
}

func (h *EntityHandler) mediaNavigationAfterRead(w http.ResponseWriter, r *http.Request, meta *metadata.EntityMetadata, opts *query.QueryOptions, entity interface{}) bool {
	override, hasOverride, err := callAfterReadEntity(meta, r, opts, entity)
	if err != nil {
		h.writeHookError(w, r, err, http.StatusForbidden, "Authorization failed")
		return false
	}
	if hasOverride && !sameMediaEntity(override, entity) {
		WriteError(w, r, http.StatusNotImplemented, "Unsupported read hook", "A replacement structured entity cannot be used as a raw media stream")
		return false
	}
	return true
}

func mediaNavigationEntity(value reflect.Value, target *metadata.EntityMetadata) (interface{}, bool) {
	if !value.IsValid() || value.IsZero() {
		return nil, false
	}
	if value.Kind() == reflect.Struct && value.CanAddr() {
		value = value.Addr()
	}
	if value.Kind() != reflect.Ptr || value.IsNil() || value.Elem().Type() != target.EntityType {
		return nil, false
	}
	return value.Interface(), true
}

func sameMediaEntity(a, b interface{}) bool {
	av, bv := reflect.ValueOf(a), reflect.ValueOf(b)
	return av.IsValid() && bv.IsValid() && av.Kind() == reflect.Ptr && bv.Kind() == reflect.Ptr &&
		av.Type() == bv.Type() && av.Pointer() == bv.Pointer()
}

func hasMediaReadOverwrite(h *EntityHandler) bool {
	return h != nil && h.overwrite != nil && (h.overwrite.getEntity != nil || h.overwrite.getCollection != nil)
}

func (h *EntityHandler) uniqueMediaNavigationTarget(name string) (*metadata.EntityMetadata, error) {
	var target *metadata.EntityMetadata
	for _, candidate := range h.entitiesMetadata {
		if candidate == nil || candidate.EntityName != name && candidate.EntitySetName != name {
			continue
		}
		if target != nil && target != candidate {
			return nil, fmt.Errorf("navigation target %q is ambiguous", name)
		}
		target = candidate
	}
	if target == nil {
		return nil, fmt.Errorf("navigation target %q is not registered", name)
	}
	return target, nil
}

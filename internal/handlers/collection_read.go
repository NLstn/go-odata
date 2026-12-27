package handlers

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/nlstn/go-odata/internal/fastscan"
	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/preference"
	"github.com/nlstn/go-odata/internal/query"
	"github.com/nlstn/go-odata/internal/response"
	"github.com/nlstn/go-odata/internal/skiptoken"
	"go.opentelemetry.io/otel/trace"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (h *EntityHandler) handleGetCollection(w http.ResponseWriter, r *http.Request) {
	if ctx := query.WithExpandedCounts(r.Context(), r.URL.RawQuery); query.ExpandedCountsFromContext(ctx) != nil {
		r = r.WithContext(ctx)
	}
	ctx := r.Context()

	// Start tracing span for collection read
	var span trace.Span
	if h.observability != nil {
		tracer := h.observability.Tracer()
		ctx, span = tracer.StartEntityRead(ctx, h.metadata.EntitySetName, "", h.metadata.IsSingleton)
		defer span.End()
		r = r.WithContext(ctx)
	}

	// Check if there's an overwrite handler
	if h.overwrite.hasGetCollection() {
		h.handleGetCollectionOverwrite(w, r)
		return
	}

	// Check if this is a virtual entity without overwrite handler
	if h.metadata.IsVirtual {
		if err := response.WriteError(w, r, http.StatusMethodNotAllowed, ErrMsgMethodNotAllowed,
			"Virtual entities require an overwrite handler for GetCollection operation"); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	pref := preference.ParsePrefer(r)
	var source collectionPolicyScope

	h.executeCollectionQuery(w, r, &collectionExecutionContext{
		Metadata:          h.metadata,
		ParseQueryOptions: h.parseCollectionQueryOptions(w, r, pref, &source),
		BeforeRead:        h.beforeReadCollection(r, &source),
		CountFunc:         h.collectionCountFunc(ctx),
		FetchFunc:         h.fetchResultsWithTypeCast(r),
		NextLinkFunc:      h.collectionNextLinkFunc(r, h.metadata),
		AfterRead:         h.afterReadCollection(r),
		WriteResponse:     h.collectionResponseWriter(w, r, pref),
	})
}

// handleGetCollectionOverwrite handles GET collection requests using the overwrite handler
func (h *EntityHandler) handleGetCollectionOverwrite(w http.ResponseWriter, r *http.Request) {
	pref := preference.ParsePrefer(r)

	// Parse and validate query options
	queryOptions, err := h.parseQueryOptionsByNegotiatedVersion(r, h.metadata, h.getParserConfig())
	if err != nil {
		h.writeRequestError(w, r, err, http.StatusBadRequest, ErrMsgInvalidQueryOptions)
		return
	}
	if err := h.queryRestrictionError(r, queryOptions); err != nil {
		h.writeRequestError(w, r, err, http.StatusBadRequest, ErrMsgInvalidQueryOptions)
		return
	}

	// Check if geospatial operations are used but not enabled
	if queryOptions.Filter != nil && query.ContainsGeospatialOperations(queryOptions.Filter) {
		if !h.IsGeospatialEnabled() {
			if writeErr := response.WriteError(w, r, http.StatusNotImplemented, "Geospatial features not enabled", "geospatial features are not enabled for this service"); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return
		}
	}

	// Handle delta token requests - these are not supported with overwrite handlers
	// because delta tokens require change tracking at the data layer
	if queryOptions.DeltaToken != nil {
		h.handleDeltaCollection(w, r, *queryOptions.DeltaToken)
		return
	}

	// Apply max page size preference
	if pref.MaxPageSize != nil {
		queryOptions = h.applyMaxPageSize(queryOptions, *pref.MaxPageSize)
	}

	// Apply default max top if no explicit $top is set
	queryOptions = h.applyDefaultMaxTop(queryOptions)

	if _, err := h.prepareCollectionPolicy(r, buildEntityResourceDescriptor(h.metadata, "", nil), queryOptions, h.metadata, true); err != nil {
		WriteError(w, r, http.StatusForbidden, "Authorization failed", err.Error())
		return
	}
	if err := h.applyPolicyFiltersToExpand(r, h.metadata, queryOptions.Expand); err != nil {
		WriteError(w, r, http.StatusForbidden, "Authorization failed", err.Error())
		return
	}

	h.capPageSize(queryOptions)

	// Create overwrite context
	ctx := &OverwriteContext{
		QueryOptions: queryOptions,
		Request:      r,
	}

	// Call the overwrite handler
	result, err := h.overwrite.getCollection(ctx)
	if err != nil {
		h.writeHookError(w, r, err, http.StatusInternalServerError, "Error fetching collection")
		return
	}

	if result == nil {
		result = &CollectionResult{Items: []interface{}{}}
	}

	// Custom data sources can supply a lookahead row for offset paging.
	var nextLink *string
	h.capPageSize(queryOptions)
	if items := reflect.ValueOf(result.Items); items.Kind() == reflect.Slice && queryOptions.Top != nil && items.Len() > *queryOptions.Top {
		nextLink, _ = calculateNextLink(nil, queryOptions, result.Items, r)
		result.Items = h.trimResults(result.Items, *queryOptions.Top)
	}
	if err := h.collectionResponseWriter(w, r, pref)(queryOptions, result.Items, result.Count, nextLink); err != nil {
		h.logger.Error("Error writing collection response", "error", err)
	}
}

func (h *EntityHandler) parseCollectionQueryOptions(w http.ResponseWriter, r *http.Request, pref *preference.Preference, source *collectionPolicyScope) func() (*query.QueryOptions, error) {
	return func() (*query.QueryOptions, error) {
		queryOptions, err := h.parseQueryOptionsByNegotiatedVersion(r, h.metadata, h.getParserConfig())
		if err != nil {
			return nil, err
		}

		if err := h.queryRestrictionError(r, queryOptions); err != nil {
			return nil, &collectionRequestError{
				StatusCode: http.StatusBadRequest,
				ErrorCode:  ErrMsgInvalidQueryOptions,
				Message:    err.Error(),
			}
		}

		// Check if geospatial operations are used but not enabled
		if queryOptions.Filter != nil && query.ContainsGeospatialOperations(queryOptions.Filter) {
			if !h.IsGeospatialEnabled() {
				return nil, &GeospatialNotEnabledError{}
			}
		}

		if queryOptions.DeltaToken != nil {
			h.handleDeltaCollection(w, r, *queryOptions.DeltaToken)
			return nil, errRequestHandled
		}

		if err := h.validateSkipToken(queryOptions); err != nil {
			return nil, &collectionRequestError{
				StatusCode: http.StatusBadRequest,
				ErrorCode:  "Invalid $skiptoken",
				Message:    err.Error(),
			}
		}

		if err := h.validateComplexTypeUsage(queryOptions); err != nil {
			return nil, &collectionRequestError{
				StatusCode: http.StatusBadRequest,
				ErrorCode:  "Unsupported query option",
				Message:    err.Error(),
			}
		}

		if pref.MaxPageSize != nil {
			queryOptions = h.applyMaxPageSize(queryOptions, *pref.MaxPageSize)
		}

		// Apply default max top if no explicit $top is set
		queryOptions = h.applyDefaultMaxTop(queryOptions)

		*source, err = h.prepareCollectionPolicy(r, buildEntityResourceDescriptor(h.metadata, "", nil), queryOptions, h.metadata, false)
		if err != nil {
			return nil, &collectionRequestError{
				StatusCode: http.StatusForbidden,
				ErrorCode:  "Authorization failed",
				Message:    err.Error(),
			}
		}
		if err := h.applyPolicyFiltersToExpand(r, h.metadata, queryOptions.Expand); err != nil {
			return nil, &collectionRequestError{
				StatusCode: http.StatusForbidden,
				ErrorCode:  "Authorization failed",
				Message:    err.Error(),
			}
		}

		return queryOptions, nil
	}
}

func (h *EntityHandler) beforeReadCollection(r *http.Request, source *collectionPolicyScope) func(*query.QueryOptions) ([]func(*gorm.DB) *gorm.DB, error) {
	return func(queryOptions *query.QueryOptions) ([]func(*gorm.DB) *gorm.DB, error) {
		if err := callBeforeReadCollection(h.metadata, r, queryOptions); err != nil {
			return nil, err
		}

		var scopes []func(*gorm.DB) *gorm.DB
		if *source != nil {
			scopes = append(scopes, *source)
		}
		if typeCast := GetTypeCast(r.Context()); typeCast != "" {
			if scope := h.buildTypeCastScope(typeCast); scope != nil {
				scopes = append(scopes, scope)
			}
		}

		return scopes, nil
	}
}

func (h *EntityHandler) collectionCountFunc(ctx context.Context) func(*query.QueryOptions, []func(*gorm.DB) *gorm.DB) (*int64, error) {
	return func(queryOptions *query.QueryOptions, scopes []func(*gorm.DB) *gorm.DB) (*int64, error) {
		if !queryOptions.Count {
			return nil, nil
		}

		count, err := h.countEntities(ctx, queryOptions, scopes)
		if err != nil {
			return nil, err
		}

		return &count, nil
	}
}

func (h *EntityHandler) collectionNextLinkFunc(r *http.Request, meta *metadata.EntityMetadata) func(*query.QueryOptions, interface{}) (*string, interface{}, error) {
	return func(queryOptions *query.QueryOptions, results interface{}) (*string, interface{}, error) {
		nextLink, needsTrim := calculateNextLink(meta, queryOptions, results, r)
		if needsTrim && queryOptions.Top != nil {
			results = h.trimResults(results, *queryOptions.Top)
		}
		return nextLink, results, nil
	}
}

func (h *EntityHandler) afterReadCollection(r *http.Request) func(*query.QueryOptions, interface{}) (interface{}, bool, error) {
	return func(queryOptions *query.QueryOptions, results interface{}) (interface{}, bool, error) {
		return callAfterReadCollection(h.metadata, r, queryOptions, results)
	}
}

func (h *EntityHandler) fetchResults(ctx context.Context, queryOptions *query.QueryOptions, scopes []func(*gorm.DB) *gorm.DB) (interface{}, error) {
	modifiedOptions := *queryOptions
	if len(queryOptions.OrderBy) > 0 && !query.ShouldUseMapResults(queryOptions) {
		modifiedOptions.OrderBy = collectionCursorOrder(h.metadata, queryOptions.OrderBy)
		if queryOptions.Top != nil && *queryOptions.Top > 0 && query.CanDeferSelectProjection(queryOptions.Select, queryOptions.Expand, h.metadata) {
			// Keep cursor inputs in the SQL projection. The response serializer
			// still uses the original $select, so these fields stay hidden.
			modifiedOptions.Select = collectionCursorSelect(h.metadata, queryOptions.Select, queryOptions.OrderBy)
		}
	} else if query.ShouldUseMapResults(queryOptions) {
		modifiedOptions.OrderBy = groupedCursorOrder(queryOptions.Apply, queryOptions.OrderBy)
	}
	if queryOptions.Top != nil {
		topPlusOne := *queryOptions.Top + 1
		modifiedOptions.Top = &topPlusOne
	}

	// Fast path: serve the query entirely from the in-memory snapshot cache when
	// it is warm and the query is within the supported subset. Custom read scopes
	// (before-read hooks, type-cast filters) cannot be reproduced in memory, so
	// their presence forces the SQL path.
	if len(scopes) == 0 && h.entityCache != nil && h.snapshotSupportsCollection(queryOptions) {
		if snap, ok := h.cacheSnapshot(ctx); ok {
			resultsPtr := h.queryCollectionSnapshot(snap, queryOptions, &modifiedOptions)
			return h.postProcessCachedCollection(ctx, resultsPtr, queryOptions)
		}
	}

	db := applyCollectionScopes(h.db.WithContext(ctx), scopes)
	// Expand queries are resolved with per-parent lookups against the primary database.
	baseDB := h.db.WithContext(ctx)
	if len(scopes) > 0 {
		baseDB = baseDB.Scopes(scopes...)
	}

	if queryOptions.SkipToken != nil && query.ShouldUseMapResults(queryOptions) {
		db = h.applySkipTokenFilter(db, queryOptions)
	} else if queryOptions.SkipToken != nil {
		var err error
		db, err = applyCollectionCursor(db, h.metadata, queryOptions)
		if err != nil {
			return nil, &collectionRequestError{StatusCode: http.StatusBadRequest, ErrorCode: ErrMsgInvalidQueryOptions, Message: err.Error()}
		}
	}

	applyTopInMemoryForMapResults := false
	topInMemory := 0
	if query.ShouldUseMapResults(queryOptions) && modifiedOptions.Top != nil &&
		strings.EqualFold(db.Name(), "sqlserver") && len(modifiedOptions.OrderBy) == 0 {
		// SQL Server requires ORDER BY for OFFSET/FETCH and GORM injects key ordering
		// when LIMIT is used. For grouped/aggregated map results that do not project the
		// key column, this can produce invalid SQL. Apply TOP in memory instead.
		topInMemory = *modifiedOptions.Top
		modifiedOptions.Top = nil
		applyTopInMemoryForMapResults = true
	}

	// Get the table name for FTS from metadata (respects custom TableName() methods)
	tableName := h.metadata.TableName

	fts := h.ftsManager

	if containsHierarchy(modifiedOptions.Apply) {
		rows, err := h.executeHierarchyPipeline(db, &modifiedOptions, h.metadata)
		if err != nil {
			return nil, &collectionRequestError{StatusCode: http.StatusBadRequest, ErrorCode: ErrMsgInvalidQueryOptions, Message: err.Error()}
		}
		return rows, nil
	}
	if structuralIdx := findFirstStructuralTransformation(modifiedOptions.Apply); structuralIdx > 0 {
		structural := modifiedOptions.Apply[structuralIdx]
		switch structural.Type {
		case query.ApplyTypeConcat:
			modifiedOptions.Apply = promoteConcatToLeading(structuralIdx, modifiedOptions.Apply)
		case query.ApplyTypeJoin, query.ApplyTypeOuterJoin:
			prefix := modifiedOptions.Apply[:structuralIdx]
			prefixOptions := modifiedOptions
			prefixOptions.Apply = prefix
			prefixOptions.OrderBy = nil
			prefixOptions.Skip = nil
			prefixOptions.Top = nil
			db = query.ApplyQueryOptionsWithFTS(db, &prefixOptions, h.metadata, fts, tableName, h.logger)
			modifiedOptions.Apply = modifiedOptions.Apply[structuralIdx:]
		}
	}

	if hasLeadingStructuralApplyTransformation(modifiedOptions.Apply) {
		var (
			results []map[string]interface{}
			err     error
		)
		switch modifiedOptions.Apply[0].Type {
		case query.ApplyTypeConcat:
			results, err = h.executeConcatApplyPipelineForMetadata(db, &modifiedOptions, fts, tableName, h.metadata)
		case query.ApplyTypeJoin, query.ApplyTypeOuterJoin:
			results, err = h.executeJoinApplyPipelineForMetadata(db, &modifiedOptions, h.metadata)
		case query.ApplyTypeNest:
			results, err = h.executeNestApplyPipeline(db, &modifiedOptions, fts, tableName, h.metadata)
		case query.ApplyTypeAddNested:
			results, err = h.executeAddNestedApplyPipeline(db, &modifiedOptions, h.metadata)
		default:
			err = fmt.Errorf("unsupported structural apply transformation: %s", modifiedOptions.Apply[0].Type)
		}
		if err != nil {
			if strings.Contains(err.Error(), "unsupported structural apply transformation") || strings.Contains(err.Error(), "unsupported transformation after structural apply execution") {
				return nil, &collectionRequestError{
					StatusCode: http.StatusBadRequest,
					ErrorCode:  ErrMsgInvalidQueryOptions,
					Message:    err.Error(),
				}
			}
			return nil, err
		}
		return results, nil
	}

	// When no explicit $orderby is provided, implicitly order by the primary key to give
	// clients a stable, deterministic result set on every request. Without this:
	//   - $skip-based pagination is inconsistent between the baseline fetch (no $top) and
	//     the offset fetch (with $top), because $top triggers server-driven paging with a
	//     different sort than natural DB order on SQLite and PostgreSQL.
	//   - $skiptoken cursor pagination can silently skip entities when the DB returns pages
	//     in non-deterministic order (e.g. heap order on PostgreSQL).
	//
	// Only applies to entity-result queries; $apply/$compute projections are excluded via
	// ShouldUseMapResults. Use clause.OrderByColumn with a structured clause.Column so GORM
	// applies dialect-correct quoting ("Products"."id" in PostgreSQL, `Products`.`id` in
	// MySQL). A raw "Table.Column" string is folded to lowercase by PostgreSQL for unquoted
	// identifiers, which fails when the table was created with a mixed-case name.
	//
	// Use the GORM-canonical table name (via the entity's TableName() method or GORM's own
	// NamingStrategy) to guarantee it matches the FROM clause that GORM will generate.
	// h.metadata.TableName uses a simpler pluralization that can diverge from GORM's
	// jinzhu/inflection for types without an explicit TableName() method.
	if len(modifiedOptions.OrderBy) == 0 &&
		!query.ShouldUseMapResults(queryOptions) && len(h.metadata.KeyProperties) > 0 {
		gormTableName := gormCanonicalTableName(db, h.metadata)
		for _, kp := range h.metadata.KeyProperties {
			db = db.Order(clause.OrderByColumn{
				Column: clause.Column{
					Table: gormTableName,
					Name:  kp.ColumnName,
				},
			})
		}
	}

	// Apply query options with FTS support
	db = query.ApplyQueryOptionsWithFTS(db, &modifiedOptions, h.metadata, fts, tableName, h.logger)

	// Check if search was applied at database level
	searchAppliedAtDB := false
	if val, ok := db.Get("_fts_search_applied"); ok {
		if applied, ok := val.(bool); ok && applied {
			searchAppliedAtDB = true
		}
	}

	if query.ShouldUseMapResults(queryOptions) {
		var results []map[string]interface{}
		if err := fastscan.FindMap(db, &results); err != nil {
			return nil, err
		}

		// Drivers do not agree on the concrete Go types used for computed SQL
		// expressions. Normalize only the projected compute aliases: MySQL-family
		// drivers may return text as []byte, while PostgreSQL returns DECIMAL
		// arithmetic as strings.
		normalizeComputedResultValues(results, queryOptions, h.metadata)

		// Some database drivers (notably PostgreSQL) return NUMERIC/DECIMAL columns
		// — the result type of SUM/AVG and of MIN/MAX over a decimal column — as
		// strings or []byte. Normalize aggregate columns to numbers so they
		// serialize as JSON numbers, not strings. Done before any in-memory rollup
		// so its arithmetic operates on numeric values.
		if len(queryOptions.Apply) > 0 {
			if aggAliases := query.AggregateAliases(queryOptions.Apply); len(aggAliases) > 0 {
				for _, row := range results {
					for alias := range aggAliases {
						if v, ok := row[alias]; ok {
							if num, converted := coerceNumericAggregate(v); converted {
								row[alias] = num
							}
						}
					}
				}
			}
		}

		// When a rollup() groupby was used, apply the multi-level aggregation in memory.
		if rollupGroupBy, ok := query.GetRollupGroupByFromDB(db); ok {
			var err error
			results, err = applyMapGroupByRollup(results, rollupGroupBy)
			if err != nil {
				return nil, err
			}
		}

		// If $select is specified, filter out computed properties that aren't selected
		if len(queryOptions.Select) > 0 && queryOptions.Compute != nil {
			computedAliases := make(map[string]bool)
			for _, expr := range queryOptions.Compute.Expressions {
				computedAliases[expr.Alias] = true
			}
			results = query.ApplySelectToMapResults(results, queryOptions.Select, h.metadata, computedAliases)
		}
		if applyTopInMemoryForMapResults {
			results = applyMapTopSkip(results, &topInMemory, nil)
		}
		return results, nil
	}

	sliceType := reflect.SliceOf(h.metadata.EntityType)
	resultsPtr := reflect.New(sliceType)
	// Avoid reserving an entire server page for a small result set.
	if modifiedOptions.Top != nil && *modifiedOptions.Top > 0 {
		resultsPtr.Elem().Set(reflect.MakeSlice(sliceType, 0, min(*modifiedOptions.Top, 64)))
	}
	results := resultsPtr.Interface()

	if err := fastscan.Find(db, results); err != nil {
		return nil, err
	}

	if len(queryOptions.Expand) > 0 {
		if err := query.ApplyPerParentExpand(baseDB, results, queryOptions.Expand, h.metadata); err != nil {
			return nil, err
		}
	}

	sliceValue := reflect.ValueOf(results).Elem().Interface()

	// Only apply in-memory search if it wasn't already applied at database level
	if queryOptions.Search != "" && !searchAppliedAtDB {
		sliceValue = query.ApplySearch(sliceValue, queryOptions.Search, h.metadata)
	}

	// Apply compute transformations to expanded entities
	if len(queryOptions.Expand) > 0 {
		sliceValue = query.ApplyExpandComputeToResults(sliceValue, queryOptions.Expand)
	}

	if len(queryOptions.Select) > 0 && !query.CanDeferSelectProjection(queryOptions.Select, queryOptions.Expand, h.metadata) {
		// When projection can be deferred, the struct results flow through unchanged
		// and the response serializer emits only the selected fields directly from
		// the structs — avoiding the per-row map materialization ApplySelect performs.
		sliceValue = query.ApplySelect(sliceValue, queryOptions.Select, h.metadata, queryOptions.Expand)
	}

	return sliceValue, nil
}

func hasLeadingStructuralApplyTransformation(apply []query.ApplyTransformation) bool {
	if len(apply) == 0 {
		return false
	}

	first := apply[0]
	switch first.Type {
	case query.ApplyTypeConcat:
		return first.Concat != nil
	case query.ApplyTypeJoin, query.ApplyTypeOuterJoin:
		return first.Join != nil
	case query.ApplyTypeNest:
		return first.Nest != nil
	case query.ApplyTypeAddNested:
		return first.AddNested != nil
	default:
		return false
	}
}

func findFirstStructuralTransformation(apply []query.ApplyTransformation) int {
	for i, tr := range apply {
		switch tr.Type {
		case query.ApplyTypeConcat:
			if tr.Concat != nil {
				return i
			}
		case query.ApplyTypeJoin, query.ApplyTypeOuterJoin:
			if tr.Join != nil {
				return i
			}
		case query.ApplyTypeNest:
			if tr.Nest != nil {
				return i
			}
		case query.ApplyTypeAddNested:
			if tr.AddNested != nil {
				return i
			}
		}
	}

	return -1
}

func promoteConcatToLeading(concatIdx int, apply []query.ApplyTransformation) []query.ApplyTransformation {
	if concatIdx <= 0 || concatIdx >= len(apply) {
		return apply
	}

	prefix := apply[:concatIdx]
	concat := apply[concatIdx]
	if concat.Concat == nil {
		return apply
	}

	newSequences := make([][]query.ApplyTransformation, len(concat.Concat.Sequences))
	for i, seq := range concat.Concat.Sequences {
		newSeq := make([]query.ApplyTransformation, 0, len(prefix)+len(seq))
		newSeq = append(newSeq, prefix...)
		newSeq = append(newSeq, seq...)
		newSequences[i] = newSeq
	}

	newConcat := concat
	newConcat.Concat = &query.ConcatTransformation{Sequences: newSequences}

	result := make([]query.ApplyTransformation, 0, 1+len(apply)-concatIdx-1)
	result = append(result, newConcat)
	result = append(result, apply[concatIdx+1:]...)

	return result
}

func applyMapTopSkip(results []map[string]interface{}, top *int, skip *int) []map[string]interface{} {
	if skip != nil {
		s := *skip
		if s >= len(results) {
			results = []map[string]interface{}{}
		} else if s > 0 {
			results = results[s:]
		}
	}

	if top != nil {
		t := *top
		if t <= 0 {
			results = []map[string]interface{}{}
		} else if t < len(results) {
			results = results[:t]
		}
	}

	return results
}

func applySupportedTailTransformations(results []map[string]interface{}, tail []query.ApplyTransformation) ([]map[string]interface{}, error) {
	for _, tr := range tail {
		switch tr.Type {
		case query.ApplyTypeConcat:
			combined := make([]map[string]interface{}, 0)
			for _, branch := range tr.Concat.Sequences {
				part, err := applySupportedTailTransformations(cloneApplyRows(results), branch)
				if err != nil {
					return nil, err
				}
				combined = append(combined, part...)
			}
			results = combined
		case query.ApplyTypeIdentity:
			// no-op
		case query.ApplyTypeFilter:
			results = applyMapFilter(results, tr.Filter)
		case query.ApplyTypeOrderBy:
			applyMapOrderBy(results, tr.OrderBy)
		case query.ApplyTypeSkip:
			results = applyMapTopSkip(results, nil, tr.Skip)
		case query.ApplyTypeTop:
			results = applyMapTopSkip(results, tr.Top, nil)
		case query.ApplyTypeAggregate:
			var err error
			results, err = applyMapAggregate(results, tr.Aggregate)
			if err != nil {
				return nil, err
			}
		case query.ApplyTypeGroupBy:
			var err error
			results, err = applyMapGroupBy(results, tr.GroupBy)
			if err != nil {
				return nil, err
			}
		case query.ApplyTypeCompute:
			var err error
			results, err = applyMapCompute(results, tr.Compute)
			if err != nil {
				return nil, err
			}
		case query.ApplyTypeNest:
			if tr.Nest == nil {
				return nil, fmt.Errorf("nest requires a transformation")
			}
			nested, err := applySupportedTailTransformations(cloneApplyRows(results), tr.Nest.Apply)
			if err != nil {
				return nil, err
			}
			alias := tr.Nest.Alias
			if alias == "" {
				alias = "value"
			}
			results = []map[string]interface{}{{alias: nested}}
		default:
			return nil, fmt.Errorf("unsupported transformation after structural apply execution: %s", tr.Type)
		}
	}

	return results, nil
}

func applyMapAggregate(results []map[string]interface{}, agg *query.AggregateTransformation) ([]map[string]interface{}, error) {
	if agg == nil || len(agg.Expressions) == 0 {
		return results, nil
	}

	row := make(map[string]interface{})

	for _, expr := range agg.Expressions {
		switch {
		case expr.Property == "$count":
			row[expr.Alias] = float64(len(results))
		case expr.Method == query.AggregationCount:
			count := 0
			for _, r := range results {
				if v, ok := getNestedMapValueCaseInsensitive(r, expr.Property); ok && v != nil {
					count++
				}
			}
			row[expr.Alias] = float64(count)
		case expr.Method == query.AggregationCountDistinct:
			seen := make(map[string]bool)
			for _, r := range results {
				if v, ok := getNestedMapValueCaseInsensitive(r, expr.Property); ok && v != nil {
					seen[fmt.Sprintf("%v", v)] = true
				}
			}
			row[expr.Alias] = float64(len(seen))
		case expr.Method == query.AggregationSum:
			sum := 0.0
			for _, r := range results {
				if v, ok := getNestedMapValueCaseInsensitive(r, expr.Property); ok {
					if f, ok2 := toFloat64(v); ok2 {
						sum += f
					}
				}
			}
			row[expr.Alias] = sum
		case expr.Method == query.AggregationAvg:
			sum := 0.0
			count := 0
			for _, r := range results {
				if v, ok := getNestedMapValueCaseInsensitive(r, expr.Property); ok {
					if f, ok2 := toFloat64(v); ok2 {
						sum += f
						count++
					}
				}
			}
			if count > 0 {
				row[expr.Alias] = sum / float64(count)
			} else {
				row[expr.Alias] = nil
			}
		case expr.Method == query.AggregationMin:
			var minVal *float64
			for _, r := range results {
				if v, ok := getNestedMapValueCaseInsensitive(r, expr.Property); ok {
					if f, ok2 := toFloat64(v); ok2 {
						if minVal == nil || f < *minVal {
							minVal = &f
						}
					}
				}
			}
			if minVal != nil {
				row[expr.Alias] = *minVal
			} else {
				row[expr.Alias] = nil
			}
		case expr.Method == query.AggregationMax:
			var maxVal *float64
			for _, r := range results {
				if v, ok := getNestedMapValueCaseInsensitive(r, expr.Property); ok {
					if f, ok2 := toFloat64(v); ok2 {
						if maxVal == nil || f > *maxVal {
							maxVal = &f
						}
					}
				}
			}
			if maxVal != nil {
				row[expr.Alias] = *maxVal
			} else {
				row[expr.Alias] = nil
			}
		default:
			return nil, fmt.Errorf("unsupported aggregation method: %s", expr.Method)
		}
	}

	return []map[string]interface{}{row}, nil
}

func applyMapGroupBy(results []map[string]interface{}, groupBy *query.GroupByTransformation) ([]map[string]interface{}, error) {
	if groupBy == nil {
		return results, nil
	}

	// When rollup() is used, produce multiple aggregation levels in memory.
	if groupBy.Rollup != nil {
		return applyMapGroupByRollup(results, groupBy)
	}

	groups := make(map[string][]map[string]interface{})
	groupOrder := make([]string, 0)
	keyRowsByKey := make(map[string]map[string]interface{})

	for _, row := range results {
		keyParts := make([]string, 0, len(groupBy.Properties))
		keyRow := make(map[string]interface{})

		for _, prop := range groupBy.Properties {
			val, _ := getNestedMapValueCaseInsensitive(row, prop)
			val = dereferencePointerValue(val)
			keyParts = append(keyParts, fmt.Sprintf("%v=%v", prop, val))
			keyRow[prop] = val
		}

		key := strings.Join(keyParts, "|")

		if _, exists := groups[key]; !exists {
			groupOrder = append(groupOrder, key)
			keyRowsByKey[key] = keyRow
		}
		groups[key] = append(groups[key], row)
	}

	output := make([]map[string]interface{}, 0, len(groups))

	for _, key := range groupOrder {
		groupRows := groups[key]
		outRow := cloneMap(keyRowsByKey[key])

		if len(groupBy.Transform) > 0 {
			for _, tr := range groupBy.Transform {
				switch tr.Type {
				case query.ApplyTypeFilter:
					groupRows = applyMapFilter(groupRows, tr.Filter)
				case query.ApplyTypeAggregate:
					aggRows, err := applyMapAggregate(groupRows, tr.Aggregate)
					if err != nil {
						return nil, err
					}
					if len(aggRows) > 0 {
						for k, v := range aggRows[0] {
							outRow[k] = v
						}
					}
					groupRows = aggRows
				default:
					return nil, fmt.Errorf("unsupported nested groupby transformation: %s", tr.Type)
				}
			}
			if len(groupRows) == 0 {
				continue
			}
		}

		output = append(output, outRow)
	}

	return output, nil
}

// applyMapGroupByRollup implements the in-memory rollup aggregation for
// groupby((rollup(…)), aggregate(…)) transformations.
// It produces one output row per rollup level, ordered from most- to least-specific,
// and optionally a grand-total row when IncludeGrandTotal is true.
func applyMapGroupByRollup(results []map[string]interface{}, groupBy *query.GroupByTransformation) ([]map[string]interface{}, error) {
	rollup := groupBy.Rollup
	allProps := make([]string, 0, len(groupBy.Properties)+len(rollup.Properties))
	allProps = append(allProps, groupBy.Properties...)
	allProps = append(allProps, rollup.Properties...)

	// Compute the levels: from finest to coarsest grain.
	// Level i uses all regular properties + the first (N-i) rollup properties.
	// E.g. rollup(A, B) has levels: [A,B], [A], and grand-total if IncludeGrandTotal.
	var levels [][]string
	for i := 0; i <= len(rollup.Properties); i++ {
		// include regular props + the first (len-i) rollup props
		numRollup := len(rollup.Properties) - i
		level := make([]string, 0, len(groupBy.Properties)+numRollup)
		level = append(level, groupBy.Properties...)
		level = append(level, rollup.Properties[:numRollup]...)
		levels = append(levels, level)
	}
	// The last entry is the grand total (all rollup props are null).
	// Only include it if IncludeGrandTotal is true.
	if !rollup.IncludeGrandTotal {
		// Remove the grand total level (last entry: regular props only)
		levels = levels[:len(levels)-1]
	}

	output := make([]map[string]interface{}, 0)

	for _, levelProps := range levels {
		levelRows, err := applyMapGroupByForProps(results, levelProps, allProps, groupBy.Transform)
		if err != nil {
			return nil, err
		}
		output = append(output, levelRows...)
	}

	return output, nil
}

// applyMapGroupByForProps groups rows by levelProps, applies nested transforms,
// and sets any property in allProps not in levelProps to nil (rollup null marker).
func applyMapGroupByForProps(results []map[string]interface{}, levelProps []string, allProps []string, transforms []query.ApplyTransformation) ([]map[string]interface{}, error) {
	groups := make(map[string][]map[string]interface{})
	groupOrder := make([]string, 0)
	keyRowsByKey := make(map[string]map[string]interface{})

	levelPropSet := make(map[string]bool, len(levelProps))
	for _, p := range levelProps {
		levelPropSet[p] = true
	}

	for _, row := range results {
		keyParts := make([]string, 0, len(levelProps))
		keyRow := make(map[string]interface{})

		for _, prop := range levelProps {
			val, _ := getNestedMapValueCaseInsensitive(row, prop)
			val = dereferencePointerValue(val)
			keyParts = append(keyParts, fmt.Sprintf("%v=%v", prop, val))
			keyRow[prop] = val
		}

		key := strings.Join(keyParts, "|")
		if _, exists := groups[key]; !exists {
			groupOrder = append(groupOrder, key)
			keyRowsByKey[key] = keyRow
		}
		groups[key] = append(groups[key], row)
	}

	output := make([]map[string]interface{}, 0, len(groups))

	for _, key := range groupOrder {
		groupRows := groups[key]
		outRow := cloneMap(keyRowsByKey[key])

		// Set properties that belong to allProps but are not in levelProps to nil
		// (they represent the rolled-up dimensions for this aggregation level).
		for _, prop := range allProps {
			if !levelPropSet[prop] {
				outRow[prop] = nil
			}
		}

		if len(transforms) > 0 {
			for _, tr := range transforms {
				switch tr.Type {
				case query.ApplyTypeFilter:
					groupRows = applyMapFilter(groupRows, tr.Filter)
				case query.ApplyTypeAggregate:
					aggRows, err := applyMapAggregate(groupRows, tr.Aggregate)
					if err != nil {
						return nil, err
					}
					if len(aggRows) > 0 {
						for k, v := range aggRows[0] {
							outRow[k] = v
						}
					}
					groupRows = aggRows
				default:
					return nil, fmt.Errorf("unsupported nested groupby transformation: %s", tr.Type)
				}
			}
			if len(groupRows) == 0 {
				continue
			}
		}

		output = append(output, outRow)
	}

	return output, nil
}

func applyMapCompute(results []map[string]interface{}, compute *query.ComputeTransformation) ([]map[string]interface{}, error) {
	if compute == nil || len(compute.Expressions) == 0 {
		return results, nil
	}

	output := make([]map[string]interface{}, 0, len(results))
	for _, row := range results {
		newRow := cloneMap(row)
		for _, expr := range compute.Expressions {
			val, err := evaluateMapComputeExpression(row, expr.Expression)
			if err != nil {
				return nil, fmt.Errorf("failed to evaluate compute expression '%s': %w", expr.Alias, err)
			}
			newRow[expr.Alias] = val
		}
		output = append(output, newRow)
	}
	return output, nil
}

func evaluateMapComputeExpression(row map[string]interface{}, expr *query.FilterExpression) (interface{}, error) {
	if expr == nil {
		return nil, nil
	}

	// Literal value (no property, no children)
	if expr.Property == "" && expr.Left == nil && expr.Right == nil && expr.Value != nil {
		return expr.Value, nil
	}

	// Property lookup (no children, no operator arithmetic)
	if expr.Property != "" && expr.Left == nil && expr.Right == nil {
		val, _ := getNestedMapValueCaseInsensitive(row, expr.Property)
		return val, nil
	}

	// Arithmetic binary expression
	if expr.Left != nil && expr.Right != nil {
		leftVal, err := evaluateMapComputeExpression(row, expr.Left)
		if err != nil {
			return nil, err
		}
		rightVal, err := evaluateMapComputeExpression(row, expr.Right)
		if err != nil {
			return nil, err
		}

		lf, lok := toFloat64(leftVal)
		rf, rok := toFloat64(rightVal)

		if !lok || !rok {
			return nil, fmt.Errorf("non-numeric operands in compute arithmetic expression")
		}

		switch expr.Operator {
		case query.OpAdd:
			return lf + rf, nil
		case query.OpSub:
			return lf - rf, nil
		case query.OpMul:
			return lf * rf, nil
		case query.OpDiv:
			if rf == 0 {
				return nil, fmt.Errorf("division by zero in compute expression")
			}
			return lf / rf, nil
		case query.OpDivBy:
			if rf == 0 {
				return nil, fmt.Errorf("division by zero in compute expression")
			}
			return lf / rf, nil
		default:
			return nil, fmt.Errorf("unsupported operator in compute expression: %s", expr.Operator)
		}
	}

	return nil, fmt.Errorf("invalid compute expression structure")
}

func applyMapFilter(results []map[string]interface{}, filter *query.FilterExpression) []map[string]interface{} {
	if filter == nil || len(results) == 0 {
		return results
	}

	filtered := make([]map[string]interface{}, 0, len(results))
	for _, row := range results {
		if evaluateMapFilterExpression(row, filter) {
			filtered = append(filtered, row)
		}
	}

	return filtered
}

func evaluateMapFilterExpression(row map[string]interface{}, expr *query.FilterExpression) bool {
	if expr == nil {
		return true
	}

	if expr.Left != nil && expr.Right != nil {
		left := evaluateMapFilterExpression(row, expr.Left)
		right := evaluateMapFilterExpression(row, expr.Right)
		result := false
		switch expr.Logical {
		case query.LogicalAnd:
			result = left && right
		case query.LogicalOr:
			result = left || right
		default:
			result = false
		}
		if expr.IsNot {
			return !result
		}
		return result
	}

	left, ok := getNestedMapValueCaseInsensitive(row, expr.Property)
	if !ok {
		return false
	}

	right := expr.Value
	if expr.ValueType == query.FilterValueProperty {
		name, ok := expr.Value.(string)
		if !ok {
			return false
		}
		right, ok = getNestedMapValueCaseInsensitive(row, name)
		if !ok {
			return false
		}
	}
	result := evaluateFilterComparison(left, expr.Operator, right)
	if expr.IsNot {
		return !result
	}
	return result
}

func getNestedMapValueCaseInsensitive(row map[string]interface{}, propertyPath string) (interface{}, bool) {
	segments := strings.Split(propertyPath, "/")
	if len(segments) == 0 {
		return nil, false
	}

	var current interface{} = row
	for _, segment := range segments {
		m, ok := current.(map[string]interface{})
		if !ok {
			return nil, false
		}

		next, found := getMapValueCaseInsensitive(m, segment)
		if !found {
			return nil, false
		}
		current = next
	}

	return current, true
}

func evaluateFilterComparison(left interface{}, op query.FilterOperator, right interface{}) bool {
	left = unwrapFilterOperand(left)
	right = unwrapFilterOperand(right)
	if op == query.OpIn {
		if values, ok := right.([]interface{}); ok {
			for _, value := range values {
				if evaluateFilterComparison(left, query.OpEqual, value) {
					return true
				}
			}
		}
		return false
	}
	if left == nil || right == nil {
		switch op {
		case query.OpEqual, query.OpGreaterThanOrEqual, query.OpLessThanOrEqual:
			return left == nil && right == nil
		case query.OpNotEqual:
			return (left == nil) != (right == nil)
		default:
			return false
		}
	}
	switch op {
	case query.OpEqual:
		return compareMapValue(left, right) == 0
	case query.OpNotEqual:
		return compareMapValue(left, right) != 0
	case query.OpGreaterThan:
		return compareMapValue(left, right) > 0
	case query.OpGreaterThanOrEqual:
		return compareMapValue(left, right) >= 0
	case query.OpLessThan:
		return compareMapValue(left, right) < 0
	case query.OpLessThanOrEqual:
		return compareMapValue(left, right) <= 0
	case query.OpContains:
		// contains()/startswith()/endswith() use ordinal (case-sensitive) string
		// comparison per the OData v4.0 URL Conventions spec (Part 2, Sec. 5.1.1.7).
		return strings.Contains(fmt.Sprintf("%v", left), fmt.Sprintf("%v", right))
	case query.OpStartsWith:
		return strings.HasPrefix(fmt.Sprintf("%v", left), fmt.Sprintf("%v", right))
	case query.OpEndsWith:
		return strings.HasSuffix(fmt.Sprintf("%v", left), fmt.Sprintf("%v", right))
	default:
		return false
	}
}

// Unwrap nullable scalar pointers without converting integer precision or
// conflating a literal string such as "<nil>" with an actual null.
func unwrapFilterOperand(value interface{}) interface{} {
	rv := reflect.ValueOf(value)
	if !rv.IsValid() || rv.Kind() != reflect.Ptr {
		return value
	}
	for rv.IsValid() && rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() {
		return nil
	}
	return rv.Interface()
}

func compareMapValue(left interface{}, right interface{}) int {
	if lf, ok := toFloat64(left); ok {
		if rf, ok := toFloat64(right); ok {
			switch {
			case lf < rf:
				return -1
			case lf > rf:
				return 1
			default:
				return 0
			}
		}
	}

	ls := fmt.Sprintf("%v", left)
	rs := fmt.Sprintf("%v", right)
	switch {
	case ls < rs:
		return -1
	case ls > rs:
		return 1
	default:
		return 0
	}
}

func cloneMap(in map[string]interface{}) map[string]interface{} {
	if len(in) == 0 {
		return map[string]interface{}{}
	}
	out := make(map[string]interface{}, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func entityValueToMap(value reflect.Value, entityMetadata *metadata.EntityMetadata) map[string]interface{} {
	for value.IsValid() && value.Kind() == reflect.Ptr {
		if value.IsNil() {
			return nil
		}
		value = value.Elem()
	}
	if !value.IsValid() || value.Kind() != reflect.Struct || entityMetadata == nil {
		return nil
	}

	result := make(map[string]interface{})
	for _, prop := range entityMetadata.Properties {
		if prop.IsNavigationProp {
			continue
		}
		field := value.FieldByName(prop.FieldName)
		if !field.IsValid() || !field.CanInterface() {
			continue
		}
		result[prop.JsonName] = field.Interface()
	}

	return result
}

func childPreloadScope(targetMetadata *metadata.EntityMetadata) func(*gorm.DB) *gorm.DB {
	return func(db *gorm.DB) *gorm.DB {
		if targetMetadata != nil && targetMetadata.KeyProperty != nil && targetMetadata.KeyProperty.ColumnName != "" {
			return db.Order(targetMetadata.KeyProperty.ColumnName)
		}
		return db
	}
}

func (h *EntityHandler) executeJoinApplyPipelineForMetadata(db *gorm.DB, options *query.QueryOptions, entityMetadata *metadata.EntityMetadata) ([]map[string]interface{}, error) {
	if options == nil || !hasLeadingStructuralApplyTransformation(options.Apply) {
		return nil, fmt.Errorf("invalid join apply pipeline")
	}
	if entityMetadata == nil {
		return nil, fmt.Errorf("missing entity metadata for join apply")
	}

	join := options.Apply[0]
	if join.Join == nil {
		return nil, fmt.Errorf("missing join transformation payload")
	}

	navProp := entityMetadata.FindNavigationProperty(join.Join.Property)
	if navProp == nil || !navProp.NavigationIsArray {
		return nil, fmt.Errorf("navigation property '%s' is not a collection", join.Join.Property)
	}

	targetMetadata, err := entityMetadata.ResolveNavigationTarget(navProp.Name)
	if err != nil {
		return nil, err
	}

	baseResults := reflect.New(reflect.SliceOf(entityMetadata.EntityType)).Interface()
	joinDB := db.Session(&gorm.Session{}).Preload(navProp.Name, childPreloadScope(targetMetadata))
	if err := joinDB.Find(baseResults).Error; err != nil {
		return nil, err
	}

	flattened := make([]map[string]interface{}, 0)
	items := reflect.ValueOf(baseResults).Elem()
	for i := 0; i < items.Len(); i++ {
		parentValue := items.Index(i)
		parentMap := entityValueToMap(parentValue, entityMetadata)
		if parentMap == nil {
			continue
		}

		navValue := parentValue.FieldByName(navProp.FieldName)
		for navValue.IsValid() && navValue.Kind() == reflect.Ptr {
			if navValue.IsNil() {
				break
			}
			navValue = navValue.Elem()
		}

		if !navValue.IsValid() || (navValue.Kind() != reflect.Slice && navValue.Kind() != reflect.Array) {
			if join.Type == query.ApplyTypeOuterJoin {
				row := cloneMap(parentMap)
				row[join.Join.Alias] = nil
				flattened = append(flattened, row)
			}
			continue
		}

		if navValue.Len() == 0 {
			if join.Type == query.ApplyTypeOuterJoin {
				row := cloneMap(parentMap)
				row[join.Join.Alias] = nil
				flattened = append(flattened, row)
			}
			continue
		}

		for j := 0; j < navValue.Len(); j++ {
			row := cloneMap(parentMap)
			row[join.Join.Alias] = entityValueToMap(navValue.Index(j), targetMetadata)
			flattened = append(flattened, row)
		}
	}

	if len(join.Join.Transform) > 0 {
		flattenedTransforms := make([]query.ApplyTransformation, 0, len(join.Join.Transform))
		for _, tr := range join.Join.Transform {
			switch tr.Type {
			case query.ApplyTypeIdentity, query.ApplyTypeFilter, query.ApplyTypeOrderBy, query.ApplyTypeSkip, query.ApplyTypeTop:
				flattenedTransforms = append(flattenedTransforms, tr)
			default:
				return nil, fmt.Errorf("unsupported nested %s transformation: %s", join.Type, tr.Type)
			}
		}
		var err error
		flattened, err = applySupportedTailTransformations(flattened, flattenedTransforms)
		if err != nil {
			return nil, err
		}
	}

	flattened, err = applySupportedTailTransformations(flattened, options.Apply[1:])
	if err != nil {
		return nil, err
	}

	if len(options.OrderBy) > 0 {
		applyMapOrderBy(flattened, options.OrderBy)
	}
	flattened = applyMapTopSkip(flattened, options.Top, options.Skip)

	if len(options.Select) > 0 && options.Compute != nil {
		computedAliases := make(map[string]bool)
		for _, expr := range options.Compute.Expressions {
			computedAliases[expr.Alias] = true
		}
		flattened = query.ApplySelectToMapResults(flattened, options.Select, entityMetadata, computedAliases)
	}

	return flattened, nil
}

func (h *EntityHandler) executeNestApplyPipeline(db *gorm.DB, options *query.QueryOptions, fts *query.FTSManager, tableName string, entityMetadata *metadata.EntityMetadata) ([]map[string]interface{}, error) {
	if len(options.Apply) == 0 || options.Apply[0].Nest == nil {
		return nil, fmt.Errorf("invalid nest apply pipeline")
	}
	base := query.ApplyQueryOptionsWithFTS(db.Session(&gorm.Session{}), &query.QueryOptions{Apply: []query.ApplyTransformation{{Type: query.ApplyTypeIdentity}}}, entityMetadata, fts, tableName, h.logger)
	var rows []map[string]interface{}
	if err := base.Find(&rows).Error; err != nil {
		return nil, err
	}
	rows, err := applySupportedTailTransformations(rows, options.Apply)
	if err != nil {
		return nil, err
	}
	return applyMapSystemQueryOptions(rows, options, entityMetadata)
}

// executeAddNestedApplyPipeline evaluates the CS03 addnested transformation for
// a collection-valued navigation property. Each input entity is cloned and each
// requested transformation sequence is evaluated over that entity's related
// collection, producing a dynamic property under its alias.
func (h *EntityHandler) executeAddNestedApplyPipeline(db *gorm.DB, options *query.QueryOptions, entityMetadata *metadata.EntityMetadata) ([]map[string]interface{}, error) {
	if len(options.Apply) == 0 || options.Apply[0].AddNested == nil {
		return nil, fmt.Errorf("invalid addnested apply pipeline")
	}
	add := options.Apply[0].AddNested
	nav := entityMetadata.FindNavigationProperty(add.Path)
	if nav == nil || !nav.NavigationIsArray {
		return nil, fmt.Errorf("addnested path '%s' must be a collection navigation property", add.Path)
	}
	target, err := entityMetadata.ResolveNavigationTarget(add.Path)
	if err != nil {
		return nil, err
	}
	base := reflect.New(reflect.SliceOf(entityMetadata.EntityType)).Interface()
	if err := db.Session(&gorm.Session{}).Preload(nav.Name, childPreloadScope(target)).Find(base).Error; err != nil {
		return nil, err
	}
	items := reflect.ValueOf(base).Elem()
	results := make([]map[string]interface{}, 0, items.Len())
	for i := 0; i < items.Len(); i++ {
		parent := items.Index(i)
		row := entityValueToMap(parent, entityMetadata)
		if row == nil {
			continue
		}
		navValue := parent.FieldByName(nav.FieldName)
		children := make([]map[string]interface{}, 0)
		if navValue.IsValid() && navValue.Kind() == reflect.Slice {
			for j := 0; j < navValue.Len(); j++ {
				if child := entityValueToMap(navValue.Index(j), target); child != nil {
					children = append(children, child)
				}
			}
		}
		for _, seq := range add.Sequences {
			transformed, err := applySupportedTailTransformations(cloneApplyRows(children), seq.Apply)
			if err != nil {
				return nil, err
			}
			row[seq.Alias] = transformed
		}
		results = append(results, row)
	}

	// Apply the trailing transformations of the pipeline (everything after the
	// leading addnested) and the system query options to the transformed set,
	// mirroring the concat pipeline. Without this, tail transformations and the
	// system $filter would be silently dropped.
	results, err = applySupportedTailTransformations(results, options.Apply[1:])
	if err != nil {
		return nil, err
	}

	return applyMapSystemQueryOptions(results, options, entityMetadata)
}

func (h *EntityHandler) executeConcatApplyPipelineForMetadata(db *gorm.DB, options *query.QueryOptions, fts *query.FTSManager, tableName string, entityMetadata *metadata.EntityMetadata) ([]map[string]interface{}, error) {
	if options == nil || len(options.Apply) == 0 || options.Apply[0].Type != query.ApplyTypeConcat || options.Apply[0].Concat == nil {
		return nil, fmt.Errorf("invalid concat apply pipeline")
	}

	concat := options.Apply[0].Concat
	results := make([]map[string]interface{}, 0)

	for _, sequence := range concat.Sequences {
		seqOptions := *options
		seqOptions.Apply = sequence
		seqOptions.OrderBy = nil
		seqOptions.Skip = nil
		seqOptions.Top = nil

		seqOptions.Filter = nil
		seqOptions.Compute = nil
		seqOptions.Select = nil
		seqDB := db.Session(&gorm.Session{})
		var part []map[string]interface{}
		if idx := findFirstStructuralTransformation(sequence); idx >= 0 && sequence[idx].Type == query.ApplyTypeConcat {
			seqOptions.Apply = promoteConcatToLeading(idx, sequence)
			var err error
			part, err = h.executeConcatApplyPipelineForMetadata(seqDB, &seqOptions, fts, tableName, entityMetadata)
			if err != nil {
				return nil, err
			}
		} else {
			seqDB = query.ApplyQueryOptionsWithFTS(seqDB, &seqOptions, entityMetadata, fts, tableName, h.logger)
			if err := seqDB.Find(&part).Error; err != nil {
				return nil, err
			}
			normalizeComputedResultValues(part, &seqOptions, entityMetadata)
			for alias := range query.AggregateAliases(sequence) {
				for _, row := range part {
					if num, ok := coerceNumericAggregate(row[alias]); ok {
						row[alias] = num
					}
				}
			}
		}
		results = append(results, part...)
	}

	tail := options.Apply[1:]
	var err error
	results, err = applySupportedTailTransformations(results, tail)
	if err != nil {
		return nil, err
	}

	return applyMapSystemQueryOptions(results, options, entityMetadata)
}

// applyMapSystemQueryOptions applies the system query options ($compute, $filter,
// $orderby, $top/$skip, $select) to the in-memory map results produced by a
// structural apply pipeline (concat, nest, addnested), mirroring the semantics of
// the SQL execution path where system options operate on the transformed set.
func applyMapSystemQueryOptions(results []map[string]interface{}, options *query.QueryOptions, entityMetadata *metadata.EntityMetadata) ([]map[string]interface{}, error) {
	var err error
	if options.Compute != nil {
		results, err = applyMapCompute(results, options.Compute)
		if err != nil {
			return nil, err
		}
	}

	results = applyMapFilter(results, options.Filter)
	if len(options.OrderBy) > 0 {
		applyMapOrderBy(results, options.OrderBy)
	}

	results = applyMapTopSkip(results, options.Top, options.Skip)

	if len(options.Select) > 0 && options.Compute != nil {
		computedAliases := make(map[string]bool)
		for _, expr := range options.Compute.Expressions {
			computedAliases[expr.Alias] = true
		}
		results = query.ApplySelectToMapResults(results, options.Select, entityMetadata, computedAliases)
	}

	return results, nil
}

func applyMapOrderBy(results []map[string]interface{}, orderBy []query.OrderByItem) {
	sort.SliceStable(results, func(i, j int) bool {
		left := results[i]
		right := results[j]

		for _, item := range orderBy {
			lv, lok := getMapValueCaseInsensitive(left, item.Property)
			rv, rok := getMapValueCaseInsensitive(right, item.Property)

			cmp := compareMapValues(lv, lok, rv, rok)
			if cmp == 0 {
				continue
			}

			if item.Descending {
				return cmp > 0
			}
			return cmp < 0
		}

		return false
	})
}

func getMapValueCaseInsensitive(m map[string]interface{}, key string) (interface{}, bool) {
	if v, ok := m[key]; ok {
		return v, true
	}
	for k, v := range m {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return nil, false
}

// dereferencePointerValue dereferences a pointer value to its underlying value.
// GORM scans nullable/pointer struct fields (e.g. CategoryID *uint) as pointer
// values in map results. When building a group-by key with fmt.Sprintf, pointer
// addresses are printed instead of the pointed-to value, so two rows with the
// same CategoryID but different pointer addresses would get different keys.
// This function resolves the underlying value so that grouping works correctly.
func dereferencePointerValue(v interface{}) interface{} {
	if v == nil {
		return nil
	}
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	return rv.Interface()
}

func compareMapValues(left interface{}, leftOK bool, right interface{}, rightOK bool) int {
	if !leftOK && !rightOK {
		return 0
	}
	if !leftOK {
		return -1
	}
	if !rightOK {
		return 1
	}

	if lf, lok := toFloat64(left); lok {
		if rf, rok := toFloat64(right); rok {
			switch {
			case lf < rf:
				return -1
			case lf > rf:
				return 1
			default:
				return 0
			}
		}
	}

	ls := strings.ToLower(fmt.Sprintf("%v", left))
	rs := strings.ToLower(fmt.Sprintf("%v", right))
	if ls < rs {
		return -1
	}
	if ls > rs {
		return 1
	}
	return 0
}

func toFloat64(v interface{}) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int8:
		return float64(x), true
	case int16:
		return float64(x), true
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint:
		return float64(x), true
	case uint8:
		return float64(x), true
	case uint16:
		return float64(x), true
	case uint32:
		return float64(x), true
	case uint64:
		return float64(x), true
	default:
		return 0, false
	}
}

func calculateNextLink(meta *metadata.EntityMetadata, queryOptions *query.QueryOptions, sliceValue interface{}, r *http.Request) (*string, bool) {
	if queryOptions.Top == nil {
		return nil, false
	}
	if *queryOptions.Top == 0 {
		return nil, true
	}

	resultCount := reflect.ValueOf(sliceValue).Len()

	if resultCount > *queryOptions.Top {
		// $top limits the entire collection response, not each server page.
		// Carry only the remaining allowance into a continuation URL.
		continuation := r
		if rawTop := query.NormalizeQueryParams(r.URL.Query()).Get("$top"); rawTop != "" {
			requestedTop, err := strconv.Atoi(rawTop)
			if err == nil {
				remaining := requestedTop - *queryOptions.Top
				if remaining <= 0 {
					return nil, true
				}
				continuation = r.Clone(r.Context())
				urlCopy := *r.URL
				continuation.URL = &urlCopy
				values := query.NormalizeQueryParams(continuation.URL.Query())
				values.Set("$top", strconv.Itoa(remaining))
				continuation.URL.RawQuery = values.Encode()
			}
		}
		// Offset paging keeps the cursor outside transformations such as
		// topcount, which must run on the original input on every page.
		if meta != nil && len(queryOptions.Apply) == 0 {
			if nextURL := buildNextLinkWithSkipToken(meta, queryOptions, sliceValue, continuation); nextURL != nil {
				return nextURL, true
			}
		}

		currentSkip := 0
		if queryOptions.Skip != nil {
			currentSkip = *queryOptions.Skip
		}
		nextSkip := currentSkip + *queryOptions.Top

		fallbackURL := response.BuildNextLink(continuation, nextSkip)
		return &fallbackURL, true
	}

	return nil, false
}

// Capture the effective limit before invoking an application hook.
func (h *EntityHandler) afterReadPageLimit(options *query.QueryOptions) int {
	if options.Top != nil {
		return *options.Top
	}
	if h.maxPageSize > 0 {
		return h.maxPageSize
	}
	return -1
}

// An after-read hook sees only the current source page. Its replacement
// cannot be repaged using the source cursor, so reject an oversized result.
func (h *EntityHandler) validateAfterReadPage(w http.ResponseWriter, r *http.Request, results interface{}, limit int) bool {
	items := reflect.ValueOf(results)
	if limit >= 0 && items.Kind() == reflect.Slice && items.Len() > limit {
		h.logger.Error("After-read collection replacement exceeds page size", "rows", items.Len(), "limit", limit)
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError, "")
		return false
	}
	return true
}

func (h *EntityHandler) trimResults(sliceValue interface{}, maxLen int) interface{} {
	v := reflect.ValueOf(sliceValue)
	if v.Kind() != reflect.Slice {
		return sliceValue
	}

	if v.Len() <= maxLen {
		return sliceValue
	}

	if v.Len() > 0 && v.Index(0).Kind() == reflect.Map {
		if mapSlice, ok := sliceValue.([]map[string]interface{}); ok {
			return mapSlice[:maxLen]
		}
	}

	return v.Slice(0, maxLen).Interface()
}

func (h *EntityHandler) fetchResultsWithTypeCast(r *http.Request) func(*query.QueryOptions, []func(*gorm.DB) *gorm.DB) (interface{}, error) {
	ctx := r.Context()
	return func(queryOptions *query.QueryOptions, scopes []func(*gorm.DB) *gorm.DB) (interface{}, error) {
		results, err := h.fetchResults(ctx, queryOptions, scopes)
		if err != nil {
			return nil, err
		}

		if typeCast := GetTypeCast(ctx); typeCast != "" {
			results = h.filterCollectionByType(results, typeCast)
		}

		return results, nil
	}
}

func (h *EntityHandler) filterCollectionByType(results interface{}, typeCast string) interface{} {
	if typeCast == "" {
		return results
	}

	v := reflect.ValueOf(results)
	if v.Kind() != reflect.Slice {
		return results
	}

	filtered := reflect.MakeSlice(v.Type(), 0, v.Len())
	for i := 0; i < v.Len(); i++ {
		item := v.Index(i)
		if h.entityMatchesType(item.Interface(), typeCast) {
			filtered = reflect.Append(filtered, item)
		}
	}

	return filtered.Interface()
}

func (h *EntityHandler) buildTypeCastScope(typeCast string) func(*gorm.DB) *gorm.DB {
	if typeCast == "" {
		return nil
	}

	columnName := h.typeDiscriminatorColumn()
	if columnName == "" {
		return nil
	}

	typeNames := uniqueStrings(h.typeNameCandidates(typeCast))
	if len(typeNames) == 0 {
		typeNames = []string{typeCast}
	}

	values := make([]interface{}, 0, len(typeNames))
	for _, name := range typeNames {
		values = append(values, name)
	}

	if len(values) == 0 {
		return nil
	}

	return func(db *gorm.DB) *gorm.DB {
		return db.Where(clause.IN{Column: clause.Column{Name: columnName}, Values: values})
	}
}

// capPageSize runs after application hooks and client preferences. Never
// mutate a Top pointer shared with the service or entity defaults.
func (h *EntityHandler) capPageSize(options *query.QueryOptions) {
	if h.maxPageSize > 0 && options != nil {
		h.applyMaxPageSize(options, h.maxPageSize)
	}
}

func (h *EntityHandler) applyMaxPageSize(queryOptions *query.QueryOptions, maxPageSize int) *query.QueryOptions {
	if queryOptions.Top == nil || *queryOptions.Top > maxPageSize {
		queryOptions.Top = &maxPageSize
	}
	return queryOptions
}

// applyDefaultMaxTop applies the default max top limit if no explicit $top is set
// Priority: entity-level default > service-level default
func (h *EntityHandler) applyDefaultMaxTop(queryOptions *query.QueryOptions) *query.QueryOptions {
	// If $top is already explicitly set, don't override it
	if queryOptions.Top != nil {
		return queryOptions
	}

	// Try entity-level default first (from metadata)
	if h.metadata != nil && h.metadata.DefaultMaxTop != nil {
		queryOptions.Top = h.metadata.DefaultMaxTop
		return queryOptions
	}

	// Fall back to handler-level default (from service)
	if h.defaultMaxTop != nil {
		queryOptions.Top = h.defaultMaxTop
	}

	return queryOptions
}

func (h *EntityHandler) applySkipTokenFilter(db *gorm.DB, queryOptions *query.QueryOptions) *gorm.DB {
	if queryOptions.SkipToken == nil {
		return db
	}

	token, err := skiptoken.Decode(*queryOptions.SkipToken)
	if err != nil {
		return db
	}

	if len(queryOptions.OrderBy) > 0 {
		orderByProp := queryOptions.OrderBy[0]
		orderByValue, ok := token.OrderByValues[orderByProp.Property]
		if !ok {
			return db
		}

		var keyValue interface{}
		for keyProp := range token.KeyValues {
			keyValue = token.KeyValues[keyProp]
			break
		}

		var orderByColumnName string
		if orderByMetadata := h.metadata.FindProperty(orderByProp.Property); orderByMetadata != nil {
			// Use cached column name from metadata
			orderByColumnName = orderByMetadata.ColumnName
		}
		if orderByColumnName == "" {
			return db
		}

		var keyColumnName string
		for _, keyProp := range h.metadata.KeyProperties {
			// Use cached column name from metadata
			keyColumnName = keyProp.ColumnName
			break
		}

		if orderByProp.Descending {
			db = db.Where(fmt.Sprintf("(%s < ? OR (%s = ? AND %s > ?))",
				orderByColumnName, orderByColumnName, keyColumnName),
				orderByValue, orderByValue, keyValue)
		} else {
			db = db.Where(fmt.Sprintf("(%s > ? OR (%s = ? AND %s > ?))",
				orderByColumnName, orderByColumnName, keyColumnName),
				orderByValue, orderByValue, keyValue)
		}
	} else {
		var keyColumnName string
		var keyValue interface{}
		for _, keyProp := range h.metadata.KeyProperties {
			// Use cached column name from metadata
			keyColumnName = keyProp.ColumnName
			keyValue = token.KeyValues[keyProp.JsonName]
			break
		}

		if keyColumnName != "" && keyValue != nil {
			db = db.Where(fmt.Sprintf("%s > ?", keyColumnName), keyValue)
		}
	}

	return db
}

func (h *EntityHandler) validateSkipToken(queryOptions *query.QueryOptions) error {
	if queryOptions.SkipToken == nil {
		return nil
	}

	_, err := skiptoken.Decode(*queryOptions.SkipToken)
	if err != nil {
		return fmt.Errorf("invalid skiptoken: %w", err)
	}

	return nil
}

func extractAliasesFromApplyTransformation(trans *query.ApplyTransformation, aliases map[string]bool) {
	if trans == nil {
		return
	}

	switch trans.Type {
	case query.ApplyTypeConcat:
		if trans.Concat != nil {
			for _, seq := range trans.Concat.Sequences {
				for i := range seq {
					extractAliasesFromApplyTransformation(&seq[i], aliases)
				}
			}
		}
	case query.ApplyTypeGroupBy:
		if trans.GroupBy != nil {
			aliases["$count"] = true
			for i := range trans.GroupBy.Transform {
				extractAliasesFromApplyTransformation(&trans.GroupBy.Transform[i], aliases)
			}
		}
	case query.ApplyTypeAggregate:
		if trans.Aggregate != nil {
			for _, expr := range trans.Aggregate.Expressions {
				if expr.Alias != "" {
					aliases[expr.Alias] = true
				}
			}
		}
	case query.ApplyTypeCompute:
		if trans.Compute != nil {
			for _, expr := range trans.Compute.Expressions {
				if expr.Alias != "" {
					aliases[expr.Alias] = true
				}
			}
		}
	}
}

func (h *EntityHandler) validateComplexTypeUsage(queryOptions *query.QueryOptions) error {
	computedAliases := make(map[string]bool)
	if queryOptions.Compute != nil {
		for _, expr := range queryOptions.Compute.Expressions {
			computedAliases[expr.Alias] = true
		}
	}

	for i := range queryOptions.Apply {
		extractAliasesFromApplyTransformation(&queryOptions.Apply[i], computedAliases)
	}

	if queryOptions.Filter != nil {
		if err := h.validateFilterForComplexTypes(queryOptions.Filter, false, computedAliases); err != nil {
			return err
		}
	}

	for _, orderBy := range queryOptions.OrderBy {
		if computedAliases[orderBy.Property] {
			continue
		}

		// Allow single-entity navigation property paths (e.g., "Category/Name")
		// per OData v4 spec section 5.1.1.15 - properties of entities related with
		// cardinality 0..1 or 1 can be used as path expressions in $orderby
		if h.metadata.IsSingleEntityNavigationPath(orderBy.Property) {
			continue
		}

		prop, _, err := h.metadata.ResolvePropertyPath(orderBy.Property)
		if err != nil {
			return fmt.Errorf("property path '%s' is not supported", orderBy.Property)
		}
		if prop.IsNavigationProp {
			return fmt.Errorf("ordering by navigation property '%s' is not supported", orderBy.Property)
		}
		if prop.IsComplexType {
			return fmt.Errorf("ordering by complex type property '%s' is not supported", orderBy.Property)
		}
	}

	return nil
}

// validateFilterForComplexTypes recursively validates a filter expression for complex type usage
// The insideLambda parameter indicates if we're validating properties inside a lambda predicate
// The computedAliases parameter contains aliases of computed properties that should be skipped
func (h *EntityHandler) validateFilterForComplexTypes(filter *query.FilterExpression, insideLambda bool, computedAliases map[string]bool) error {
	if filter == nil {
		return nil
	}

	// Skip property validation if we're inside a lambda predicate
	// Properties inside lambda predicates refer to the related entity, not the current entity
	if !insideLambda && filter.Property != "" && !strings.HasPrefix(filter.Property, "_") {
		// Allow $it (current instance reference) - used in isof() per OData v4 spec 5.1.1.11.4
		// $it can appear when isof() is used with a single argument to check entity type
		if filter.Property == "$it" {
			// $it is valid when used with isof operator or when part of a comparison involving isof
			if filter.Operator != query.OpIsOf && filter.Operator != query.OpEqual && filter.Operator != query.OpNotEqual {
				return fmt.Errorf("property path '$it' can only be used with isof() function")
			}
			// No further validation needed for $it
			goto validateChildren
		}

		// Skip validation for computed properties
		if computedAliases[filter.Property] {
			goto validateChildren
		}

		// Allow lambda operators (any/all) on navigation properties - OData v4 spec 5.1.1.10
		if filter.Operator == query.OpAny || filter.Operator == query.OpAll {
			// For lambda operators, the property is the navigation property
			// The predicate is stored in filter.Left
			prop, _, err := h.metadata.ResolvePropertyPath(filter.Property)
			if err != nil {
				return fmt.Errorf("property path '%s' is not supported", filter.Property)
			}
			if !prop.IsNavigationProp {
				return fmt.Errorf("lambda operator '%s' can only be used with navigation properties", filter.Operator)
			}
			goto validateChildren
		}

		// Check if this is a single-entity navigation property path (e.g., "Team/ClubID")
		// Per OData v4 spec 5.1.1.15, single-entity navigation properties support direct property access
		if h.metadata.IsSingleEntityNavigationPath(filter.Property) {
			// This is valid - single-entity navigation property paths are allowed
			goto validateChildren
		}

		// Allow collection navigation path counts, e.g. "Descriptions/$count" or
		// "Products/$count($filter=Price gt 100)".
		// These are validated by the query parser and translated to correlated COUNT subqueries.
		if query.IsCollectionCountPath(filter.Property, h.metadata) {
			goto validateChildren
		}

		// Check if this looks like a navigation property path but wasn't validated above
		// This provides better error messages for invalid navigation paths
		if strings.Contains(filter.Property, "/") {
			segments := strings.Split(filter.Property, "/")
			if len(segments) >= 2 {
				firstSegment := strings.TrimSpace(segments[0])
				navProp := h.metadata.FindNavigationProperty(firstSegment)
				if navProp != nil {
					if navProp.NavigationIsArray {
						return fmt.Errorf("filtering by collection navigation property '%s' requires lambda operators (use any/all)", firstSegment)
					}
					// Multi-level navigation paths are not currently supported
					if len(segments) > 2 {
						return fmt.Errorf("multi-level navigation paths like '%s' are not currently supported (only single-level paths like 'NavProp/Property')", filter.Property)
					}
				}
			}
		}

		prop, _, err := h.metadata.ResolvePropertyPath(filter.Property)
		if err != nil {
			return fmt.Errorf("property path '%s' is not supported", filter.Property)
		}
		if prop.IsNavigationProp {
			// Only collection navigation properties require any/all operators
			if prop.NavigationIsArray {
				return fmt.Errorf("filtering by collection navigation property '%s' is not supported (use any/all operators)", filter.Property)
			}
			if filter.Value == nil && (filter.Operator == query.OpEqual || filter.Operator == query.OpNotEqual) {
				goto validateChildren
			}
			// Single-entity navigation properties are only supported as terminal values for null checks.
			return fmt.Errorf("filtering by navigation property '%s' requires a property path (e.g., '%s/PropertyName')", filter.Property, filter.Property)
		}
		if prop.IsComplexType {
			// Per OData v4.01 spec, eq and ne may be used with complex-typed operands.
			// Only null semantics are supported: eq null checks all embedded fields are null,
			// ne null checks at least one embedded field is non-null.
			if filter.Operator != query.OpEqual && filter.Operator != query.OpNotEqual {
				return fmt.Errorf("complex type property '%s' can only be used with eq or ne operators in $filter", filter.Property)
			}
			if filter.Value != nil {
				return fmt.Errorf("complex type property '%s' can only be compared to null using eq or ne", filter.Property)
			}
			// Allow null comparison - SQL generation expands to per-field null checks
		}
	}

validateChildren:
	isLambda := filter.Operator == query.OpAny || filter.Operator == query.OpAll

	if filter.Left != nil {
		if err := h.validateFilterForComplexTypes(filter.Left, insideLambda || isLambda, computedAliases); err != nil {
			return err
		}
	}

	if filter.Right != nil {
		if err := h.validateFilterForComplexTypes(filter.Right, insideLambda, computedAliases); err != nil {
			return err
		}
	}

	return nil
}

func (h *EntityHandler) getTotalCount(ctx context.Context, queryOptions *query.QueryOptions, w http.ResponseWriter, r *http.Request, scopes []func(*gorm.DB) *gorm.DB) *int64 {
	if !queryOptions.Count {
		return nil
	}

	count, err := h.countEntities(ctx, queryOptions, scopes)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, ErrMsgDatabaseError, err.Error())
		return nil
	}
	return &count
}

// coerceNumericAggregate converts a string or []byte aggregate value to a
// float64 when it parses as a number. Some database drivers (e.g. PostgreSQL)
// return NUMERIC/DECIMAL aggregates as strings; this normalizes them so they
// serialize as JSON numbers. Values that are already numeric, or strings that do
// not parse as numbers (e.g. a min()/max() over a text column), are left
// unchanged (converted=false).
// gormCanonicalTableName returns the table name that GORM will use in the FROM clause
// for the given entity metadata. It honours the entity's TableName() method first, and
// falls back to db.NamingStrategy (GORM's own jinzhu/inflection-based pluralization).
// This avoids mismatches with h.metadata.TableName which uses a simpler pluralization
// that can diverge from GORM's for types without an explicit TableName() method.
func gormCanonicalTableName(db *gorm.DB, meta *metadata.EntityMetadata) string {
	if meta.EntityType != nil {
		instance := reflect.New(meta.EntityType).Interface()
		if tabler, ok := instance.(interface{ TableName() string }); ok {
			return tabler.TableName()
		}
		if db.NamingStrategy != nil {
			return db.NamingStrategy.TableName(meta.EntityType.Name())
		}
	}
	return meta.TableName
}

func coerceNumericAggregate(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil {
			return f, true
		}
	case []byte:
		if f, err := strconv.ParseFloat(strings.TrimSpace(string(n)), 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

func normalizeComputedResultValues(results []map[string]interface{}, options *query.QueryOptions, entityMetadata *metadata.EntityMetadata) {
	if options == nil {
		return
	}
	allAliases := make(map[string]bool)
	numericAliases := make(map[string]bool)
	collect := func(compute *query.ComputeTransformation) {
		if compute == nil {
			return
		}
		for _, expression := range compute.Expressions {
			if expression.Alias == "" {
				continue
			}
			allAliases[expression.Alias] = true
			if isNumericComputeExpression(expression.Expression) {
				numericAliases[expression.Alias] = true
			}
		}
	}
	collect(options.Compute)
	var walkApply func([]query.ApplyTransformation)
	walkApply = func(transformations []query.ApplyTransformation) {
		for _, transformation := range transformations {
			collect(transformation.Compute)
			if transformation.GroupBy != nil {
				walkApply(transformation.GroupBy.Transform)
			}
			if transformation.Concat != nil {
				for _, sequence := range transformation.Concat.Sequences {
					walkApply(sequence)
				}
			}
			if transformation.Join != nil {
				walkApply(transformation.Join.Transform)
			}
			if transformation.Nest != nil {
				walkApply(transformation.Nest.Apply)
			}
			if transformation.From != nil {
				walkApply(transformation.From.Transform)
			}
		}
	}
	walkApply(options.Apply)

	declaredProperties := make(map[string]bool)
	if entityMetadata != nil {
		for _, property := range entityMetadata.Properties {
			declaredProperties[strings.ToLower(property.JsonName)] = true
			declaredProperties[strings.ToLower(property.ColumnName)] = true
			declaredProperties[strings.ToLower(property.FieldName)] = true
		}
	}

	for _, row := range results {
		for alias, value := range row {
			_, explicitlyComputed := allAliases[alias]
			_, numericComputed := numericAliases[alias]
			// PostgreSQL can fold an unquoted alias, while dynamically projected
			// aliases are not part of the declared entity metadata. Treat either
			// form as a computed result column.
			if !explicitlyComputed {
				for knownAlias := range allAliases {
					if strings.EqualFold(knownAlias, alias) {
						explicitlyComputed = true
						numericComputed = numericAliases[knownAlias]
						break
					}
				}
			}
			if !explicitlyComputed && declaredProperties[strings.ToLower(alias)] {
				continue
			}

			if bytes, ok := value.([]byte); ok {
				value = string(bytes)
				row[alias] = value
			}
			if numericComputed || !declaredProperties[strings.ToLower(alias)] {
				if number, converted := coerceNumericAggregate(value); converted {
					row[alias] = number
				}
			}
		}
	}
}

func isNumericComputeExpression(expression *query.FilterExpression) bool {
	if expression == nil {
		return false
	}
	switch expression.Operator {
	case query.OpAdd, query.OpSub, query.OpMul, query.OpDiv, query.OpDivBy, query.OpMod,
		query.OpLength, query.OpIndexOf, query.OpCeiling, query.OpFloor, query.OpRound,
		query.OpYear, query.OpMonth, query.OpDay, query.OpHour, query.OpMinute, query.OpSecond,
		query.OpFractionalSeconds, query.OpTotalOffsetMinutes, query.OpTotalSeconds,
		query.OpGeoDistance, query.OpGeoLength:
		return true
	default:
		return false
	}
}

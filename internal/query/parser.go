package query

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
)

// QueryOptions represents parsed OData query options
type QueryOptions struct {
	Filter            *FilterExpression
	Select            []string
	SelectCollections []CollectionSelectOption // nested options on declared structural collections
	SelectComplex     []ComplexSelectOption    // nested compute on single complex values
	Expand            []ExpandOption
	OrderBy           []OrderByItem
	Top               *int
	Skip              *int
	SkipToken         *string // Skip token for server-driven paging
	DeltaToken        *string
	Count             bool
	Apply             []ApplyTransformation
	Search            string                 // Search query string
	Compute           *ComputeTransformation // Standalone $compute option
	Index             bool                   // $index query option - adds @odata.index annotations
	SchemaVersion     *string                // $schemaversion query option - for metadata versioning
}

// HasPropertySelectOptions reports whether response-local property projections are needed.
func (o *QueryOptions) HasPropertySelectOptions() bool {
	return o != nil && (len(o.SelectCollections) > 0 || len(o.SelectComplex) > 0 || hasExpandedPropertySelectOptions(o.Expand))
}

// HasPropertySelectOptions reports whether this expanded subtree
// requires property-local response projection.
func (o ExpandOption) HasPropertySelectOptions() bool {
	return len(o.SelectCollections) > 0 || len(o.SelectComplex) > 0 || hasExpandedPropertySelectOptions(o.Expand)
}
func hasExpandedPropertySelectOptions(options []ExpandOption) bool {
	for _, opt := range options {
		if opt.HasPropertySelectOptions() {
			return true
		}
	}
	return false
}

func hasExpandedCompute(options []ExpandOption) bool {
	for _, opt := range options {
		if opt.Compute != nil || hasExpandedCompute(opt.Expand) {
			return true
		}
	}
	return false
}

// CollectionSelectOption describes a property-local projection of a declared
// structural collection. Its pagination never affects the parent entity set.
type CollectionSelectOption struct {
	Property     string
	Top          *int
	Skip         *int
	Count        bool
	CountOnly    bool // a selected /$count path
	IncludeValue bool // a separate plain selection or wildcard also requests the collection
	OrderBy      *OrderByItem
	Filter       *CollectionSelectFilter
	Search       *CollectionSelectSearch
}

// ParserConfig contains configuration options for query parsing
type ParserConfig struct {
	// MaxInClauseSize limits the number of values in an IN clause (0 = unlimited)
	MaxInClauseSize int
	// MaxExpandDepth limits the depth of nested $expand operations (0 = unlimited)
	MaxExpandDepth int
}

// ExpandOption represents a single $expand clause
type ExpandOption struct {
	SelectCollections  []CollectionSelectOption // property-local options on the expanded entity
	SelectComplex      []ComplexSelectOption    // property-local complex compute on the expanded entity
	NavigationProperty string
	CountOnly          bool                   // path ends in /$count; return only the count annotation
	IsRef              bool                   // true when the path ends with /$ref (return entity references only)
	Select             []string               // Nested $select
	Expand             []ExpandOption         // Nested $expand
	Filter             *FilterExpression      // Nested $filter
	Search             string                 // Nested $search
	OrderBy            []OrderByItem          // Nested $orderby
	Top                *int                   // Nested $top
	Skip               *int                   // Nested $skip
	Compute            *ComputeTransformation // Nested $compute
	Count              bool                   // Nested $count - includes count of related entities
	Levels             *int                   // Nested $levels - depth of recursive expansion (special value -1 for "max")
	CycleReferences    bool                   // Replace repeated ancestors by references for normalized $levels=max
	RecursiveLevels    bool                   // A normalized named recursive branch has its generated repeat as the last nested expand
}

// OrderByItem represents a single orderby clause
type OrderByItem struct {
	Property   string
	Descending bool
}

// ApplyTransformation represents a single apply transformation
type ApplyTransformation struct {
	Type      ApplyTransformationType
	GroupBy   *GroupByTransformation
	Aggregate *AggregateTransformation
	Filter    *FilterExpression
	Compute   *ComputeTransformation
	OrderBy   []OrderByItem
	Top       *int
	Skip      *int
	Search    *string
	Hierarchy *HierarchyTransformation
	Concat    *ConcatTransformation
	Join      *JoinTransformation
	Set       *SetTransformation
	Function  *string
	Nest      *NestTransformation
	AddNested *AddNestedTransformation
	From      *FromTransformation
}

// ApplyTransformationType represents the type of apply transformation
type ApplyTransformationType string

const (
	ApplyTypeIdentity      ApplyTransformationType = "identity"
	ApplyTypeGroupBy       ApplyTransformationType = "groupby"
	ApplyTypeAggregate     ApplyTransformationType = "aggregate"
	ApplyTypeFilter        ApplyTransformationType = "filter"
	ApplyTypeCompute       ApplyTransformationType = "compute"
	ApplyTypeOrderBy       ApplyTransformationType = "orderby"
	ApplyTypeTop           ApplyTransformationType = "top"
	ApplyTypeSkip          ApplyTransformationType = "skip"
	ApplyTypeSearch        ApplyTransformationType = "search"
	ApplyTypeConcat        ApplyTransformationType = "concat"
	ApplyTypeJoin          ApplyTransformationType = "join"
	ApplyTypeOuterJoin     ApplyTransformationType = "outerjoin"
	ApplyTypeTopCount      ApplyTransformationType = "topcount"
	ApplyTypeBottomCount   ApplyTransformationType = "bottomcount"
	ApplyTypeTopPercent    ApplyTransformationType = "toppercent"
	ApplyTypeBottomPercent ApplyTransformationType = "bottompercent"
	ApplyTypeTopSum        ApplyTransformationType = "topsum"
	ApplyTypeBottomSum     ApplyTransformationType = "bottomsum"
	ApplyTypeAncestors     ApplyTransformationType = "ancestors"
	ApplyTypeDescendants   ApplyTransformationType = "descendants"
	ApplyTypeTraverse      ApplyTransformationType = "traverse"
	ApplyTypeFunction      ApplyTransformationType = "function"
	ApplyTypeNest          ApplyTransformationType = "nest"
	ApplyTypeAddNested     ApplyTransformationType = "addnested"
	ApplyTypeFrom          ApplyTransformationType = "from"
)

// ConcatTransformation represents concat(seq1,seq2,...) where each argument is
// an independent transformation sequence.
type ConcatTransformation struct {
	Sequences [][]ApplyTransformation
}

// JoinTransformation represents join(p as Alias) or outerjoin(p as Alias)
// over a collection-valued navigation property.
type JoinTransformation struct {
	Property  string
	Alias     string
	Transform []ApplyTransformation
}

// SetTransformation captures measure-based set transformations.
// Parameter is interpreted as:
// - topcount/bottomcount: count (integer)
// - toppercent/bottompercent: percentage (0..100)
// - topsum/bottomsum: cumulative threshold of measure
type SetTransformation struct {
	Measure   string
	Parameter float64
	Count     *int
}

// NestTransformation represents a nest($apply=...) transformation that nests
// a transformation sequence result as a sub-collection property on each input entity.
// The Alias field holds the name of the nested collection property in the response.
type NestTransformation struct {
	Apply []ApplyTransformation
	Alias string
}

// AddNestedTransformation adds transformed related resources as dynamic
// properties on each input instance.
type AddNestedTransformation struct {
	Path      string
	Sequences []AddNestedSequence
}

type AddNestedSequence struct {
	Apply []ApplyTransformation
	Alias string
}

// FromTransformation represents a from(NavigationPath)/... transformation that
// changes the current input collection to a related collection before applying
// the subsequent transformation sequence.
type FromTransformation struct {
	Path      string
	Transform []ApplyTransformation
}

// GroupByTransformation represents a groupby transformation
type GroupByTransformation struct {
	Properties []string
	AllValues  bool                  // True when $all is used instead of a property list
	Transform  []ApplyTransformation // Nested transformations (typically aggregate)
	Rollup     *RollupSpec           // Non-nil when rollup() is used in the property list
}

// RollupSpec represents a rollup() function call within the groupby property list.
// It defines a hierarchy of grouping levels that produce subtotals.
// For example, rollup(null, Region, Country) produces rows grouped by (Region, Country),
// then by (Region), and finally a grand total row where all rollup columns are null.
type RollupSpec struct {
	// Properties lists the rollup dimensions from most to least specific.
	Properties []string
	// IncludeGrandTotal is true when null was provided as the first argument to rollup().
	// When true, a grand total row (all rollup dimensions null) is included in the result.
	IncludeGrandTotal bool
}

// AggregateTransformation represents an aggregate transformation
type AggregateTransformation struct {
	Expressions []AggregateExpression
}

// AggregateExpression represents a single aggregation expression
type AggregateExpression struct {
	Property   string            // Property to aggregate
	Method     AggregationMethod // Aggregation method (sum, avg, min, max, count, etc.)
	Alias      string            // Alias for the result
	Expression *FilterExpression // Optional expression for countdistinct, etc.
}

// AggregationMethod represents aggregation methods
type AggregationMethod string

const (
	AggregationSum           AggregationMethod = "sum"
	AggregationAvg           AggregationMethod = "average"
	AggregationMin           AggregationMethod = "min"
	AggregationMax           AggregationMethod = "max"
	AggregationCount         AggregationMethod = "count"
	AggregationCountDistinct AggregationMethod = "countdistinct"
)

// ComputeTransformation represents a compute transformation
type ComputeTransformation struct {
	Expressions []ComputeExpression
}

// ComputeExpression represents a single compute expression
type ComputeExpression struct {
	Expression *FilterExpression
	Alias      string
}

// FilterExpression represents a parsed filter expression
type FilterExpression struct {
	Property        string
	Operator        FilterOperator
	Value           interface{}
	ValueType       string // Type hint (e.g. "duration" or FilterValueProperty); an untyped string value is a literal
	Left            *FilterExpression
	Right           *FilterExpression
	Logical         LogicalOperator
	IsNot           bool                  // Indicates if this is a NOT expression
	maxInClauseSize int                   // Maximum allowed size for IN clauses (internal use only)
	sourcePolicy    *compiledSourcePolicy // Server-side authorization predicate; never set by the request parser.
}

// FilterValueProperty identifies a right-hand property reference rather than a
// literal string. Parsed query expressions preserve this distinction.
const FilterValueProperty = "property"

// FilterOperator represents filter comparison operators
type FilterOperator string

const (
	OpEqual              FilterOperator = "eq"
	OpNotEqual           FilterOperator = "ne"
	OpGreaterThan        FilterOperator = "gt"
	OpGreaterThanOrEqual FilterOperator = "ge"
	OpLessThan           FilterOperator = "lt"
	OpLessThanOrEqual    FilterOperator = "le"
	OpIn                 FilterOperator = "in"
	OpContains           FilterOperator = "contains"
	OpStartsWith         FilterOperator = "startswith"
	OpEndsWith           FilterOperator = "endswith"
	OpToLower            FilterOperator = "tolower"
	OpToUpper            FilterOperator = "toupper"
	OpTrim               FilterOperator = "trim"
	OpLength             FilterOperator = "length"
	OpIndexOf            FilterOperator = "indexof"
	OpSubstring          FilterOperator = "substring"
	OpConcat             FilterOperator = "concat"
	OpHas                FilterOperator = "has"
	OpAdd                FilterOperator = "add"
	OpSub                FilterOperator = "sub"
	OpMul                FilterOperator = "mul"
	OpDiv                FilterOperator = "div"
	OpDivBy              FilterOperator = "divby"
	OpMod                FilterOperator = "mod"
	// Math functions
	OpCeiling FilterOperator = "ceiling"
	OpFloor   FilterOperator = "floor"
	OpRound   FilterOperator = "round"
	// Date functions
	OpYear               FilterOperator = "year"
	OpMonth              FilterOperator = "month"
	OpDay                FilterOperator = "day"
	OpHour               FilterOperator = "hour"
	OpMinute             FilterOperator = "minute"
	OpSecond             FilterOperator = "second"
	OpDate               FilterOperator = "date"
	OpTime               FilterOperator = "time"
	OpNow                FilterOperator = "now"
	OpFractionalSeconds  FilterOperator = "fractionalseconds"
	OpTotalOffsetMinutes FilterOperator = "totaloffsetminutes"
	OpTotalSeconds       FilterOperator = "totalseconds"
	OpMinDatetime        FilterOperator = "mindatetime"
	OpMaxDatetime        FilterOperator = "maxdatetime"
	// Lambda operators
	OpAny FilterOperator = "any"
	OpAll FilterOperator = "all"
	// Type conversion functions
	OpCast FilterOperator = "cast"
	OpIsOf FilterOperator = "isof"
	// Geospatial functions
	OpGeoDistance   FilterOperator = "geo.distance"
	OpGeoLength     FilterOperator = "geo.length"
	OpGeoIntersects FilterOperator = "geo.intersects"
	// OData v4.01 string functions
	OpMatchesPattern FilterOperator = "matchespattern"
)

// LogicalOperator represents logical operators for combining filters
type LogicalOperator string

const (
	LogicalAnd LogicalOperator = "and"
	LogicalOr  LogicalOperator = "or"
)

// validQueryOptions is a set of valid OData v4 system query options (lowercase with $ prefix)
var validQueryOptions = map[string]bool{
	"$filter":        true,
	"$select":        true,
	"$expand":        true,
	"$orderby":       true,
	"$top":           true,
	"$skip":          true,
	"$count":         true,
	"$search":        true,
	"$format":        true,
	"$compute":       true,
	"$index":         true,
	"$schemaversion": true,
	"$apply":         true,
	"$deltatoken":    true,
	"$skiptoken":     true,
}

// normalizeQueryOptionKey normalizes a query option key to lowercase with $ prefix
// per OData v4.01 spec: system query option names are case-insensitive and may be provided without the $ prefix
// Returns the normalized key if it's a valid OData system query option, otherwise returns the original key
func normalizeQueryOptionKey(key string) string {
	// Fast path: real OData requests almost always send already-lowercase, $-prefixed
	// keys ($filter, $select, ...). Check validity directly first so that common case
	// costs zero allocations, instead of always building a "$"+lower(key) candidate
	// that's only useful for the far rarer no-prefix form.
	if strings.HasPrefix(key, "$") {
		if validQueryOptions[key] {
			return key
		}
		lowercase := strings.ToLower(key)
		if validQueryOptions[lowercase] {
			return lowercase
		}
		// Unknown $ option - preserve original casing for error messages
		return key
	}

	// No $ prefix: OData 4.01 allows system options to be supplied without it.
	withDollar := "$" + strings.ToLower(key)
	if validQueryOptions[withDollar] {
		return withDollar
	}

	// Not a known OData system query option, return original
	return key
}

// normalizeQueryParams normalizes all query parameters to have lowercase $ prefix
// This allows case-insensitive query options and options without $ prefix
// Non-OData parameters are left unchanged
func normalizeQueryParams(queryParams url.Values) url.Values {
	return NormalizeQueryParams(queryParams)
}

// NormalizeQueryParams normalizes all query parameters to have lowercase $ prefix.
// This allows case-insensitive query options and options without $ prefix per OData 4.01.
// Non-OData parameters are left unchanged.
func NormalizeQueryParams(queryParams url.Values) url.Values {
	normalized := make(url.Values)

	for key, values := range queryParams {
		normalizedKey := normalizeQueryOptionKey(key)
		// Merge values under the normalized key so duplicates across case/$ forms
		// remain visible to validation.
		normalized[normalizedKey] = append(normalized[normalizedKey], values...)
	}

	return normalized
}

// validateQueryOptions validates that all query parameters starting with $ are valid OData query options
// and that no system query option appears more than once
func validateQueryOptions(queryParams url.Values) error {
	optionCounts := make(map[string]int)

	for key, values := range queryParams {
		// Only validate parameters that start with $
		if strings.HasPrefix(key, "$") {
			// Check if it's a valid option (key should already be normalized to lowercase)
			if !validQueryOptions[key] {
				return fmt.Errorf("unknown query option: '%s'", key)
			}

			optionCounts[key]++

			// Check for duplicate query parameters
			// According to OData spec, system query options should not appear more than once
			if len(values) > 1 {
				return fmt.Errorf("query option '%s' must not appear more than once", key)
			}
		}
	}

	// Check for duplicate options
	for option, count := range optionCounts {
		if count > 1 {
			return fmt.Errorf("query option '%s' must not appear more than once", option)
		}
	}

	return nil
}

// ParseQueryOptions parses OData query options from the URL
func ParseQueryOptions(queryParams url.Values, entityMetadata *metadata.EntityMetadata) (*QueryOptions, error) {
	return ParseQueryOptionsWithConfig(queryParams, entityMetadata, nil)
}

// ParseQueryOptionsWithConfigAndCaseSensitivity parses OData query options with explicit
// control over whether 4.01-style case-insensitive system query options are enabled.
// When caseInsensitive is false (4.0 behavior), system query options must be lowercase and
// $-prefixed, and expression keyword parsing remains case-sensitive.
func ParseQueryOptionsWithConfigAndCaseSensitivity(queryParams url.Values, entityMetadata *metadata.EntityMetadata, config *ParserConfig, caseInsensitive bool) (*QueryOptions, error) {
	options := &QueryOptions{}

	// Use default config if not provided
	if config == nil {
		config = &ParserConfig{}
	}

	// Extract and resolve parameter aliases (e.g., @p=10)
	paramAliases, err := extractParameterAliases(queryParams)
	if err != nil {
		return nil, err
	}

	// Resolve parameter aliases in query parameter values
	resolvedParams, err := resolveParameterAliases(queryParams, paramAliases)
	if err != nil {
		return nil, err
	}

	// Use resolved parameters for all subsequent parsing
	queryParams = resolvedParams

	if caseInsensitive {
		// OData v4.01: system query option names are case-insensitive and may omit '$'.
		queryParams = normalizeQueryParams(queryParams)
	}

	// Validate query option names and duplicates according to the selected behavior.
	if err := validateQueryOptions(queryParams); err != nil {
		return nil, err
	}

	// Extract computed aliases early for use in $orderby and $filter validation
	computedAliases := extractAllComputedAliases(queryParams)

	// Parse each query option
	if err := parseFilterOption(queryParams, entityMetadata, options, computedAliases, config, caseInsensitive); err != nil {
		return nil, err
	}

	if err := parseSelectOption(queryParams, entityMetadata, options, config, caseInsensitive); err != nil {
		return nil, err
	}

	if err := parseExpandOption(queryParams, entityMetadata, options, config, caseInsensitive); err != nil {
		return nil, err
	}

	if err := parseOrderByOption(queryParams, entityMetadata, options, computedAliases); err != nil {
		return nil, err
	}

	if err := parseTopOption(queryParams, options); err != nil {
		return nil, err
	}

	if err := parseSkipOption(queryParams, options); err != nil {
		return nil, err
	}

	if err := parseSkipTokenOption(queryParams, options); err != nil {
		return nil, err
	}

	parseDeltaTokenOption(queryParams, options)

	if err := parseCountOption(queryParams, options); err != nil {
		return nil, err
	}

	if err := parseApplyOption(queryParams, entityMetadata, options, config, caseInsensitive); err != nil {
		return nil, err
	}

	if err := parseSearchOption(queryParams, options); err != nil {
		return nil, err
	}

	if err := parseComputeOption(queryParams, entityMetadata, options, config); err != nil {
		return nil, err
	}
	if HasCountOnlyExpand(options.Expand) && (len(options.Apply) > 0 || options.Compute != nil || options.DeltaToken != nil || hasExpandedCompute(options.Expand)) {
		return nil, fmt.Errorf("count-only expansion cannot be combined with $apply, $compute or $deltatoken")
	}
	if options.HasPropertySelectOptions() && (len(options.Apply) > 0 || options.Compute != nil || options.DeltaToken != nil || hasExpandedCompute(options.Expand)) {
		return nil, fmt.Errorf("property select options cannot be combined with $apply, $compute or $deltatoken")
	}

	if err := parseIndexOption(queryParams, options); err != nil {
		return nil, err
	}

	if err := parseSchemaVersionOption(queryParams, options); err != nil {
		return nil, err
	}

	// Post-process: merge navigation property selections into expand options
	// This handles cases like $select=Product/Name with $expand=Product
	mergeNavigationSelects(options, entityMetadata)

	return options, nil
}

// ParseRawQuery parses a raw query string into url.Values, splitting only on '&'.
// Unlike url.ParseQuery, this preserves semicolons within parameter values, which is
// required for OData nested query options like $expand=Nav($select=A;$expand=B).
func ParseRawQuery(rawQuery string) url.Values {
	values := make(url.Values)
	if rawQuery == "" {
		return values
	}
	for _, part := range strings.Split(rawQuery, "&") {
		if part == "" {
			continue
		}
		key, value, _ := strings.Cut(part, "=")
		decodedKey, err := url.QueryUnescape(key)
		if err != nil {
			decodedKey = key
		}
		decodedValue, err := url.QueryUnescape(value)
		if err != nil {
			decodedValue = value
		}
		values.Add(decodedKey, decodedValue)
	}
	return values
}

// ParseQueryOptionsWithConfig parses OData query options from the URL with additional configuration
func ParseQueryOptionsWithConfig(queryParams url.Values, entityMetadata *metadata.EntityMetadata, config *ParserConfig) (*QueryOptions, error) {
	// Keep existing behavior for callers that don't explicitly negotiate version:
	// treat parsing as OData 4.01-compatible.
	return ParseQueryOptionsWithConfigAndCaseSensitivity(queryParams, entityMetadata, config, true)
}

// setMaxInClauseSizeRecursive sets the maxInClauseSize on a filter expression and all its children
func setMaxInClauseSizeRecursive(filter *FilterExpression, maxSize int) {
	if filter == nil {
		return
	}
	filter.maxInClauseSize = maxSize
	setMaxInClauseSizeRecursive(filter.Left, maxSize)
	setMaxInClauseSizeRecursive(filter.Right, maxSize)
}

// parseFilterOption parses the $filter query parameter
func parseFilterOption(queryParams url.Values, entityMetadata *metadata.EntityMetadata, options *QueryOptions, computedAliases map[string]bool, config *ParserConfig, caseInsensitive bool) error {
	if filterValues, exists := queryParams["$filter"]; exists {
		filterStr := ""
		if len(filterValues) > 0 {
			filterStr = filterValues[0]
		}
		if strings.TrimSpace(filterStr) == "" {
			return fmt.Errorf("invalid $filter: filter expression cannot be empty")
		}
		maxInClauseSize := 0
		if config != nil {
			maxInClauseSize = config.MaxInClauseSize
		}
		filter, err := parseFilterWithMode(filterStr, entityMetadata, computedAliases, maxInClauseSize, caseInsensitive)
		if err != nil {
			return fmt.Errorf("invalid $filter: %w", err)
		}
		// Set maxInClauseSize on all filter expressions for apply_filter.go usage
		if config != nil && config.MaxInClauseSize > 0 {
			setMaxInClauseSizeRecursive(filter, config.MaxInClauseSize)
		}
		options.Filter = filter
	}
	return nil
}

// parseSelectOption parses the $select query parameter
func parseSelectOption(queryParams url.Values, entityMetadata *metadata.EntityMetadata, options *QueryOptions, config *ParserConfig, caseInsensitive bool) error {
	if selectStr := queryParams.Get("$select"); selectStr != "" {
		selectedProps, selectedExpands, err := parseSelectWithNestedOptions(selectStr, entityMetadata, config, caseInsensitive, options)
		if err != nil {
			return fmt.Errorf("invalid $select: %w", err)
		}
		if len(selectedExpands) > 0 {
			options.Expand = mergeExpandOptions(options.Expand, selectedExpands)
		}

		// If $compute or $apply with compute is present, we need to extract computed property aliases
		// to avoid validation errors for properties that will be computed
		computedAliases := make(map[string]bool)

		// Check for standalone $compute parameter
		if computeStr := queryParams.Get("$compute"); computeStr != "" {
			aliases := extractComputeAliasesFromString(computeStr)
			for alias := range aliases {
				computedAliases[alias] = true
			}
		}

		// Check for compute within $apply
		if applyStr := queryParams.Get("$apply"); applyStr != "" {
			aliases := extractComputedAliases(applyStr)
			for alias := range aliases {
				computedAliases[alias] = true
			}
		}

		if entityMetadata == nil {
			options.Select = selectedProps
			return nil
		}

		// Validate that all selected properties exist (either as entity properties or computed properties).
		for _, propName := range selectedProps {
			// Wildcard '*' selects all declared structural properties.
			if propName == "*" {
				continue
			}

			if annotation, ok := ParseAnnotationSelectItem(propName); ok {
				if annotation.Property != "" {
					prop := entityMetadata.FindProperty(annotation.Property)
					if prop == nil || prop.IsNavigationProp {
						return fmt.Errorf("annotation selection requires a declared structural property")
					}
				}
				continue
			}

			if _, ok := ParseOperationSelectItem(propName); ok {
				continue
			}

			if strings.Contains(propName, "/") {
				if !propertyExists(propName, entityMetadata) {
					return fmt.Errorf("property '%s' does not exist in entity type", propName)
				}
			} else {
				// Regular property validation (also check computed aliases)
				if !propertyExists(propName, entityMetadata) && !computedAliases[propName] {
					// Allow computed properties (IsComputed=true) - they can be selected but not filtered/ordered
					prop := entityMetadata.FindProperty(propName)
					if prop == nil || !prop.IsComputed {
						return fmt.Errorf("property '%s' does not exist in entity type", propName)
					}
				}
			}
		}
		options.Select = selectedProps
	}
	return nil
}

func parseSelectWithNestedOptions(selectStr string, entityMetadata *metadata.EntityMetadata, config *ParserConfig, caseInsensitive bool, options *QueryOptions) ([]string, []ExpandOption, error) {
	parts, err := splitWithDelimiter(selectStr, ',')
	if err != nil {
		return nil, nil, err
	}
	selectedProps := make([]string, 0, len(parts))
	selectedExpands := make([]ExpandOption, 0)
	optionPaths := make(map[string]bool)
	var countPaths map[string]bool

	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if _, ok := ParseOperationSelectItem(part); ok {
			selectedProps = append(selectedProps, part)
			continue
		}

		openIdx := strings.IndexByte(part, '(')
		path := part
		if openIdx >= 0 {
			path = strings.TrimSpace(part[:openIdx])
		}
		if name, ok := selectedCollectionCountPath(path); ok {
			if entityMetadata == nil || !caseInsensitive {
				return nil, nil, fmt.Errorf("count-only selection requires a declared collection")
			}
			prop := entityMetadata.FindProperty(name)
			if prop == nil || !prop.IsStringCollection {
				return nil, nil, fmt.Errorf("count-only selection requires a supported structural collection: %q", name)
			}
			hasOptions := openIdx >= 0
			if optionPaths[prop.JsonName] {
				// A repeated bare count path is the same select item.
				if priorOptions, found := countPaths[prop.JsonName]; found {
					if !priorOptions && !hasOptions {
						continue
					}
					if !priorOptions || !hasOptions {
						return nil, nil, fmt.Errorf("multiple count projections for property %q are not supported", name)
					}
				} else if !hasOptions {
					return nil, nil, fmt.Errorf("combining a count-only path and nested value options for %q is not yet supported", name)
				}
				return nil, nil, fmt.Errorf("select options for property %q must not appear more than once", name)
			}
			collection := CollectionSelectOption{Property: prop.JsonName, Count: true, CountOnly: true}
			if hasOptions {
				if !strings.HasSuffix(part, ")") {
					return nil, nil, fmt.Errorf("invalid count-only select item %q", part)
				}
				collection, err = parseCollectionSelectItem(part[openIdx+1:len(part)-1], prop.JsonName, config.MaxInClauseSize, true)
				if err != nil {
					return nil, nil, err
				}
			}
			optionPaths[prop.JsonName] = true
			if countPaths == nil {
				countPaths = make(map[string]bool)
			}
			countPaths[prop.JsonName] = hasOptions
			options.SelectCollections = append(options.SelectCollections, collection)
			selectedProps = append(selectedProps, prop.JsonName)
			continue
		}
		if openIdx < 0 {
			selectedProps = append(selectedProps, part)
			continue
		}

		if openIdx <= 0 || !strings.HasSuffix(part, ")") {
			return nil, nil, fmt.Errorf("invalid nested select item %q", part)
		}

		navPropName := strings.TrimSpace(part[:openIdx])
		if navPropName == "" {
			return nil, nil, fmt.Errorf("invalid nested select item %q", part)
		}

		if entityMetadata != nil {
			if prop := entityMetadata.FindProperty(navPropName); prop != nil && prop.IsStringCollection && caseInsensitive {
				if optionPaths[prop.JsonName] {
					if countOptions, found := countPaths[prop.JsonName]; found && !countOptions {
						return nil, nil, fmt.Errorf("combining a count-only path and nested value options for %q is not yet supported", navPropName)
					}
					return nil, nil, fmt.Errorf("select options for property %q must not appear more than once", navPropName)
				}
				optionPaths[prop.JsonName] = true
				collection, err := parseCollectionSelectItem(part[openIdx+1:len(part)-1], prop.JsonName, config.MaxInClauseSize, false)
				if err != nil {
					return nil, nil, err
				}
				options.SelectCollections = append(options.SelectCollections, collection)
				selectedProps = append(selectedProps, prop.JsonName)
				continue
			}
			if prop := entityMetadata.FindProperty(navPropName); prop != nil && prop.IsComplexType {
				complex, handled, err := parseComplexComputeSelect(part, prop, caseInsensitive)
				if err != nil {
					return nil, nil, err
				}
				if handled {
					if optionPaths[prop.JsonName] {
						return nil, nil, fmt.Errorf("select options for property %q must not appear more than once", navPropName)
					}
					optionPaths[prop.JsonName] = true
					options.SelectComplex = append(options.SelectComplex, complex)
					// Keep the full complex value through database projection and
					// read hooks. Evaluate only the authorized response value.
					selectedProps = append(selectedProps, prop.JsonName)
					continue
				}
				complexSelects, err := parseComplexSelectItem(part, prop, navPropName, prop.JsonName, optionPaths, caseInsensitive)
				if err != nil {
					return nil, nil, err
				}
				selectedProps = append(selectedProps, complexSelects...)
				continue
			}
		}

		// In 4.01 and later select options apply only to complex values
		// and primitive/complex collections, not navigation properties.
		// A navigation's inline projection belongs in $expand.
		if entityMetadata != nil && caseInsensitive {
			return nil, nil, fmt.Errorf("select options are not supported for property %q", navPropName)
		}

		expand, err := parseSingleExpandCoreWithConfig(part, entityMetadata, entityMetadata != nil, config, 0, caseInsensitive)
		if err != nil {
			return nil, nil, err
		}
		selectedProps = append(selectedProps, navPropName)
		selectedExpands = append(selectedExpands, expand)
	}

	if len(countPaths) > 0 {
		// Only inspect ordinary select items for a union when a request
		// actually contains a count path; the common flat projection
		// avoids additional metadata lookups and map allocations.
		plainSelections := make(map[string]bool)
		for _, part := range parts {
			name := strings.TrimSpace(part)
			if name == "*" {
				plainSelections["*"] = true
				continue
			}
			if strings.Contains(name, "(") {
				continue
			}
			if prop := entityMetadata.FindProperty(name); prop != nil && prop.IsStringCollection {
				plainSelections[prop.JsonName] = true
			}
		}
		for i := range options.SelectCollections {
			option := &options.SelectCollections[i]
			if option.CountOnly {
				option.IncludeValue = plainSelections[option.Property] || plainSelections["*"]
			}
		}
		// Keep the underlying property selected for the database and authorized
		// response projection. A second plain selection is a union, not a
		// second physical column or a duplicate context-list entry.
		deduped := make([]string, 0, len(selectedProps))
		seenCounts := make(map[string]bool)
		for _, name := range selectedProps {
			if prop := entityMetadata.FindProperty(name); prop != nil {
				if _, isCount := countPaths[prop.JsonName]; isCount {
					if seenCounts[prop.JsonName] {
						continue
					}
					seenCounts[prop.JsonName] = true
					name = prop.JsonName
				}
			}
			deduped = append(deduped, name)
		}
		selectedProps = deduped
	}

	for i := range options.SelectComplex {
		option := &options.SelectComplex[i]
		for _, raw := range parts {
			name := strings.TrimSpace(raw)
			if name == "*" {
				option.IncludeValue = true
				continue
			}
			if strings.Contains(name, "(") {
				continue
			}
			root, member, hasMember := strings.Cut(name, "/")
			prop := entityMetadata.FindProperty(root)
			if prop == nil || prop.JsonName != option.Property {
				continue
			}
			if !hasMember {
				option.IncludeValue = true
				continue
			}
			if memberProp := prop.FindComplexField(member); memberProp != nil && memberProp.JsonName != "-" {
				member = memberProp.JsonName
			} else if !slices.ContainsFunc(option.Expressions, func(expr ComplexSelectExpression) bool { return expr.Alias == member }) {
				return nil, nil, fmt.Errorf("unsupported complex compute selection %q", name)
			}
			if len(option.Select) > 0 && !slices.Contains(option.Select, member) {
				option.Select = append(option.Select, member)
			}
		}
		// The root complex value is already retained. Other member paths
		// describe output, including computed aliases that do not exist
		// as physical columns on the declared model.
		seenRoot := false
		selectedProps = slices.DeleteFunc(selectedProps, func(name string) bool {
			root, _, hasMember := strings.Cut(name, "/")
			prop := entityMetadata.FindProperty(root)
			if prop == nil || prop.JsonName != option.Property {
				return false
			}
			if hasMember || seenRoot {
				return true
			}
			seenRoot = true
			return false
		})
	}
	selectedProps, err = resolveSelectKeys(selectedProps, entityMetadata)
	if err != nil {
		return nil, nil, err
	}
	return selectedProps, selectedExpands, nil
}

// resolveSelectKeys replaces the OData 4.02 select item with the declared
// key properties so projection and context URLs use the same property names.
func resolveSelectKeys(selected []string, entityMetadata *metadata.EntityMetadata) ([]string, error) {
	if !slices.Contains(selected, "$key") {
		return selected, nil
	}
	if entityMetadata == nil || len(entityMetadata.KeyProperties) == 0 {
		return nil, fmt.Errorf("$key requires an entity type with declared keys")
	}
	resolved := make([]string, 0, len(selected)+len(entityMetadata.KeyProperties)-1)
	for _, prop := range selected {
		if prop == "$key" {
			for _, key := range entityMetadata.KeyProperties {
				if !slices.Contains(resolved, key.JsonName) {
					resolved = append(resolved, key.JsonName)
				}
			}
		} else if !slices.Contains(resolved, prop) {
			resolved = append(resolved, prop)
		}
	}
	return resolved, nil
}

func parseComplexSelectItem(part string, complexProp *metadata.PropertyMetadata, pathPrefix, canonicalPath string, optionPaths map[string]bool, caseInsensitive bool) ([]string, error) {
	openIdx := strings.IndexByte(part, '(')
	if openIdx <= 0 || !strings.HasSuffix(part, ")") {
		return nil, fmt.Errorf("invalid nested select item %q", part)
	}

	if optionPaths[canonicalPath] {
		return nil, fmt.Errorf("select options for property %q must not appear more than once", pathPrefix)
	}
	optionPaths[canonicalPath] = true
	nestedOptions := part[openIdx+1 : len(part)-1]
	optionParts, err := splitExpandOptionsParts(nestedOptions)
	if err != nil {
		return nil, err
	}

	var selectedProps []string
	sawSelect := false
	for _, option := range optionParts {
		option = strings.TrimSpace(option)
		if option == "" {
			continue
		}

		eqIdx := strings.Index(option, "=")
		if eqIdx <= 0 {
			return nil, fmt.Errorf("invalid nested select item %q", part)
		}

		key := strings.TrimSpace(option[:eqIdx])
		value := strings.TrimSpace(option[eqIdx+1:])
		if caseInsensitive {
			key = normalizeQueryOptionKey(key)
		}
		if key != "$select" {
			return nil, fmt.Errorf("unsupported nested query option %q for complex property '%s'", key, pathPrefix)
		}
		if sawSelect {
			return nil, fmt.Errorf("nested $select must not appear more than once for property %q", pathPrefix)
		}
		sawSelect = true

		selectParts := parseSelect(value)
		if len(selectParts) == 0 {
			return nil, fmt.Errorf("nested $select for property %q must not be empty", pathPrefix)
		}
		nestedSelects, err := expandComplexSelectPaths(selectParts, complexProp, pathPrefix, canonicalPath, optionPaths, caseInsensitive)
		if err != nil {
			return nil, err
		}
		selectedProps = append(selectedProps, nestedSelects...)
	}

	if !sawSelect {
		return nil, fmt.Errorf("complex property '%s' is missing nested $select", pathPrefix)
	}

	return selectedProps, nil
}

func expandComplexSelectPaths(selectParts []string, complexProp *metadata.PropertyMetadata, pathPrefix, canonicalPath string, optionPaths map[string]bool, caseInsensitive bool) ([]string, error) {
	selectedProps := make([]string, 0, len(selectParts))
	wildcard := false

	for _, part := range selectParts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		if part == "*" {
			wildcard = true
			continue
		}

		if !strings.Contains(part, "(") {
			nestedProp := complexProp.FindComplexField(part)
			if nestedProp == nil {
				return nil, fmt.Errorf("property '%s/%s' does not exist in entity type", pathPrefix, part)
			}
			selectedProps = append(selectedProps, pathPrefix+"/"+part)
			continue
		}

		openIdx := strings.IndexByte(part, '(')
		if openIdx <= 0 || !strings.HasSuffix(part, ")") {
			return nil, fmt.Errorf("invalid nested select item %q", part)
		}

		nestedName := strings.TrimSpace(part[:openIdx])
		nestedProp := complexProp.FindComplexField(nestedName)
		if nestedProp == nil {
			return nil, fmt.Errorf("property '%s/%s' does not exist in entity type", pathPrefix, nestedName)
		}
		if !nestedProp.IsComplexType {
			return nil, fmt.Errorf("property '%s/%s' is not a complex type", pathPrefix, nestedName)
		}

		nestedSelects, err := parseComplexSelectItem(part, nestedProp, pathPrefix+"/"+nestedName, canonicalPath+"/"+nestedProp.JsonName, optionPaths, caseInsensitive)
		if err != nil {
			return nil, err
		}
		selectedProps = append(selectedProps, nestedSelects...)
	}

	if wildcard {
		return []string{pathPrefix}, nil
	}
	return selectedProps, nil
}

func mergeExpandOptions(existing []ExpandOption, additions []ExpandOption) []ExpandOption {
	for _, addition := range additions {
		merged := false
		for i := range existing {
			if existing[i].NavigationProperty != addition.NavigationProperty {
				continue
			}
			if len(addition.Select) > 0 {
				existing[i].Select = mergeStrings(existing[i].Select, addition.Select)
			}
			if len(addition.Expand) > 0 {
				existing[i].Expand = mergeExpandOptions(existing[i].Expand, addition.Expand)
			}
			if addition.Filter != nil {
				existing[i].Filter = addition.Filter
			}
			if len(addition.OrderBy) > 0 {
				existing[i].OrderBy = addition.OrderBy
			}
			if addition.Top != nil {
				existing[i].Top = addition.Top
			}
			if addition.Skip != nil {
				existing[i].Skip = addition.Skip
			}
			if addition.Compute != nil {
				existing[i].Compute = addition.Compute
			}
			if addition.Count {
				existing[i].Count = true
			}
			if addition.Levels != nil {
				existing[i].Levels = addition.Levels
			}
			merged = true
			break
		}
		if !merged {
			existing = append(existing, addition)
		}
	}
	return existing
}

func mergeStrings(existing []string, additions []string) []string {
	seen := make(map[string]bool, len(existing)+len(additions))
	result := make([]string, 0, len(existing)+len(additions))
	for _, value := range existing {
		if seen[value] {
			continue
		}
		seen[value] = true
		result = append(result, value)
	}
	for _, value := range additions {
		if seen[value] {
			continue
		}
		seen[value] = true
		result = append(result, value)
	}
	return result
}

// extractComputeAliasesFromString extracts aliases from a $compute string
func extractComputeAliasesFromString(computeStr string) map[string]bool {
	aliases := make(map[string]bool)

	// Split by comma and extract aliases
	expressions := splitComputeExpressions(computeStr)
	for _, expr := range expressions {
		// Each expression has format: "expression as alias"
		asIdx := strings.Index(expr, " as ")
		if asIdx != -1 {
			alias := strings.TrimSpace(expr[asIdx+4:])
			aliases[alias] = true
		}
	}

	return aliases
}

// extractAllComputedAliases extracts all computed property aliases from $compute and $apply query parameters
func extractAllComputedAliases(queryParams url.Values) map[string]bool {
	computedAliases := make(map[string]bool)

	// Check for standalone $compute parameter
	if computeStr := queryParams.Get("$compute"); computeStr != "" {
		aliases := extractComputeAliasesFromString(computeStr)
		for alias := range aliases {
			computedAliases[alias] = true
		}
	}

	// Check for compute within $apply
	if applyStr := queryParams.Get("$apply"); applyStr != "" {
		aliases := extractComputedAliases(applyStr)
		for alias := range aliases {
			computedAliases[alias] = true
		}
	}

	return computedAliases
}

// extractComputedAliases extracts aliases from $compute and aggregate expressions in $apply
func extractComputedAliases(applyStr string) map[string]bool {
	aliases := make(map[string]bool)

	// Extract from compute(...) transformations
	// Format: compute(expression as alias, ...)
	extractAliasesFromString(applyStr, "compute(", aliases)

	// Extract from aggregate(...) transformations
	// Format: aggregate(prop with sum as alias, ...)
	extractAliasesFromAggregate(applyStr, aliases)

	// groupby creates a virtual $count property
	if strings.Contains(applyStr, "groupby(") {
		aliases["$count"] = true
	}

	return aliases
}

// extractAliasesFromString extracts aliases from a specific transformation type in the apply string
func extractAliasesFromString(applyStr, transformPrefix string, aliases map[string]bool) {
	start := strings.Index(applyStr, transformPrefix)
	if start == -1 {
		return
	}

	// Find the matching closing parenthesis
	depth := 0
	contentStart := start + len(transformPrefix)
	for i := contentStart; i < len(applyStr); i++ {
		if applyStr[i] == '(' {
			depth++
		} else if applyStr[i] == ')' {
			if depth == 0 {
				// Extract the content
				content := applyStr[contentStart:i]
				// Split by comma and extract aliases
				expressions := splitComputeExpressions(content)
				for _, expr := range expressions {
					// Each expression has format: "expression as alias"
					asIdx := strings.Index(expr, " as ")
					if asIdx != -1 {
						alias := strings.TrimSpace(expr[asIdx+4:])
						aliases[alias] = true
					}
				}
				break
			}
			depth--
		}
	}
}

// extractAliasesFromAggregate extracts aliases from aggregate transformations
func extractAliasesFromAggregate(applyStr string, aliases map[string]bool) {
	// Look for aggregate(...) in the apply string
	// Can appear standalone or within groupby
	// Format: aggregate(prop with method as alias, ...)

	idx := 0
	for {
		aggregateStart := strings.Index(applyStr[idx:], "aggregate(")
		if aggregateStart == -1 {
			break
		}

		aggregateStart += idx
		depth := 0
		start := aggregateStart + 10 // Skip "aggregate("
		for i := start; i < len(applyStr); i++ {
			if applyStr[i] == '(' {
				depth++
			} else if applyStr[i] == ')' {
				if depth == 0 {
					// Extract the content between aggregate( and )
					content := applyStr[start:i]
					// Split by comma and extract aliases
					// Format: "prop with sum as Total" or "$count as Count"
					expressions := splitComputeExpressions(content)
					for _, expr := range expressions {
						// Each expression has format: "prop with method as alias" or "$count as alias"
						asIdx := strings.Index(expr, " as ")
						if asIdx != -1 {
							alias := strings.TrimSpace(expr[asIdx+4:])
							aliases[alias] = true
						}
					}
					idx = i + 1
					break
				}
				depth--
			}
		}

		if idx >= len(applyStr) {
			break
		}
	}
}

// parseExpandOption parses the $expand query parameter
func parseExpandOption(queryParams url.Values, entityMetadata *metadata.EntityMetadata, options *QueryOptions, config *ParserConfig, caseInsensitive bool) error {
	if expandStr := queryParams.Get("$expand"); expandStr != "" {
		expand, err := parseExpandWithConfig(expandStr, entityMetadata, config, 0, caseInsensitive)
		if err != nil {
			return fmt.Errorf("invalid $expand: %w", err)
		}
		expand, err = applyExpandLevels(expand, entityMetadata, config)
		if err != nil {
			return fmt.Errorf("invalid $expand: %w", err)
		}
		options.Expand = expand
	}
	return nil
}

// parseOrderByOption parses the $orderby query parameter
func parseOrderByOption(queryParams url.Values, entityMetadata *metadata.EntityMetadata, options *QueryOptions, computedAliases map[string]bool) error {
	if orderByStr := queryParams.Get("$orderby"); orderByStr != "" {
		orderBy, err := parseOrderBy(orderByStr, entityMetadata, computedAliases)
		if err != nil {
			return fmt.Errorf("invalid $orderby: %w", err)
		}
		options.OrderBy = orderBy
	}
	return nil
}

// parseTopOption parses the $top query parameter
func parseTopOption(queryParams url.Values, options *QueryOptions) error {
	if queryParams.Has("$top") {
		topStr := queryParams.Get("$top")
		top, err := parseNonNegativeInt(topStr, "$top")
		if err != nil {
			return err
		}
		options.Top = &top
	}
	return nil
}

// parseSkipOption parses the $skip query parameter
func parseSkipOption(queryParams url.Values, options *QueryOptions) error {
	if queryParams.Has("$skip") {
		skipStr := queryParams.Get("$skip")
		skip, err := parseNonNegativeInt(skipStr, "$skip")
		if err != nil {
			return err
		}
		options.Skip = &skip
	}
	return nil
}

// parseSkipTokenOption parses the $skiptoken query parameter
func parseSkipTokenOption(queryParams url.Values, options *QueryOptions) error {
	if skipTokenStr := queryParams.Get("$skiptoken"); skipTokenStr != "" {
		// $skiptoken and $skip are mutually exclusive according to OData spec
		if options.Skip != nil {
			return errSkipTokenAndSkipTogether
		}
		options.SkipToken = &skipTokenStr
	}
	return nil
}

// parseDeltaTokenOption parses the $deltatoken query parameter
func parseDeltaTokenOption(queryParams url.Values, options *QueryOptions) {
	if deltaToken := queryParams.Get("$deltatoken"); deltaToken != "" {
		options.DeltaToken = &deltaToken
	}
}

// parseCountOption parses the $count query parameter
func parseCountOption(queryParams url.Values, options *QueryOptions) error {
	if queryParams.Has("$count") {
		countStr := queryParams.Get("$count")
		countLower := strings.ToLower(countStr)
		if countLower == "true" {
			options.Count = true
		} else if countLower != "false" {
			return errInvalidCount
		}
	}
	return nil
}

// parseSearchOption parses the $search query parameter
func parseSearchOption(queryParams url.Values, options *QueryOptions) error {
	if searchStr := queryParams.Get("$search"); searchStr != "" {
		searchStr = strings.TrimSpace(searchStr)
		if searchStr == "" {
			return errInvalidSearch
		}
		options.Search = searchStr
	}
	return nil
}

// parseComputeOption parses the $compute query parameter
func parseComputeOption(queryParams url.Values, entityMetadata *metadata.EntityMetadata, options *QueryOptions, config *ParserConfig) error {
	if computeStr := queryParams.Get("$compute"); computeStr != "" {
		maxInClauseSize := 0
		if config != nil {
			maxInClauseSize = config.MaxInClauseSize
		}

		// Parse the compute transformation using the existing parseCompute function from apply_parser.go
		// We need to wrap it in compute(...) format
		computeTransformation, err := parseCompute("compute("+computeStr+")", entityMetadata, maxInClauseSize)
		if err != nil {
			return fmt.Errorf("invalid $compute: %w", err)
		}

		if computeTransformation == nil || computeTransformation.Compute == nil {
			return errInvalidComputeFailedToParse
		}

		options.Compute = computeTransformation.Compute
	}
	return nil
}

// parseIndexOption parses the $index query parameter
func parseIndexOption(queryParams url.Values, options *QueryOptions) error {
	// $index is a boolean flag - it doesn't accept a value
	// Check if the parameter exists (even with empty value)
	if _, exists := queryParams["$index"]; exists {
		// If it has a non-empty value, reject it
		if val := queryParams.Get("$index"); val != "" {
			return errInvalidIndex
		}
		options.Index = true
	}
	return nil
}

// parseSchemaVersionOption parses the $schemaversion query parameter
func parseSchemaVersionOption(queryParams url.Values, options *QueryOptions) error {
	// Check if the parameter exists
	if _, exists := queryParams["$schemaversion"]; exists {
		schemaVersion := queryParams.Get("$schemaversion")
		schemaVersion = strings.TrimSpace(schemaVersion)
		if schemaVersion == "" {
			return errInvalidSchemaVersion
		}
		options.SchemaVersion = &schemaVersion
	}
	return nil
}

// parseNonNegativeInt parses a string as a non-negative integer
func parseNonNegativeInt(str, paramName string) (int, error) {
	if str == "" || strings.IndexFunc(str, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		return 0, fmt.Errorf("invalid %s: must be a non-negative integer", paramName)
	}
	value, err := strconv.Atoi(str)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: must be a non-negative integer", paramName)
	}
	return value, nil
}

// parsePositiveInt parses a string as a strictly positive integer.
func parsePositiveInt(str, paramName string) (int, error) {
	var value int
	if _, err := fmt.Sscanf(str, "%d", &value); err != nil {
		return 0, fmt.Errorf("invalid %s: must be a positive integer", paramName)
	}
	if value <= 0 {
		return 0, fmt.Errorf("invalid %s: must be a positive integer", paramName)
	}
	return value, nil
}

// mergeNavigationSelects processes $select with navigation paths and merges them into expand options
// For example: $select=Product/Name with $expand=Product should result in Product being expanded with $select=Name
func mergeNavigationSelects(options *QueryOptions, entityMetadata *metadata.EntityMetadata) {
	if len(options.Select) == 0 {
		return
	}

	// Track navigation property selections
	navSelects := make(map[string][]string) // nav prop name -> list of sub-properties

	// Process select properties to extract navigation paths
	for _, propName := range options.Select {
		propName = strings.TrimSpace(propName)
		if strings.Contains(propName, "/") {
			// Handle navigation path (e.g., "Product/Name")
			parts := strings.SplitN(propName, "/", 2)
			navProp := strings.TrimSpace(parts[0])
			if entityMetadata != nil && entityMetadata.FindNavigationProperty(navProp) == nil {
				continue
			}
			subProp := strings.TrimSpace(parts[1])
			if navSelects[navProp] == nil {
				navSelects[navProp] = []string{}
			}
			navSelects[navProp] = append(navSelects[navProp], subProp)
		}
	}

	// If there are navigation selects or plain navigation properties, update or add expand options
	if len(navSelects) > 0 {
		// Build a map of existing expand options
		expandMap := make(map[string]*ExpandOption)
		for i := range options.Expand {
			expandMap[options.Expand[i].NavigationProperty] = &options.Expand[i]
		}

		// For each navigation property in select with paths, update or create expand option
		for navProp, subProps := range navSelects {
			if expandOpt, exists := expandMap[navProp]; exists {
				// Merge with existing expand: combine select properties
				if expandOpt.Select == nil {
					expandOpt.Select = subProps
				} else {
					// Merge the lists, avoiding duplicates
					selectMap := make(map[string]bool)
					for _, s := range expandOpt.Select {
						selectMap[s] = true
					}
					for _, s := range subProps {
						if !selectMap[s] {
							expandOpt.Select = append(expandOpt.Select, s)
						}
					}
				}
			} else {
				// Create a new expand option with nested select
				newExpand := ExpandOption{
					NavigationProperty: navProp,
					Select:             subProps,
				}
				options.Expand = append(options.Expand, newExpand)
			}
		}

	}
}

// extractParameterAliases extracts parameter alias definitions from query parameters
// Parameter aliases are query parameters that start with @ (e.g., @p=10, @name='test')
// Returns a map of alias name (without @) to its value
func extractParameterAliases(queryParams url.Values) (map[string]string, error) {
	aliases := make(map[string]string)

	for key, values := range queryParams {
		if strings.HasPrefix(key, "@") {
			if len(key) == 1 {
				return nil, errEmptyAliasName
			}
			aliasName := key[1:] // Remove the @ prefix

			// OData spec: parameter aliases must have exactly one value
			if len(values) == 0 {
				return nil, fmt.Errorf("parameter alias @%s has no value", aliasName)
			}
			if len(values) > 1 {
				return nil, fmt.Errorf("parameter alias @%s has multiple values", aliasName)
			}

			aliases[aliasName] = values[0]
		}
	}

	return aliases, nil
}

// resolveParameterAliases resolves parameter alias references in query parameter values
// Returns a new url.Values with aliases resolved and alias definitions removed
func resolveParameterAliases(queryParams url.Values, aliases map[string]string) (url.Values, error) {
	if len(aliases) == 0 {
		return queryParams, nil
	}

	resolvedParams := make(url.Values)

	for key, values := range queryParams {
		// Skip parameter alias definitions themselves
		if strings.HasPrefix(key, "@") {
			continue
		}

		// Resolve aliases in each value
		resolvedValues := make([]string, len(values))
		for i, value := range values {
			resolvedValue, err := resolveAliasesInString(value, aliases)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve aliases in %s: %w", key, err)
			}
			resolvedValues[i] = resolvedValue
		}

		resolvedParams[key] = resolvedValues
	}

	return resolvedParams, nil
}

// resolveAliasesInString resolves all parameter alias references in a string
// Parameter alias references are @aliasName tokens in the string
func resolveAliasesInString(s string, aliases map[string]string) (string, error) {
	if !strings.Contains(s, "@") {
		return s, nil
	}

	var result strings.Builder
	i := 0
	inSingleQuote := false
	inDoubleQuote := false
	for i < len(s) {
		switch s[i] {
		case '\'':
			if !inDoubleQuote {
				if inSingleQuote {
					if i+1 < len(s) && s[i+1] == '\'' {
						result.WriteByte(s[i])
						result.WriteByte(s[i+1])
						i += 2
						continue
					}
					inSingleQuote = false
				} else {
					inSingleQuote = true
				}
			}
			result.WriteByte(s[i])
			i++
		case '"':
			if !inSingleQuote {
				if inDoubleQuote {
					if i+1 < len(s) && s[i+1] == '"' {
						result.WriteByte(s[i])
						result.WriteByte(s[i+1])
						i += 2
						continue
					}
					inDoubleQuote = false
				} else {
					inDoubleQuote = true
				}
			}
			result.WriteByte(s[i])
			i++
		case '@':
			if inSingleQuote || inDoubleQuote {
				result.WriteByte(s[i])
				i++
				continue
			}
			// Found a potential parameter alias reference
			// Extract the alias name (alphanumeric characters)
			j := i + 1
			for j < len(s) && (isAlphaNumeric(rune(s[j])) || s[j] == '_') {
				j++
			}

			if j == i+1 {
				// @ not followed by a valid identifier
				return "", fmt.Errorf("invalid parameter alias reference at position %d", i)
			}

			// A qualified instance annotation starts with the same @
			// character, but its namespace/member separator is not an alias.
			if j < len(s) && s[j] == '.' {
				result.WriteString(s[i:j])
				i = j
				continue
			}

			aliasName := s[i+1 : j]
			aliasValue, ok := aliases[aliasName]
			if !ok {
				return "", fmt.Errorf("undefined parameter alias: @%s", aliasName)
			}

			result.WriteString(aliasValue)
			i = j
		default:
			result.WriteByte(s[i])
			i++
		}
	}

	return result.String(), nil
}

// isAlphaNumeric checks if a rune is alphanumeric
func isAlphaNumeric(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

// HierarchyTransformation describes a validated single-parent hierarchy.
type HierarchyTransformation struct {
	Nodes, Qualifier, Property, NodeProperty, ParentProperty string
	Start                                                    []ApplyTransformation
	Distance                                                 int
	KeepStart, PostOrder                                     bool
	OrderBy                                                  []OrderByItem
}

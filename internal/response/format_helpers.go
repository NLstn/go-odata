package response

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
	oquery "github.com/nlstn/go-odata/internal/query"
	"github.com/nlstn/go-odata/internal/version"
)

// Valid OData metadata levels per OData v4 specification
const (
	MetadataMinimal = "minimal"
	MetadataFull    = "full"
	MetadataNone    = "none"
)

// BuildEntityID constructs the entity ID path from entity set name and key values
// For single key: "Products(1)"
// For composite key: "ProductDescriptions(ProductID=1,LanguageKey='EN')"
func BuildEntityID(entitySetName string, keyValues map[string]interface{}) string {
	if len(keyValues) == 1 {
		for _, v := range keyValues {
			return fmt.Sprintf("%s(%s)", entitySetName, formatKeyValueLiteral(v))
		}
	}

	keys := make([]string, 0, len(keyValues))
	for k := range keyValues {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	keyParts := make([]string, len(keys))
	for i, k := range keys {
		keyParts[i] = fmt.Sprintf("%s=%s", k, formatKeyValueLiteral(keyValues[k]))
	}

	return fmt.Sprintf("%s(%s)", entitySetName, strings.Join(keyParts, ","))
}

// BuildEntityIDFromEntity constructs an entity ID using the key declaration order.
// It returns an empty string when any key value cannot be read from the entity.
func BuildEntityIDFromEntity(entitySetName string, entity interface{}, keyProperties []metadata.PropertyMetadata) string {
	keyParts := make([]string, 0, len(keyProperties))
	for _, keyProp := range keyProperties {
		value, ok := metadata.ReadPropertyValue(entity, keyProp)
		if !ok {
			return ""
		}

		if len(keyProperties) == 1 {
			return fmt.Sprintf("%s(%s)", entitySetName, formatPropertyKeyLiteral(value, keyProp))
		}
		keyParts = append(keyParts, fmt.Sprintf("%s=%s", keyProp.JsonName, formatPropertyKeyLiteral(value, keyProp)))
	}

	return fmt.Sprintf("%s(%s)", entitySetName, strings.Join(keyParts, ","))
}

func formatPropertyKeyLiteral(value interface{}, property metadata.PropertyMetadata) string {
	primitiveType, ok := property.EffectivePrimitiveType()
	if !ok || primitiveType == metadata.PrimitiveTypeString {
		return formatKeyValueLiteral(value)
	}
	if primitiveType == metadata.PrimitiveTypeDuration {
		return fmt.Sprintf("duration'%v'", value)
	}
	return fmt.Sprintf("%v", value)
}

func formatKeyValueLiteral(value interface{}) string {
	switch v := value.(type) {
	case string:
		escaped := strings.ReplaceAll(v, "'", "''")
		return fmt.Sprintf("'%s'", escaped)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// ExtractEntityKeys extracts key values from an entity using metadata
func ExtractEntityKeys(entity interface{}, keyProperties []metadata.PropertyMetadata) map[string]interface{} {
	keyValues := make(map[string]interface{})

	for _, keyProp := range keyProperties {
		if value, ok := metadata.ReadPropertyValue(entity, keyProp); ok {
			keyValues[keyProp.JsonName] = value
		}
	}

	return keyValues
}

// isValidMetadataLevel checks if the given value is a valid OData metadata level
func isValidMetadataLevel(value string) bool {
	return value == MetadataMinimal || value == MetadataFull || value == MetadataNone
}

// validateMetadataValue returns an error if the value is not a valid metadata level
func validateMetadataValue(value string) error {
	if !isValidMetadataLevel(value) {
		return fmt.Errorf("invalid odata.metadata value: %s (valid values are: minimal, full, none)", value)
	}
	return nil
}

// ValidateODataMetadata checks if the odata.metadata parameter in the request is valid.
// Returns an error if an invalid metadata value is specified.
// Valid values are: "minimal", "full", "none"
func ValidateODataMetadata(r *http.Request) error {
	return getNegotiation(r).metadataErr
}

// validateMetadataFrom validates the odata.metadata parameter using the already
// parsed $format value and Accept header.
func validateMetadataFrom(format, accept string) error {
	if format != "" {
		if err := validateMetadataInFormat(format); err != nil {
			return err
		}
	}

	if accept != "" {
		if err := validateMetadataInAccept(accept); err != nil {
			return err
		}
	}

	return nil
}

// GetODataMetadataLevel extracts the odata.metadata parameter value from the request
// Returns "minimal" (default), "full", or "none" based on Accept header or $format parameter
func GetODataMetadataLevel(r *http.Request) string {
	return getNegotiation(r).metadataLevel
}

// metadataLevelFrom resolves the metadata level from the already parsed $format
// value and Accept header.
func metadataLevelFrom(format, accept string) string {
	if format != "" {
		return extractMetadataFromFormat(format)
	}

	if accept != "" {
		return extractMetadataFromAccept(accept)
	}

	return MetadataMinimal
}

// GetIEEE754Compatible extracts IEEE754Compatible format parameter value from
// $format or Accept. Returns false when unspecified.
func GetIEEE754Compatible(r *http.Request) bool {
	return getNegotiation(r).ieee754
}

// ieee754From resolves IEEE754Compatible from the already parsed $format value
// and Accept header.
func ieee754From(format, accept string) bool {
	if format != "" {
		if value, ok := extractIEEE754FromMediaType(format); ok {
			return value
		}
	}

	if accept != "" {
		parts := strings.Split(accept, ",")
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}

			subparts := strings.Split(part, ";")
			mimeType := strings.TrimSpace(subparts[0])
			if mimeType != "application/json" && mimeType != "*/*" && mimeType != "application/*" {
				continue
			}

			if value, ok := extractIEEE754FromParts(subparts[1:]); ok {
				return value
			}
		}
	}

	return false
}

// BuildJSONContentType builds the OData JSON Content-Type value from request format negotiation.
func BuildJSONContentType(r *http.Request) string {
	n := getNegotiation(r)
	contentType := fmt.Sprintf("application/json;odata.metadata=%s", n.metadataLevel)
	if n.ieee754 {
		contentType += ";IEEE754Compatible=true"
	}
	if n.charsetRequested {
		contentType += ";charset=utf-8"
	}
	return contentType
}

func metadataParameter(part string) (string, bool) {
	name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
	if !ok {
		return "", false
	}
	name = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(name)), "odata.")
	if name != "metadata" {
		return "", false
	}
	return strings.Trim(strings.TrimSpace(value), `"`), true
}

func validateMetadataInFormat(format string) error {
	parts := strings.Split(format, ";")
	for _, part := range parts {
		if value, ok := metadataParameter(part); ok {
			if err := validateMetadataValue(value); err != nil {
				return err
			}
		}
	}
	return nil
}

func extractMetadataFromFormat(format string) string {
	parts := strings.Split(format, ";")
	for _, part := range parts {
		if value, ok := metadataParameter(part); ok {
			if isValidMetadataLevel(value) {
				return value
			}
		}
	}

	return MetadataMinimal
}

func validateMetadataInAccept(accept string) error {
	parts := strings.Split(accept, ",")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		subparts := strings.Split(part, ";")
		mimeType := strings.TrimSpace(subparts[0])

		if mimeType == "application/json" || mimeType == "*/*" || mimeType == "application/*" {
			for _, param := range subparts[1:] {
				if value, ok := metadataParameter(param); ok {
					if err := validateMetadataValue(value); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func extractMetadataFromAccept(accept string) string {
	parts := strings.Split(accept, ",")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		subparts := strings.Split(part, ";")
		mimeType := strings.TrimSpace(subparts[0])

		if mimeType == "application/json" || mimeType == "*/*" || mimeType == "application/*" {
			for _, param := range subparts[1:] {
				if value, ok := metadataParameter(param); ok {
					if isValidMetadataLevel(value) {
						return value
					}
				}
			}
		}
	}

	return MetadataMinimal
}

func extractIEEE754FromMediaType(mediaType string) (bool, bool) {
	parts := strings.Split(mediaType, ";")
	return extractIEEE754FromParts(parts[1:])
}

func extractIEEE754FromParts(parts []string) (bool, bool) {
	for _, param := range parts {
		param = strings.TrimSpace(param)
		if param == "" {
			continue
		}

		segments := strings.SplitN(param, "=", 2)
		if len(segments) != 2 {
			continue
		}

		key := strings.TrimSpace(segments[0])
		value := strings.TrimSpace(segments[1])
		if !strings.EqualFold(key, "IEEE754Compatible") {
			continue
		}

		if strings.EqualFold(value, "true") {
			return true, true
		}
		if strings.EqualFold(value, "false") {
			return false, true
		}
	}

	return false, false
}

// responseFormat identifies the supported response representations.
type responseFormat int

const (
	responseFormatNone responseFormat = iota
	responseFormatJSON
	responseFormatAtom
)

// preferredResponseFormat selects the supported representation with the highest
// effective quality. RFC 9110 §12.5.1 gives the most specific matching range
// precedence for each representation, including an explicit quality of zero.
func preferredResponseFormat(accept string) responseFormat {
	format, _ := preferredResponseFormatAndCharset(accept)
	return format
}

func preferredResponseFormatAndCharset(accept string) (responseFormat, bool) {
	type match struct {
		quality     float64
		specificity int
		order       int
		charset     bool
	}
	jsonMatch := match{specificity: -1}
	atomMatch := match{specificity: -1}
	prefer := func(candidate, current match) bool {
		if candidate.specificity != current.specificity {
			return candidate.specificity > current.specificity
		}
		return candidate.quality > current.quality
	}

	for order, part := range strings.Split(accept, ",") {
		parts := strings.Split(part, ";")
		mediaType := strings.ToLower(strings.TrimSpace(parts[0]))
		var specificity int
		var matchesJSON, matchesAtom bool
		switch mediaType {
		case "application/json":
			matchesJSON, specificity = true, 2
		case "application/atom+xml":
			matchesAtom, specificity = true, 2
		case "application/*":
			matchesJSON, matchesAtom, specificity = true, true, 1
		case "*/*":
			matchesJSON, matchesAtom = true, true
		default:
			continue
		}
		matchesJSON = matchesJSON && supportedFormatParameters(parts[1:], true)
		matchesAtom = matchesAtom && supportedFormatParameters(parts[1:], false)
		if !matchesJSON && !matchesAtom {
			continue
		}

		candidate := match{quality: 1, specificity: specificity, order: order}
		for _, parameter := range parts[1:] {
			name, value, ok := strings.Cut(strings.TrimSpace(parameter), "=")
			if ok && strings.EqualFold(strings.TrimSpace(name), "charset") {
				candidate.charset = true
			}
			if ok && strings.EqualFold(strings.TrimSpace(name), "q") {
				q, err := strconv.ParseFloat(strings.Trim(strings.TrimSpace(value), "\""), 64)
				if err != nil || !(q >= 0 && q <= 1) {
					q = 0
				}
				candidate.quality = q
			}
		}
		if matchesJSON && prefer(candidate, jsonMatch) {
			jsonMatch = candidate
		}
		if matchesAtom && prefer(candidate, atomMatch) {
			atomMatch = candidate
		}
	}

	if atomMatch.quality > 0 && (atomMatch.quality > jsonMatch.quality ||
		atomMatch.quality == jsonMatch.quality && (atomMatch.specificity > jsonMatch.specificity ||
			atomMatch.specificity == jsonMatch.specificity && atomMatch.order < jsonMatch.order)) {
		return responseFormatAtom, atomMatch.charset
	}
	if jsonMatch.quality > 0 {
		return responseFormatJSON, jsonMatch.charset
	}
	return responseFormatNone, false
}

// IsAcceptableFormat checks if the requested format via Accept header or $format is supported
// Returns true if the format is acceptable (JSON, Atom/XML, or wildcard), false otherwise
func IsAcceptableFormat(r *http.Request) bool {
	return getNegotiation(r).acceptable
}

// isAcceptableFrom resolves format acceptability from the already parsed $format
// value and Accept header.
func isAcceptableFrom(format, accept string) bool {
	if format != "" {
		parts := strings.Split(format, ";")
		baseFormat := strings.TrimSpace(parts[0])
		if !supportedFormatParameters(parts[1:], baseFormat == "application/json") ||
			(baseFormat == "json" || baseFormat == "atom") && len(parts) > 1 {
			return false
		}
		return baseFormat == "json" || baseFormat == "application/json" ||
			baseFormat == "atom" || baseFormat == "application/atom+xml"
	}
	if accept == "" {
		return true
	}
	return preferredResponseFormat(accept) != responseFormatNone
}

func supportedFormatParameters(parameters []string, jsonFormat bool) bool {
	for _, parameter := range parameters {
		name, value, ok := strings.Cut(strings.TrimSpace(parameter), "=")
		if !ok {
			return false
		}
		name = strings.ToLower(strings.TrimSpace(name))
		value = strings.Trim(strings.TrimSpace(value), `"`)
		switch name {
		case "q":
			continue
		case "charset":
			if !strings.EqualFold(value, "utf-8") {
				return false
			}
		case "metadata", "odata.metadata":
			if !jsonFormat || !isValidMetadataLevel(strings.ToLower(value)) {
				return false
			}
		case "ieee754compatible", "exponentialdecimals", "streaming", "odata.streaming":
			if !jsonFormat || (!strings.EqualFold(value, "true") && !strings.EqualFold(value, "false")) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// BuildBaseURL builds the base URL for the service (exported for use in handlers)
func BuildBaseURL(r *http.Request) string {
	return buildBaseURL(r)
}

func buildBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}

	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = proto
	}

	host := r.Host
	if host == "" {
		host = "localhost:8080"
	}

	pathPrefix := getBasePath(r)

	// Use strings.Builder to avoid string concatenation allocations
	var b strings.Builder
	b.Grow(len(scheme) + 3 + len(host) + len(pathPrefix)) // "://" is 3 chars
	b.WriteString(scheme)
	b.WriteString("://")
	b.WriteString(host)
	b.WriteString(pathPrefix)
	return b.String()
}

// BuildNextLink builds the next link URL for pagination using $skip
func BuildNextLink(r *http.Request, skipValue int) string {
	baseURL := buildBaseURL(r)

	nextURL := *r.URL
	q := oquery.NormalizeQueryParams(nextURL.Query())
	q.Del("$skiptoken")
	q.Set("$skip", fmt.Sprintf("%d", skipValue))
	nextURL.RawQuery = q.Encode()

	return baseURL + nextURL.Path + "?" + nextURL.RawQuery
}

// BuildNextLinkWithSkipToken builds the next link URL for server-driven pagination using $skiptoken
func BuildNextLinkWithSkipToken(r *http.Request, skipToken string) string {
	baseURL := buildBaseURL(r)

	nextURL := *r.URL
	q := oquery.NormalizeQueryParams(nextURL.Query())
	q.Del("$skip")
	q.Del("$skiptoken")
	q.Set("$skiptoken", skipToken)
	nextURL.RawQuery = q.Encode()

	return baseURL + nextURL.Path + "?" + nextURL.RawQuery
}

// BuildDeltaLink builds a delta link URL using the supplied delta token.
func BuildDeltaLink(r *http.Request, deltaToken string) string {
	baseURL := buildBaseURL(r)

	deltaURL := *r.URL
	query := deltaURL.Query()
	query.Set("$deltatoken", deltaToken)
	deltaURL.RawQuery = query.Encode()

	if deltaURL.RawQuery != "" {
		return baseURL + deltaURL.Path + "?" + deltaURL.RawQuery
	}

	return baseURL + deltaURL.Path
}

// buildContextURLWithSelect builds an OData context URL with optional select properties.
// When selectedProps is non-empty, the context URL includes the property list in parentheses:
//
//	#EntitySet(prop1,prop2)
//
// When empty, returns the plain collection context URL:
//
//	#EntitySet
func buildContextURLWithSelect(r *http.Request, entitySetName string, selectedProps []string) string {
	baseURL := buildBaseURL(r)
	if len(selectedProps) == 0 {
		return baseURL + "/$metadata#" + entitySetName
	}
	return baseURL + "/$metadata#" + entitySetName + "(" + strings.Join(selectedProps, ",") + ")"
}

// ContextProjection describes both selected properties and expanded navigation
// properties. Protocol §10.9–10.10 distinguishes 4.0 from 4.01+ for expansions
// without nested selection/expansion.
func ContextProjection(r *http.Request, selected []string, expanded []oquery.ExpandOption) []string {
	return contextProjection(expanded, annotationContextProjection(r, operationContextProjection(r, complexContextProjection(r, selected))), r)
}
func contextProjection(expanded []oquery.ExpandOption, selected []string, r *http.Request) []string {
	if len(expanded) == 0 {
		return selected
	}
	props := append([]string(nil), selected...)
	for _, opt := range expanded {
		if opt.IsRef || opt.CountOnly {
			continue
		}
		nestedOptions := opt.Expand
		// The last child of a normalized named $levels expansion is the
		// generated repeat, not an additional explicit expand item.
		if opt.RecursiveLevels && len(nestedOptions) > 0 {
			nestedOptions = nestedOptions[:len(nestedOptions)-1]
		}
		nested := contextProjection(nestedOptions, complexContextProjectionFor(opt.Select, opt.SelectComplex), r)
		if len(nested) == 0 && len(opt.Select) == 0 && len(nestedOptions) == 0 && version.GetVersion(r.Context()).Minor == 0 {
			continue
		}
		name := opt.NavigationProperty
		if opt.RecursiveLevels || (opt.Levels != nil && (*opt.Levels > 1 || *opt.Levels == -1)) {
			name += "+"
		}
		props = append(props, name+"("+strings.Join(nested, ",")+")")
	}
	return props
}

// BuildSingletonContextURL describes a singleton without the /$entity marker.
func BuildSingletonContextURL(r *http.Request, name string, selected []string) string {
	return buildContextURLWithSelect(r, name, selected)
}

// BuildEntityContextURL builds an OData context URL for a single entity with optional select properties.
// When selectedProps is non-empty, the context URL includes the property list:
//
//	#EntitySet(prop1,prop2)/$entity
//
// When empty, returns the plain entity context URL:
//
//	#EntitySet/$entity
func BuildEntityContextURL(r *http.Request, entitySetName string, selectedProps []string) string {
	baseURL := buildBaseURL(r)
	if len(selectedProps) == 0 {
		return baseURL + "/$metadata#" + entitySetName + "/$entity"
	}
	return baseURL + "/$metadata#" + entitySetName + "(" + strings.Join(selectedProps, ",") + ")/$entity"
}

func buildDeltaContextURL(r *http.Request, entitySetName string) string {
	baseURL := buildBaseURL(r)
	return baseURL + "/$metadata#" + entitySetName + "/$delta"
}

// getEntityTypeFromSetName derives the entity type name from the entity set name
func getEntityTypeFromSetName(entitySetName string) string {
	if strings.HasSuffix(entitySetName, "ies") {
		return entitySetName[:len(entitySetName)-3] + "y"
	}
	if strings.HasSuffix(entitySetName, "ses") || strings.HasSuffix(entitySetName, "xes") || strings.HasSuffix(entitySetName, "ches") || strings.HasSuffix(entitySetName, "shes") {
		return entitySetName[:len(entitySetName)-2]
	}
	if strings.HasSuffix(entitySetName, "s") {
		return entitySetName[:len(entitySetName)-1]
	}
	return entitySetName
}

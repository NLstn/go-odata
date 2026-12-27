package query

import (
	"fmt"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
)

// parseExpandWithConfig parses the $expand query option with depth tracking
func parseExpandWithConfig(expandStr string, entityMetadata *metadata.EntityMetadata, config *ParserConfig, currentDepth int, caseInsensitive bool) ([]ExpandOption, error) {
	// OData 4.02 allows an explicit empty expansion, including when nested.
	if expandStr == "" {
		return nil, nil
	}
	// Check depth limit if configured
	if config != nil && config.MaxExpandDepth > 0 && currentDepth >= config.MaxExpandDepth {
		return nil, fmt.Errorf("$expand nesting level (%d) exceeds maximum allowed depth (%d)", currentDepth+1, config.MaxExpandDepth)
	}

	// Split by comma for multiple expands (basic implementation, doesn't handle nested parens)
	parts, err := splitExpandParts(expandStr)
	if err != nil {
		return nil, err
	}

	// Expand wildcard '*' to all navigation properties. This is available in
	// OData 4.0 as well as 4.01.
	type expandPart struct {
		value    string
		wildcard bool
		levels   int
	}
	expandedParts := make([]expandPart, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		levels, isLevels, err := parseWildcardLevels(trimmed, caseInsensitive)
		if err != nil {
			return nil, err
		}
		if trimmed == "*" || trimmed == "*/$ref" || isLevels {
			if entityMetadata == nil {
				// Without metadata we cannot enumerate navigation properties
				return nil, fmt.Errorf("wildcard $expand requires entity metadata to resolve navigation properties")
			}
			suffix := strings.TrimPrefix(trimmed, "*")
			if isLevels {
				suffix = ""
			}
			for _, prop := range entityMetadata.Properties {
				if prop.IsNavigationProp {
					expandedParts = append(expandedParts, expandPart{value: prop.JsonName + suffix, wildcard: true, levels: levels})
				}
			}
		} else {
			expandedParts = append(expandedParts, expandPart{value: trimmed})
		}
	}

	result := make([]ExpandOption, 0, len(expandedParts))
	seen := make(map[string]int, len(expandedParts))
	wildcardEntries := make(map[string]bool)
	wildcardDepths := make(map[int]int)

	for _, part := range expandedParts {
		if part.value == "" {
			continue
		}

		expand, err := parseSingleExpandCoreWithConfig(part.value, entityMetadata, true, config, currentDepth, caseInsensitive)
		if err != nil {
			return nil, err
		}
		name := expand.NavigationProperty
		if prop := entityMetadata.FindNavigationProperty(name); prop != nil {
			name = prop.JsonName
		}
		if index, exists := seen[name]; exists {
			if part.wildcard {
				continue
			}
			if wildcardEntries[name] {
				result[index] = expand
				wildcardEntries[name] = false
				delete(wildcardDepths, index)
				continue
			}
			return nil, fmt.Errorf("duplicate explicit expand path %q", name)
		}
		seen[name] = len(result)
		if part.levels != 0 {
			wildcardDepths[len(result)] = part.levels
		}
		wildcardEntries[name] = part.wildcard
		result = append(result, expand)
	}

	if len(wildcardDepths) > 0 {
		if err := attachWildcardLevels(result, wildcardDepths, entityMetadata, maxExpandLevels(config)-currentDepth); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// splitExpandParts splits expand string by comma, handling nested parentheses
func splitExpandParts(expandStr string) ([]string, error) {
	return splitWithDelimiter(expandStr, ',')
}

func splitWithDelimiter(input string, delimiter byte) ([]string, error) {
	result := make([]string, 0)
	var current strings.Builder
	depth := 0
	var quote byte
	searchDepth, searchStart := -1, 0
	for i := 0; i < len(input); i++ {
		ch := input[i]
		if quote != 0 {
			current.WriteByte(ch)
			if ch == quote {
				if quote == '\'' && i+1 < len(input) && input[i+1] == '\'' {
					current.WriteByte(input[i+1])
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		switch {
		case ch == '=' && searchDepth < 0 && isNestedSearchName(input[:i]):
			searchDepth, searchStart = depth, i+1
			current.WriteByte(ch)
		case ch == '\'' && searchDepth >= 0 && strings.TrimSpace(input[searchStart:i]) != "":
			// searchWord permits apostrophes after the first character.
			// A single quote only opens a type-ahead string at the start
			// of a search value; quotes in filters retain their meaning.
			current.WriteByte(ch)
		case ch == '\'' || ch == '"':
			quote = ch
			current.WriteByte(ch)
		case ch == '(':
			depth++
			current.WriteByte(ch)
		case ch == ')':
			if searchDepth == depth {
				searchDepth = -1
			}
			if depth == 0 {
				return nil, errInvalidExpandSyntaxUnexpectedParen
			}
			depth--
			current.WriteByte(ch)
		case ch == ';' && depth == searchDepth && (delimiter != ';' || depth != 0):
			searchDepth = -1
			current.WriteByte(ch)
		case ch == delimiter && depth == 0:
			if depth == searchDepth {
				searchDepth = -1
			}
			if current.Len() != 0 {
				result = append(result, current.String())
			}
			current.Reset()
		default:
			current.WriteByte(ch)
		}
	}
	if quote != 0 {
		return nil, errInvalidExpandSyntaxMissingQuote
	}
	if depth != 0 {
		return nil, errInvalidExpandSyntaxMissingParen
	}
	if current.Len() != 0 {
		result = append(result, current.String())
	}
	return result, nil
}

// isNestedSearchName recognizes the preceding option name at a query-option
// boundary, not a search word that happens to contain an equals sign.
func isNestedSearchName(prefix string) bool {
	prefix = strings.TrimRight(prefix, " \t\n\r")
	for _, name := range []string{"$search", "search"} {
		if len(prefix) < len(name) || !strings.EqualFold(prefix[len(prefix)-len(name):], name) {
			continue
		}
		before := strings.TrimRight(prefix[:len(prefix)-len(name)], " \t\n\r")
		if before == "" || before[len(before)-1] == '(' || before[len(before)-1] == ';' {
			return true
		}
	}
	return false
}

// parseSingleExpandCoreWithConfig parses a single expand option with depth tracking
func parseSingleExpandCoreWithConfig(expandStr string, entityMetadata *metadata.EntityMetadata, validateMetadata bool, config *ParserConfig, currentDepth int, caseInsensitive bool) (ExpandOption, error) {
	expand := ExpandOption{}

	// The /$ref segment belongs to the expand path, before its options.
	// Do not mistake an option-bearing reference path for a navigation name.
	stripSuffix := func(path string) string {
		path = strings.TrimSpace(path)
		if strings.HasSuffix(path, "/$ref") {
			expand.IsRef = true
			path = strings.TrimSuffix(path, "/$ref")
		} else if strings.HasSuffix(path, "/$count") {
			expand.Count, expand.CountOnly = true, true
			path = strings.TrimSuffix(path, "/$count")
		}
		return path
	}

	// Check for nested query options: NavigationProp($select=...,...)
	if idx := strings.Index(expandStr, "("); idx != -1 {
		if !strings.HasSuffix(expandStr, ")") {
			return expand, fmt.Errorf("invalid expand syntax: %s", expandStr)
		}

		expand.NavigationProperty = stripSuffix(expandStr[:idx])
		nestedOptions := expandStr[idx+1 : len(expandStr)-1]

		var targetMetadata *metadata.EntityMetadata
		if validateMetadata && entityMetadata != nil {
			var err error
			targetMetadata, err = entityMetadata.ResolveNavigationTarget(expand.NavigationProperty)
			if err != nil {
				return expand, err
			}
		}

		// Parse nested options
		if err := parseNestedExpandOptionsCoreWithConfig(&expand, nestedOptions, targetMetadata, validateMetadata, config, currentDepth, caseInsensitive); err != nil {
			return expand, err
		}
	} else {
		expand.NavigationProperty = stripSuffix(expandStr)
	}

	if (expand.CountOnly || expand.Search != "") && validateMetadata && entityMetadata != nil {
		prop := entityMetadata.FindNavigationProperty(expand.NavigationProperty)
		if prop == nil || !prop.NavigationIsArray {
			return expand, fmt.Errorf("count-only or search expansion requires a collection-valued navigation property")
		}
	}

	if expand.IsRef && (len(expand.Select) > 0 || len(expand.Expand) > 0 || expand.Levels != nil || expand.Compute != nil) {
		return expand, fmt.Errorf("reference expansions cannot select or expand entity properties")
	}

	if expand.HasPropertySelectOptions() && (expand.IsRef || expand.Compute != nil) {
		return expand, fmt.Errorf("property select options require expanded entities without expansion-level compute")
	}

	// Validate navigation property exists only if metadata validation is enabled
	if validateMetadata && entityMetadata != nil && !isNavigationProperty(expand.NavigationProperty, entityMetadata) {
		return expand, fmt.Errorf("'%s' is not a valid navigation property", expand.NavigationProperty)
	}

	return expand, nil
}

// parseNestedExpandOptionsCoreWithConfig parses nested query options with depth tracking
func parseNestedExpandOptionsCoreWithConfig(expand *ExpandOption, optionsStr string, targetMetadata *metadata.EntityMetadata, validateMetadata bool, config *ParserConfig, currentDepth int, caseInsensitive bool) error {
	// Split by semicolon for different query options at top level only.
	parts, err := splitExpandOptionsParts(optionsStr)
	if err != nil {
		return err
	}
	var computedAliases map[string]bool
	var computeValue string
	seenOptions := make(map[string]bool, len(parts))

	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		eqIdx := strings.Index(part, "=")
		if eqIdx == -1 {
			if expand.CountOnly {
				return fmt.Errorf("invalid count-only expansion option %q", part)
			}
			continue
		}

		key := strings.TrimSpace(part[:eqIdx])
		value := strings.TrimSpace(part[eqIdx+1:])
		if caseInsensitive {
			key = normalizeExpandOptionKey(key)
		}
		key = strings.ToLower(key)
		if expand.CountOnly && key != "$filter" && key != "$search" {
			return fmt.Errorf("unsupported count-only expansion option %q", key)
		}
		if seenOptions[key] {
			return fmt.Errorf("nested query option %q must not appear more than once per expand item", key)
		}
		seenOptions[key] = true
		if key == "$compute" {
			computeValue = value
		}
	}

	if computeValue != "" {
		computedAliases = extractComputeAliasesFromString(computeValue)
	}

	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		// Find the equals sign
		eqIdx := strings.Index(part, "=")
		if eqIdx == -1 {
			continue
		}

		key := strings.TrimSpace(part[:eqIdx])
		value := strings.TrimSpace(part[eqIdx+1:])
		normalizedKey := key
		if caseInsensitive {
			normalizedKey = normalizeExpandOptionKey(key)
		}

		switch strings.ToLower(normalizedKey) {
		case "$select":
			selectProps := parseSelect(value)
			if caseInsensitive && targetMetadata != nil && (strings.Contains(value, "(") || strings.Contains(value, "/$count")) {
				// Flatten plain complex member selections, while retaining
				// validated property-local transformations for the response.
				var nestedOptions QueryOptions
				if config == nil {
					config = &ParserConfig{}
				}
				var selectedExpands []ExpandOption
				selectProps, selectedExpands, err = parseSelectWithNestedOptions(value, targetMetadata, config, caseInsensitive, &nestedOptions)
				if err != nil {
					return err
				}
				if len(selectedExpands) > 0 {
					return fmt.Errorf("implicit nested navigation expansions are not supported")
				}
				expand.SelectCollections = nestedOptions.SelectCollections
				expand.SelectComplex = nestedOptions.SelectComplex
			}
			selectProps, err := resolveSelectKeys(selectProps, targetMetadata)
			if err != nil {
				return err
			}
			if len(SelectedAnnotations(selectProps)) > 0 {
				return fmt.Errorf("annotation selections within expanded entities are not supported")
			}
			if len(SelectedOperations(selectProps)) > 0 {
				return fmt.Errorf("operation selections within expanded entities are not supported")
			}

			expand.Select = selectProps
			if validateMetadata {
				if targetMetadata == nil {
					return errNavMetadataMissingForSelect
				}
				if err := validateExpandSelect(expand.Select, targetMetadata, computedAliases); err != nil {
					return err
				}
			}
		case "$expand":
			if validateMetadata {
				if targetMetadata == nil {
					return errNavMetadataMissingForExpand
				}
				// Increment depth for nested expand to enforce depth limits
				nestedExpand, err := parseExpandWithConfig(value, targetMetadata, config, currentDepth+1, caseInsensitive)
				if err != nil {
					return fmt.Errorf("invalid nested $expand: %w", err)
				}
				expand.Expand = nestedExpand
			} else {
				// Parse nested $expand recursively without metadata validation
				// Increment depth for nested expand to enforce depth limits
				nestedExpand, err := parseExpandWithConfig(value, nil, config, currentDepth+1, caseInsensitive)
				if err != nil {
					return fmt.Errorf("invalid nested $expand: %w", err)
				}
				expand.Expand = nestedExpand
			}
		case "$filter":
			if validateMetadata {
				if targetMetadata == nil {
					return errNavMetadataMissingForFilter
				}
				maxInClauseSize := 0
				if config != nil {
					maxInClauseSize = config.MaxInClauseSize
				}
				filter, err := parseFilter(value, targetMetadata, computedAliases, maxInClauseSize)
				if err != nil {
					return fmt.Errorf("invalid nested $filter: %w", err)
				}
				expand.Filter = filter
			} else {
				filter, err := ParseFilterWithoutMetadata(value)
				if err != nil {
					return fmt.Errorf("invalid nested $filter: %w", err)
				}
				expand.Filter = filter
			}
		case "$search":
			if _, err := parseStrictSearchExpression(value, caseInsensitive); err != nil {
				return fmt.Errorf("invalid nested $search: %w", err)
			}
			expand.Search = value
		case "$orderby":
			if validateMetadata {
				if targetMetadata == nil {
					return errNavMetadataMissingForOrderBy
				}
				orderBy, err := parseOrderBy(value, targetMetadata, computedAliases)
				if err != nil {
					return fmt.Errorf("invalid nested $orderby: %w", err)
				}
				expand.OrderBy = orderBy
			} else {
				// Parse orderby without strict metadata validation
				orderBy, err := parseOrderByWithoutMetadata(value)
				if err != nil {
					return fmt.Errorf("invalid nested $orderby: %w", err)
				}
				expand.OrderBy = orderBy
			}
		case "$top":
			top, err := parseNonNegativeInt(value, "$top")
			if err != nil {
				return fmt.Errorf("invalid nested $top: %w", err)
			}
			expand.Top = &top
		case "$skip":
			skip, err := parseNonNegativeInt(value, "$skip")
			if err != nil {
				return fmt.Errorf("invalid nested $skip: %w", err)
			}
			expand.Skip = &skip
		case "$compute":
			if validateMetadata {
				if targetMetadata == nil {
					return errNavMetadataMissingForCompute
				}
				maxInClauseSize := 0
				if config != nil {
					maxInClauseSize = config.MaxInClauseSize
				}
				computeTransformation, err := parseCompute("compute("+value+")", targetMetadata, maxInClauseSize)
				if err != nil {
					return fmt.Errorf("invalid nested $compute: %w", err)
				}
				expand.Compute = computeTransformation.Compute
			} else {
				// Parse compute without metadata validation since we don't have the target entity metadata
				compute, err := parseComputeWithoutMetadata(value)
				if err != nil {
					return fmt.Errorf("invalid nested $compute: %w", err)
				}
				expand.Compute = compute
			}
		case "$count":
			// Parse $count option (must be true or false)
			countLower := strings.ToLower(value)
			if countLower == "true" {
				expand.Count = true
			} else if countLower != "false" {
				return errNestedCountInvalid
			}
		case "$levels":
			levels, err := parseLevelsValue(value)
			if err != nil {
				return err
			}
			expand.Levels = &levels
		default:
			return fmt.Errorf("unsupported nested $expand option: %s", key)
		}
	}

	return nil
}

// splitExpandOptionsParts splits nested expand options by top-level semicolons,
// handling nested parentheses and quoted string literals.
func splitExpandOptionsParts(optionsStr string) ([]string, error) {
	return splitWithDelimiter(optionsStr, ';')
}

func validateExpandSelect(selectedProps []string, entityMetadata *metadata.EntityMetadata, computedAliases map[string]bool) error {
	if entityMetadata == nil {
		return errEntityMetadataIsNil
	}

	for _, propName := range selectedProps {
		if computedAliases != nil && computedAliases[propName] {
			continue
		}

		if propName == "*" {
			continue
		}

		if strings.Contains(propName, "/") {
			if !propertyExists(propName, entityMetadata) {
				return fmt.Errorf("property '%s' does not exist in entity type", propName)
			}
			continue
		}

		if !propertyExists(propName, entityMetadata) {
			// Open types allow dynamic (undeclared) properties in $select
			if entityMetadata != nil && entityMetadata.IsOpenType {
				continue
			}
			return fmt.Errorf("property '%s' does not exist in entity type", propName)
		}
	}

	return nil
}

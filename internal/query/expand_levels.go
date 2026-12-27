package query

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
)

const defaultMaxExpandLevels = 5

// Keep generated recursive query trees bounded as well as their path depth.
// This is a query-complexity limit, independent of the number of related rows.
const maxGeneratedExpandItems = 4096

func parseLevelsValue(value string) (int, error) {
	if strings.EqualFold(value, "max") {
		return -1, nil
	}
	if value == "" || value[0] < '1' || value[0] > '9' {
		return 0, errNestedLevelsMustBeIntOrMax
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return 0, errNestedLevelsMustBeIntOrMax
		}
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, errNestedLevelsMustBeIntOrMax
	}
	return n, nil
}

// $levels is a nested-only option; do not make it a valid top-level
// query parameter merely to normalize its 4.01 spelling.
func normalizeExpandOptionKey(key string) string {
	if strings.EqualFold(strings.TrimPrefix(key, "$"), "levels") {
		return "$levels"
	}
	return normalizeQueryOptionKey(key)
}

func parseWildcardLevels(part string, modern bool) (int, bool, error) {
	if !strings.HasPrefix(part, "*(") {
		return 0, false, nil
	}
	if !strings.HasSuffix(part, ")") {
		return 0, true, fmt.Errorf("invalid wildcard expansion")
	}
	raw := part[2 : len(part)-1]
	key, value, ok := strings.Cut(raw, "=")
	key = strings.TrimSpace(key)
	if modern {
		key = normalizeExpandOptionKey(key)
	}
	if !ok || key != "$levels" {
		return 0, true, fmt.Errorf("wildcard expansion accepts only $levels")
	}
	n, err := parseLevelsValue(strings.TrimSpace(value))
	return n, true, err
}

// Attach the recursive wildcard branches only after explicit navigation items
// have replaced their wildcard equivalents, including when listed first.
func attachWildcardLevels(options []ExpandOption, depths map[int]int, md *metadata.EntityMetadata, limit int) error {
	// All entries from a wildcard have the same level. Handle each requested
	// depth as a group so max chooses a common bounded distance.
	groups := map[int][]int{}
	for i := range options {
		if n, ok := depths[i]; ok {
			groups[n] = append(groups[n], i)
		}
	}
	for requested, indices := range groups {
		n, err := resolveExpandLevels(requested, limit)
		if err != nil {
			return err
		}
		if n > maxGeneratedExpandItems {
			if requested != -1 {
				return fmt.Errorf("expanded query exceeds item limit")
			}
			n = maxGeneratedExpandItems
		}
		for {
			used, _ := expandTreeMetrics(options)
			budget := maxGeneratedExpandItems - used
			generated := make([][]ExpandOption, len(indices))
			fits := true
			for j, i := range indices {
				if n <= 1 {
					continue
				}
				target, err := md.ResolveNavigationTarget(options[i].NavigationProperty)
				if err != nil {
					return err
				}
				generated[j], fits, err = wildcardChildren(target, n-1, &budget)
				if err != nil {
					return err
				}
				if !fits {
					break
				}
			}
			if fits {
				for j, i := range indices {
					options[i].Expand = generated[j]
					if requested == -1 {
						options[i].CycleReferences = true
						markCycleReferences(options[i].Expand)
					}
				}
				break
			}
			if requested != -1 || n <= 1 {
				return fmt.Errorf("expanded query exceeds item limit")
			}
			n--
		}
	}
	return nil
}

func markCycleReferences(options []ExpandOption) {
	for i := range options {
		options[i].CycleReferences = true
		markCycleReferences(options[i].Expand)
	}
}

// HasCycleReferences reports whether a normalized expansion can emit an entity
// reference instead of descending into an already visited ancestor.
func HasCycleReferences(options []ExpandOption) bool {
	for _, opt := range options {
		if opt.CycleReferences || HasCycleReferences(opt.Expand) {
			return true
		}
	}
	return false
}

func wildcardChildren(md *metadata.EntityMetadata, distance int, budget *int) ([]ExpandOption, bool, error) {
	if distance <= 0 {
		return nil, true, nil
	}
	var result []ExpandOption
	for _, prop := range md.Properties {
		if !prop.IsNavigationProp {
			continue
		}
		if *budget <= 0 {
			return nil, false, nil
		}
		*budget--
		opt := ExpandOption{NavigationProperty: prop.JsonName}
		if distance > 1 {
			target, err := md.ResolveNavigationTarget(prop.JsonName)
			if err != nil {
				return nil, false, err
			}
			nested, fits, err := wildcardChildren(target, distance-1, budget)
			if err != nil || !fits {
				return nil, fits, err
			}
			opt.Expand = nested
		}
		result = append(result, opt)
	}
	return result, true, nil
}

func expandTreeMetrics(options []ExpandOption) (nodes, depth int) {
	for _, opt := range options {
		n, d := expandTreeMetrics(opt.Expand)
		nodes += n + 1
		depth = max(depth, d+1)
	}
	return nodes, depth
}

func applyExpandLevels(expandOptions []ExpandOption, entityMetadata *metadata.EntityMetadata, config *ParserConfig) ([]ExpandOption, error) {
	result, err := applyExpandLevelsAtDepth(expandOptions, entityMetadata, config, 0)
	if err != nil {
		return nil, err
	}
	n, d := expandTreeMetrics(result)
	if n > maxGeneratedExpandItems {
		return nil, fmt.Errorf("expanded query exceeds item limit")
	}
	if config != nil && config.MaxExpandDepth > 0 && d > config.MaxExpandDepth {
		return nil, fmt.Errorf("expanded query exceeds maximum depth")
	}
	return result, nil
}

func applyExpandLevelsAtDepth(expandOptions []ExpandOption, entityMetadata *metadata.EntityMetadata, config *ParserConfig, depth int) ([]ExpandOption, error) {
	if len(expandOptions) == 0 || entityMetadata == nil {
		return expandOptions, nil
	}
	expanded := make([]ExpandOption, len(expandOptions))
	for i, opt := range expandOptions {
		var target *metadata.EntityMetadata
		if opt.Levels != nil || len(opt.Expand) > 0 {
			var err error
			target, err = entityMetadata.ResolveNavigationTarget(opt.NavigationProperty)
			if err != nil {
				return nil, err
			}
		}
		if len(opt.Expand) > 0 {
			nested, err := applyExpandLevelsAtDepth(opt.Expand, target, config, depth+1)
			if err != nil {
				return nil, err
			}
			opt.Expand = nested
		}
		if opt.Levels != nil {
			n, d := expandTreeMetrics(opt.Expand)
			limit := min(maxExpandLevels(config)-depth-d, maxGeneratedExpandItems/(n+1))
			levels, err := resolveExpandLevels(*opt.Levels, limit)
			if err != nil {
				return nil, err
			}
			// A single level is a normal expansion. Additional named levels
			// repeat the same cyclic relationship, not arbitrary inverse paths.
			if (*opt.Levels == -1 || levels > 1) && target.EntityType != entityMetadata.EntityType {
				return nil, fmt.Errorf("$levels requires a cyclic navigation property")
			}
			if levels > 1 && FindExpandOption(opt.Expand, opt.NavigationProperty, opt.NavigationProperty) != nil {
				return nil, fmt.Errorf("recursive expansion conflicts with an explicit nested expansion of the same relationship")
			}
			if *opt.Levels == -1 {
				opt.CycleReferences = true
			}
			opt = buildLevelsExpansion(opt, opt.Expand, levels)
		}
		expanded[i] = opt
	}
	return expanded, nil
}

func maxExpandLevels(config *ParserConfig) int {
	if config != nil && config.MaxExpandDepth > 0 {
		return config.MaxExpandDepth
	}
	return defaultMaxExpandLevels
}

func resolveExpandLevels(levels int, limit int) (int, error) {
	if levels == -1 {
		if limit < 1 {
			return 0, errLevelsMaxRequiresDepth
		}
		return limit, nil
	}
	if levels < 1 || limit < 1 {
		return 0, errLevelsMustBeIntOrMax
	}
	if limit > 0 && levels > limit {
		return 0, fmt.Errorf("$levels value (%d) exceeds maximum allowed depth (%d)", levels, limit)
	}
	return levels, nil
}

func buildLevelsExpansion(opt ExpandOption, baseNested []ExpandOption, levels int) ExpandOption {
	opt.Expand = cloneExpandOptions(baseNested)
	opt.Levels = nil
	opt.RecursiveLevels = levels > 1
	if levels > 1 {
		opt.Expand = append(opt.Expand, buildLevelsExpansion(opt, baseNested, levels-1))
	}
	return opt
}

func cloneExpandOptions(options []ExpandOption) []ExpandOption {
	if len(options) == 0 {
		return nil
	}
	clone := make([]ExpandOption, len(options))
	for i := range options {
		clone[i] = options[i]

		// Deep copy pointer fields to ensure proper isolation
		if options[i].Top != nil {
			topValue := *options[i].Top
			clone[i].Top = &topValue
		}
		if options[i].Skip != nil {
			skipValue := *options[i].Skip
			clone[i].Skip = &skipValue
		}
		if options[i].Levels != nil {
			levelsValue := *options[i].Levels
			clone[i].Levels = &levelsValue
		}
		if options[i].Filter != nil {
			clone[i].Filter = cloneFilterExpression(options[i].Filter)
		}
		if options[i].Compute != nil {
			clone[i].Compute = cloneComputeTransformation(options[i].Compute)
		}

		clone[i].SelectCollections = slices.Clone(options[i].SelectCollections)
		for j := range clone[i].SelectCollections {
			item := &clone[i].SelectCollections[j]
			if item.Top != nil {
				n := *item.Top
				item.Top = &n
			}
			if item.Skip != nil {
				n := *item.Skip
				item.Skip = &n
			}
			if item.OrderBy != nil {
				order := *item.OrderBy
				item.OrderBy = &order
			}
		}
		clone[i].SelectComplex = slices.Clone(options[i].SelectComplex)
		for j := range clone[i].SelectComplex {
			item := &clone[i].SelectComplex[j]
			item.Select = slices.Clone(item.Select)
			item.Expressions = slices.Clone(item.Expressions)
			item.int64Members = maps.Clone(item.int64Members)
		}

		// Recursively clone nested expand options
		clone[i].Expand = cloneExpandOptions(options[i].Expand)

		// Deep copy Select slice
		if len(options[i].Select) > 0 {
			clone[i].Select = make([]string, len(options[i].Select))
			copy(clone[i].Select, options[i].Select)
		}

		// Deep copy OrderBy slice
		if len(options[i].OrderBy) > 0 {
			clone[i].OrderBy = make([]OrderByItem, len(options[i].OrderBy))
			copy(clone[i].OrderBy, options[i].OrderBy)
		}
	}
	return clone
}

func cloneFilterExpression(filter *FilterExpression) *FilterExpression {
	if filter == nil {
		return nil
	}
	clone := acquireFilterExpression()
	clone.Property = filter.Property
	clone.Operator = filter.Operator
	clone.Value = filter.Value
	clone.ValueType = filter.ValueType
	clone.Logical = filter.Logical
	clone.IsNot = filter.IsNot
	clone.maxInClauseSize = filter.maxInClauseSize
	if filter.Left != nil {
		clone.Left = cloneFilterExpression(filter.Left)
	}
	if filter.Right != nil {
		clone.Right = cloneFilterExpression(filter.Right)
	}
	return clone
}

func cloneComputeTransformation(compute *ComputeTransformation) *ComputeTransformation {
	if compute == nil {
		return nil
	}
	clone := &ComputeTransformation{}
	if len(compute.Expressions) > 0 {
		clone.Expressions = make([]ComputeExpression, len(compute.Expressions))
		copy(clone.Expressions, compute.Expressions)
	}
	return clone
}

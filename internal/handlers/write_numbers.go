package handlers

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
)

// normalizeWriteNumbers retains the exact value of a declared integer, including when
// the request is a map destined for GORM's Updates. Other PATCH fields retain the
// default JSON-to-map numeric representation. Create and replace keep lexical JSON
// numbers for the later decode into the typed entity.
func normalizeWriteNumbers(data map[string]interface{}, meta *metadata.EntityMetadata, patch bool) error {
	for key, value := range data {
		prop := meta.FindProperty(key)
		if prop != nil {
			if number, ok := value.(json.Number); ok {
				typed, handled, err := typedWriteInteger(number, prop.Type)
				if err != nil {
					return fmt.Errorf("property %q: %w", key, err)
				}
				if handled {
					data[key] = typed
					continue
				}
			}
			if prop.IsNavigationProp {
				if target, err := meta.ResolveNavigationTarget(prop.Name); err == nil {
					switch nested := value.(type) {
					case map[string]interface{}:
						if err := normalizeWriteNumbers(nested, target, patch); err != nil {
							return err
						}
						continue
					case []interface{}:
						for _, child := range nested {
							if row, ok := child.(map[string]interface{}); ok {
								if err := normalizeWriteNumbers(row, target, patch); err != nil {
									return err
								}
							}
						}
						continue
					}
				}
			}
		}
		if patch {
			converted, err := defaultPatchNumbers(value)
			if err != nil {
				return fmt.Errorf("property %q: %w", key, err)
			}
			data[key] = converted
		}
	}
	return nil
}

func typedWriteInteger(number json.Number, typ reflect.Type) (interface{}, bool, error) {
	if typ == nil {
		return nil, false, nil
	}
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	// A custom JSON decoder owns this field's wire representation.
	if reflect.PointerTo(typ).Implements(reflect.TypeFor[json.Unmarshaler]()) {
		return nil, false, nil
	}
	switch typ.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		lexeme, err := exactIntegerLexeme(number.String())
		if err != nil {
			return nil, true, err
		}
		n, err := strconv.ParseInt(lexeme, 10, typ.Bits())
		if err != nil {
			return nil, true, err
		}
		v := reflect.New(typ).Elem()
		v.SetInt(n)
		return v.Interface(), true, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		lexeme, err := exactIntegerLexeme(number.String())
		if err != nil {
			return nil, true, err
		}
		n, err := strconv.ParseUint(lexeme, 10, typ.Bits())
		if err != nil {
			return nil, true, err
		}
		v := reflect.New(typ).Elem()
		v.SetUint(n)
		return v.Interface(), true, nil
	default:
		return nil, false, nil
	}
}

// exactIntegerLexeme accepts mathematically integral JSON numbers, including
// exponent notation, without an IEEE-754 conversion or an unbounded allocation.
func exactIntegerLexeme(number string) (string, error) {
	if !strings.ContainsAny(number, ".eE") {
		return number, nil
	}
	digits := number
	negative := strings.HasPrefix(digits, "-")
	digits = strings.TrimPrefix(digits, "-")
	exponent := int64(0)
	if i := strings.IndexAny(digits, "eE"); i >= 0 {
		parsed, err := strconv.ParseInt(digits[i+1:], 10, 32)
		if err != nil {
			return "", err
		}
		exponent = parsed
		digits = digits[:i]
	}
	if i := strings.IndexByte(digits, '.'); i >= 0 {
		exponent -= int64(len(digits) - i - 1)
		digits = digits[:i] + digits[i+1:]
	}
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		return "0", nil
	}
	if exponent < 0 {
		keep := int64(len(digits)) + exponent
		if keep <= 0 || strings.Trim(digits[keep:], "0") != "" {
			return "", fmt.Errorf("expected an integral JSON number")
		}
		digits = digits[:keep]
		exponent = 0
	}
	if exponent+int64(len(digits)) > 20 {
		return "", fmt.Errorf("JSON integer is out of range")
	}
	if exponent > 0 {
		digits += strings.Repeat("0", int(exponent))
	}
	if negative {
		digits = "-" + digits
	}
	return digits, nil
}

func defaultPatchNumbers(value interface{}) (interface{}, error) {
	switch value := value.(type) {
	case json.Number:
		return value.Float64()
	case map[string]interface{}:
		for key, child := range value {
			converted, err := defaultPatchNumbers(child)
			if err != nil {
				return nil, err
			}
			value[key] = converted
		}
	case []interface{}:
		for i, child := range value {
			converted, err := defaultPatchNumbers(child)
			if err != nil {
				return nil, err
			}
			value[i] = converted
		}
	}
	return value, nil
}

package handlers

import (
	"reflect"
	"strings"
	"time"

	"github.com/nlstn/go-odata/internal/metadata"
	"gorm.io/gorm/schema"
)

var postgresTimePtr = reflect.TypeFor[*time.Time]()

func (h *EntityHandler) usesPostgresWireTime() bool {
	return h.db != nil && h.db.Dialector != nil && h.db.Name() == "postgres"
}

func (h *EntityHandler) postgresNavigationWireTimes(data interface{}, navProp *metadata.PropertyMetadata) interface{} {
	if h.usesPostgresWireTime() {
		if target, err := h.metadata.ResolveNavigationTarget(navProp.Name); err == nil {
			return h.postgresWireTimes(data, target)
		}
	}
	return data
}

func (h *EntityHandler) postgresWireTimes(data interface{}, md *metadata.EntityMetadata) interface{} {
	if data == nil || !h.usesPostgresWireTime() {
		return data
	}
	if v := postgresWireEntity(reflect.ValueOf(data), md, 0); v.IsValid() {
		return v.Interface()
	}
	return data
}

// postgresWireDateTime changes only ordinary Go time.Time values mapped to native
// PostgreSQL timestamps and exposed as Edm.DateTimeOffset. PostgreSQL discards the
// input offset for timestamptz. Normalize to the same zone as the SQL functions,
// rather than letting the driver's session or process time zone choose the offset.
func postgresWireDateTime(v reflect.Value, prop *metadata.PropertyMetadata) reflect.Value {
	if prop == nil || prop.EdmType != metadata.PrimitiveTypeDateTimeOffset || !v.IsValid() || !v.CanInterface() {
		return v
	}
	if v.Type() == postgresTimePtr {
		if v.IsNil() {
			return v
		}
	}
	var t time.Time
	switch value := v.Interface().(type) {
	case time.Time:
		t = value
	case *time.Time:
		t = *value
	default:
		return v
	}
	if _, offset := t.Zone(); offset == 0 {
		return v
	}
	if prop.GormTag != "" {
		settings := schema.ParseTagSetting(prop.GormTag, ";")
		if settings["SERIALIZER"] != "" {
			return v
		}
		typ := strings.ToLower(settings["TYPE"])
		switch {
		case typ == "", typ == "timestamptz", strings.HasPrefix(typ, "timestamptz("),
			typ == "timestamp with time zone", strings.HasPrefix(typ, "timestamp(") && strings.HasSuffix(typ, "with time zone"):
		default:
			return v
		}
	}
	utc := t.UTC()
	if v.Type() == postgresTimePtr {
		return reflect.ValueOf(&utc)
	}
	return reflect.ValueOf(utc)
}

// postgresWireEntity returns an invalid value when no changes are needed. Copy
// only changed values; don't mutate read-hook results, cached rows, or pointers
// to related entities that could be shared with a different request.
func postgresWireEntity(v reflect.Value, md *metadata.EntityMetadata, depth int) reflect.Value {
	if md == nil || md.IsVirtual || !v.IsValid() || depth > 32 {
		return reflect.Value{}
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Ptr:
		if !v.IsNil() {
			if child := postgresWireEntity(v.Elem(), md, depth+1); child.IsValid() {
				if v.Kind() == reflect.Interface {
					return child
				}
				p := reflect.New(v.Type().Elem())
				p.Elem().Set(child)
				return p
			}
		}
	case reflect.Slice:
		var result reflect.Value
		for i := 0; i < v.Len(); i++ {
			if child := postgresWireEntity(v.Index(i), md, depth+1); child.IsValid() {
				if !result.IsValid() {
					result = reflect.MakeSlice(v.Type(), v.Len(), v.Len())
					reflect.Copy(result, v)
				}
				result.Index(i).Set(child)
			}
		}
		return result
	case reflect.Struct:
		if v.Type() != md.EntityType {
			return reflect.Value{}
		}
		return postgresWireStruct(v, md, depth)
	case reflect.Map:
		if values, ok := v.Interface().(map[string]interface{}); ok {
			return postgresWireMap(values, md, depth)
		}
	}
	return reflect.Value{}
}

func postgresWireStruct(v reflect.Value, md *metadata.EntityMetadata, depth int) reflect.Value {
	var result reflect.Value
	for i := range md.Properties {
		prop := &md.Properties[i]
		if !prop.IsNavigationProp && prop.EdmType != metadata.PrimitiveTypeDateTimeOffset {
			continue
		}
		fieldDef, ok := v.Type().FieldByName(prop.FieldName)
		if !ok || len(fieldDef.Index) != 1 {
			continue
		}
		field, err := v.FieldByIndexErr(fieldDef.Index)
		if err != nil || !field.CanInterface() {
			continue
		}
		if normalized := postgresWireField(field, prop, md, depth); normalized.IsValid() {
			if !result.IsValid() {
				result = reflect.New(v.Type()).Elem()
				result.Set(v)
			}
			result.FieldByName(prop.FieldName).Set(normalized)
		}
	}
	return result
}

func postgresWireMap(values map[string]interface{}, md *metadata.EntityMetadata, depth int) reflect.Value {
	var result map[string]interface{}
	for name, value := range values {
		prop := md.FindProperty(name)
		if prop == nil {
			continue
		}
		if normalized := postgresWireField(reflect.ValueOf(value), prop, md, depth); normalized.IsValid() {
			if result == nil {
				result = make(map[string]interface{}, len(values))
				for k, v := range values {
					result[k] = v
				}
			}
			result[name] = normalized.Interface()
		}
	}
	if result == nil {
		return reflect.Value{}
	}
	return reflect.ValueOf(result)
}

func postgresWireField(v reflect.Value, prop *metadata.PropertyMetadata, md *metadata.EntityMetadata, depth int) reflect.Value {
	if prop.IsNavigationProp {
		if target, err := md.ResolveNavigationTarget(prop.Name); err == nil {
			return postgresWireEntity(v, target, depth+1)
		}
	} else if normalized := postgresWireDateTime(v, prop); normalized != v {
		return normalized
	}
	return reflect.Value{}
}

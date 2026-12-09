package response

import "reflect"

// StringCollectionJSONValue preserves an adapter's values but maps a nil Go
// slice or pointer (for example a database NULL) to an empty OData collection.
func StringCollectionJSONValue(v reflect.Value) interface{} {
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return []string{}
		}
		v = v.Elem()
	}
	if v.Kind() == reflect.Slice && v.IsNil() {
		return []string{}
	}
	return v.Interface()
}

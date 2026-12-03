package odata

import (
	"fmt"
	"reflect"
	"strings"
)

// validateLegacyReadHooks checks the method set used by the read handlers.
// Do not silently drop legacy hooks that have no matching generic replacement.
func validateLegacyReadHooks(entityType reflect.Type) error {
	// Handlers instantiate a pointer to the registered struct. Its method set
	// includes both pointer and value receivers.
	receiver := reflect.PointerTo(entityType)
	genericHooks := reflect.TypeFor[ReadHookGeneric]()
	for _, name := range [...]string{
		"ODataBeforeReadCollection",
		"ODataAfterReadCollection",
		"ODataBeforeReadEntity",
		"ODataAfterReadEntity",
	} {
		if _, legacyExists := receiver.MethodByName(name); !legacyExists {
			continue
		}

		replacement := name + "Generic"
		expected, expectedExists := genericHooks.MethodByName(replacement)
		method, exists := receiver.MethodByName(replacement)
		if exists && expectedExists && matchesReadHookSignature(method.Type, expected.Type) {
			continue
		}

		if strings.HasPrefix(name, "ODataBefore") {
			return fmt.Errorf("%s defines legacy read hook %s without a valid replacement; migrate to %s and move any row-level filters to a QueryFilterProvider policy", entityType, name, replacement)
		}
		return fmt.Errorf("%s defines legacy read hook %s without a valid replacement; migrate to %s", entityType, name, replacement)
	}
	return nil
}

// An interface method type does not include a receiver, unlike a method on a
// concrete type.
func matchesReadHookSignature(method, expected reflect.Type) bool {
	if method.NumIn() != expected.NumIn()+1 || method.NumOut() != expected.NumOut() ||
		method.IsVariadic() != expected.IsVariadic() {
		return false
	}
	for i := range expected.NumIn() {
		if method.In(i+1) != expected.In(i) {
			return false
		}
	}
	for i := range expected.NumOut() {
		if method.Out(i) != expected.Out(i) {
			return false
		}
	}
	return true
}

package handlers

import (
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/nlstn/go-odata/internal/metadata"
)

// Non-finite IEEE values are not portable database fixtures across the
// reference matrix. Test the actual raw writer directly with typed values.
func TestRawFloatingPointLexicalValues(t *testing.T) {
	h, _ := setupStructuralPropertyHandler(t)
	for _, tc := range []struct {
		name  string
		value any
		typ   metadata.PrimitiveType
		want  string
	}{
		{"positive infinity", math.Inf(1), metadata.PrimitiveTypeDouble, "INF"},
		{"negative infinity", math.Inf(-1), metadata.PrimitiveTypeDouble, "-INF"},
		{"NaN", math.NaN(), metadata.PrimitiveTypeDouble, "NaN"},
		{"single positive infinity", float32(math.Inf(1)), metadata.PrimitiveTypeSingle, "INF"},
		{"single negative infinity", float32(math.Inf(-1)), metadata.PrimitiveTypeSingle, "-INF"},
		{"single NaN", float32(math.NaN()), metadata.PrimitiveTypeSingle, "NaN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/Values(1)/Number/$value", nil)
			r.Header.Set("Accept", "text/plain")
			w := httptest.NewRecorder()
			h.writeRawPropertyValue(w, r, &metadata.PropertyMetadata{EdmType: tc.typ}, reflect.ValueOf(tc.value))
			if w.Code != http.StatusOK || w.Body.String() != tc.want {
				t.Fatalf("status %d value %q, want 200 %q", w.Code, w.Body.String(), tc.want)
			}
		})
	}
}

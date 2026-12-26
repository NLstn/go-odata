package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nlstn/go-odata/internal/actions"
	"github.com/nlstn/go-odata/internal/response"
)

type crossjoinTestHandler struct {
	*stubEntityHandler
	id int
}

func (h *crossjoinTestHandler) HandleCollection(w http.ResponseWriter, _ *http.Request) {
	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"value": []map[string]interface{}{{"ID": h.id, "@odata.id": "/Entities(1)"}},
	}); err != nil {
		panic(err)
	}
}

func TestCrossJoinUsesNavigationLinksAndComplexContext(t *testing.T) {
	r := newTestRouterMulti(map[string]EntityHandler{
		"Products":   &crossjoinTestHandler{stubEntityHandler: newStubEntityHandler(), id: 1},
		"Categories": &crossjoinTestHandler{stubEntityHandler: newStubEntityHandler(), id: 2},
	}, nil, nil, func(http.ResponseWriter, *http.Request, string, string, bool, string) {})
	req := httptest.NewRequest(http.MethodGet, "/$crossjoin(Products,Categories)?$top=1", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	var body struct {
		Context string                   `json:"@odata.context"`
		Value   []map[string]interface{} `json:"value"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Context != "$metadata#Collection(Edm.ComplexType)" || len(body.Value) != 1 {
		t.Fatalf("crossjoin response = %s", w.Body.String())
	}
	for _, set := range []string{"Products", "Categories"} {
		if _, ok := body.Value[0][set+"@odata.navigationLink"]; !ok {
			t.Errorf("missing %s navigation link: %s", set, w.Body.String())
		}
		if _, ok := body.Value[0][set+"@odata.id"]; ok {
			t.Errorf("unexpected %s entity ID annotation", set)
		}
	}
}

func TestRouter_ODataMaxVersionRejected(t *testing.T) {
	handler := newStubEntityHandler()
	r := newTestRouter(handler, nil, nil, func(http.ResponseWriter, *http.Request, string, string, bool, string) {})

	req := httptest.NewRequest(http.MethodGet, "/Products", nil)
	req.Header.Set("OData-MaxVersion", "3.0")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotAcceptable {
		t.Fatalf("expected status %d, got %d", http.StatusNotAcceptable, rec.Code)
	}
	if len(handler.calls) != 0 {
		t.Fatalf("expected no handler calls, got %v", handler.calls)
	}
}

func TestRouter_ODataMaxVersionInvalidIgnored(t *testing.T) {
	called := false
	r := NewRouter(
		func(string) (EntityHandler, bool) { return nil, false },
		func(http.ResponseWriter, *http.Request) { called = true },
		func(http.ResponseWriter, *http.Request) {},
		func(http.ResponseWriter, *http.Request) {},
		nil,
		nil,
		func(http.ResponseWriter, *http.Request, string, string, bool, string) {},
		nil,
	)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("OData-MaxVersion", "invalid")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if !called {
		t.Fatalf("expected service document handler to be called")
	}
}

func TestRouter_ODataMaxVersionAddsVaryHeader(t *testing.T) {
	tests := []struct {
		name         string
		method       string
		existingVary []string
		prefer       string
		wantMembers  map[string]int
	}{
		{
			name:        "no existing header",
			method:      http.MethodGet,
			wantMembers: map[string]int{"odata-maxversion": 1, "accept": 1, "accept-charset": 1},
		},
		{
			name:         "preserves existing member",
			method:       http.MethodGet,
			existingVary: []string{"Accept-Encoding"},
			wantMembers:  map[string]int{"accept-encoding": 1, "odata-maxversion": 1, "accept": 1, "accept-charset": 1},
		},
		{
			name:         "does not duplicate case-insensitive member",
			method:       http.MethodGet,
			existingVary: []string{"Accept-Encoding, odata-maxversion"},
			wantMembers:  map[string]int{"accept-encoding": 1, "odata-maxversion": 1, "accept": 1, "accept-charset": 1},
		},
		{
			name:         "preserves multiple header lines",
			method:       http.MethodGet,
			existingVary: []string{"Accept-Encoding", "Origin"},
			wantMembers:  map[string]int{"accept-encoding": 1, "origin": 1, "odata-maxversion": 1, "accept": 1, "accept-charset": 1},
		},
		{
			name:         "respects wildcard",
			method:       http.MethodGet,
			existingVary: []string{"*"},
			wantMembers:  map[string]int{"*": 1},
		},
		{
			name:        "adds prefer when preference can change representation",
			method:      http.MethodGet,
			prefer:      "return=minimal",
			wantMembers: map[string]int{"odata-maxversion": 1, "prefer": 1, "accept": 1, "accept-charset": 1},
		},
		{
			name:         "does not duplicate existing prefer member",
			method:       http.MethodGet,
			existingVary: []string{"Prefer"},
			prefer:       "return=minimal",
			wantMembers:  map[string]int{"odata-maxversion": 1, "prefer": 1, "accept": 1, "accept-charset": 1},
		},
		{
			name:         "prefer with wildcard leaves wildcard only",
			method:       http.MethodGet,
			existingVary: []string{"*"},
			prefer:       "return=minimal",
			wantMembers:  map[string]int{"*": 1},
		},
		{
			name:        "prefer without applied preference does not vary on prefer",
			method:      http.MethodGet,
			prefer:      "respond-async",
			wantMembers: map[string]int{"odata-maxversion": 1, "accept": 1, "accept-charset": 1},
		},
		{
			name:        "maxpagesize varies on prefer",
			method:      http.MethodGet,
			prefer:      "odata.maxpagesize=5",
			wantMembers: map[string]int{"odata-maxversion": 1, "prefer": 1, "accept": 1, "accept-charset": 1},
		},
		{
			name:        "track changes varies on prefer",
			method:      http.MethodGet,
			prefer:      "odata.track-changes",
			wantMembers: map[string]int{"odata-maxversion": 1, "prefer": 1, "accept": 1, "accept-charset": 1},
		},
		{
			name:        "include annotations varies on prefer",
			method:      http.MethodGet,
			prefer:      `odata.include-annotations="*"`,
			wantMembers: map[string]int{"odata-maxversion": 1, "prefer": 1, "accept": 1, "accept-charset": 1},
		},
		{
			name:        "omit values varies on prefer",
			method:      http.MethodGet,
			prefer:      "omit-values=nulls",
			wantMembers: map[string]int{"odata-maxversion": 1, "prefer": 1, "accept": 1, "accept-charset": 1},
		},
		{
			name:        "allow entity references does not vary on prefer by default",
			method:      http.MethodGet,
			prefer:      "odata.allow-entityreferences",
			wantMembers: map[string]int{"odata-maxversion": 1, "accept": 1, "accept-charset": 1},
		},
		{
			name:        "post return representation varies on prefer",
			method:      http.MethodPost,
			prefer:      "return=representation",
			wantMembers: map[string]int{"odata-maxversion": 1, "prefer": 1, "accept": 1, "accept-charset": 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewRouter(
				func(string) (EntityHandler, bool) { return nil, false },
				func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
				func(http.ResponseWriter, *http.Request) {},
				func(http.ResponseWriter, *http.Request) {},
				nil,
				nil,
				func(http.ResponseWriter, *http.Request, string, string, bool, string) {},
				nil,
			)
			method := tt.method
			if method == "" {
				method = http.MethodGet
			}
			req := httptest.NewRequest(method, "/", nil)
			req.Header.Set("OData-MaxVersion", "4.0")
			if tt.prefer != "" {
				req.Header.Set("Prefer", tt.prefer)
			}
			rec := httptest.NewRecorder()
			for _, value := range tt.existingVary {
				rec.Header().Add("Vary", value)
			}

			r.ServeHTTP(rec, req)

			gotMembers := make(map[string]int)
			for _, value := range rec.Header().Values("Vary") {
				for member := range strings.SplitSeq(value, ",") {
					gotMembers[strings.ToLower(strings.TrimSpace(member))]++
				}
			}
			if len(gotMembers) != len(tt.wantMembers) {
				t.Fatalf("Vary members = %v, want %v", gotMembers, tt.wantMembers)
			}
			for member, wantCount := range tt.wantMembers {
				if gotMembers[member] != wantCount {
					t.Errorf("Vary member %q count = %d, want %d", member, gotMembers[member], wantCount)
				}
			}
		})
	}
}

func TestRouter_PreferAddsVaryHeader(t *testing.T) {
	tests := []struct {
		name         string
		prefer       string
		existingVary []string
		wantMembers  map[string]int
	}{
		{
			name:        "no Prefer header",
			wantMembers: map[string]int{"odata-maxversion": 1, "accept": 1, "accept-charset": 1},
		},
		{
			name:        "Prefer return=minimal",
			prefer:      "return=minimal",
			wantMembers: map[string]int{"odata-maxversion": 1, "prefer": 1, "accept": 1, "accept-charset": 1},
		},
		{
			name:         "does not duplicate existing Prefer member",
			prefer:       "return=representation",
			existingVary: []string{"Prefer"},
			wantMembers:  map[string]int{"prefer": 1, "odata-maxversion": 1, "accept": 1, "accept-charset": 1},
		},
		{
			name:         "respects wildcard",
			prefer:       "return=minimal",
			existingVary: []string{"*"},
			wantMembers:  map[string]int{"*": 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newTestRouter(nil, nil, nil, func(http.ResponseWriter, *http.Request, string, string, bool, string) {})
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tt.prefer != "" {
				req.Header.Set("Prefer", tt.prefer)
			}
			rec := httptest.NewRecorder()
			for _, value := range tt.existingVary {
				rec.Header().Add("Vary", value)
			}

			r.ServeHTTP(rec, req)

			gotMembers := make(map[string]int)
			for _, value := range rec.Header().Values("Vary") {
				for member := range strings.SplitSeq(value, ",") {
					gotMembers[strings.ToLower(strings.TrimSpace(member))]++
				}
			}
			if len(gotMembers) != len(tt.wantMembers) {
				t.Fatalf("Vary members = %v, want %v", gotMembers, tt.wantMembers)
			}
			for member, wantCount := range tt.wantMembers {
				if gotMembers[member] != wantCount {
					t.Errorf("Vary member %q count = %d, want %d", member, gotMembers[member], wantCount)
				}
			}
		})
	}
}

func TestRouter_WriteVariantsBothVaryOnPrefer(t *testing.T) {
	r := newTestRouter(nil, nil, nil, func(http.ResponseWriter, *http.Request, string, string, bool, string) {})
	for _, prefer := range []string{"", "return=minimal"} {
		t.Run(prefer, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", nil)
			if prefer != "" {
				req.Header.Set("Prefer", prefer)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			found := false
			for _, value := range w.Header().Values("Vary") {
				for member := range strings.SplitSeq(value, ",") {
					found = found || strings.EqualFold(strings.TrimSpace(member), "Prefer")
				}
			}
			if !found {
				t.Fatalf("POST with Prefer %q has Vary %v", prefer, w.Header().Values("Vary"))
			}
		})
	}
}

func TestRouter_ActionOrFunctionMethodNotAllowed(t *testing.T) {
	r := newTestRouter(nil, nil, map[string][]*actions.FunctionDefinition{
		"TopProducts": nil,
	}, func(http.ResponseWriter, *http.Request, string, string, bool, string) {})

	req := httptest.NewRequest(http.MethodPut, "/TopProducts()", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected status %d, got %d", http.StatusMethodNotAllowed, rec.Code)
	}
}

func TestRouter_SerializeKeyMap(t *testing.T) {
	r := newTestRouter(nil, nil, nil, func(http.ResponseWriter, *http.Request, string, string, bool, string) {})

	keyString := r.serializeKeyMap(map[string]string{
		"ID":   "123",
		"Name": "alpha",
	})
	parts := strings.Split(keyString, ",")
	if len(parts) != 2 {
		t.Fatalf("expected 2 key parts, got %q", keyString)
	}

	got := map[string]bool{}
	for _, part := range parts {
		got[part] = true
	}
	if !got["ID=123"] || !got["Name='alpha'"] {
		t.Fatalf("unexpected serialized keys %q", keyString)
	}
}

func TestRouter_SetAsyncMonitorPrefix(t *testing.T) {
	r := newTestRouter(nil, nil, nil, func(http.ResponseWriter, *http.Request, string, string, bool, string) {})

	r.SetAsyncMonitor("async/jobs", nil)

	if r.asyncMonitorPrefix != "/async/jobs/" {
		t.Fatalf("expected async monitor prefix to be normalized, got %q", r.asyncMonitorPrefix)
	}
}

func TestIsValidAsyncJobID(t *testing.T) {
	cases := []struct {
		id    string
		valid bool
	}{
		{id: "abc-123_DEF", valid: true},
		{id: "", valid: false},
		{id: "has space", valid: false},
		{id: "bad*char", valid: false},
		{id: "unicode-ß", valid: false},
	}

	for _, tc := range cases {
		if got := isValidAsyncJobID(tc.id); got != tc.valid {
			t.Fatalf("isValidAsyncJobID(%q) = %v, want %v", tc.id, got, tc.valid)
		}
	}
}

func TestRouter_HeadUnboundFunction_InvokesActionInvoker(t *testing.T) {
	invoked := false
	var invokedMethod string
	invoker := func(w http.ResponseWriter, req *http.Request, name, key string, isBound bool, entitySet string) {
		invoked = true
		invokedMethod = req.Method
	}

	r := newTestRouter(nil, nil, map[string][]*actions.FunctionDefinition{
		"TopProducts": nil,
	}, invoker)

	req := httptest.NewRequest(http.MethodHead, "/TopProducts()", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if !invoked {
		t.Fatal("expected action invoker to be called for HEAD request on unbound function")
	}
	if invokedMethod != http.MethodHead {
		t.Fatalf("expected method HEAD forwarded to invoker, got %q", invokedMethod)
	}
}

func TestRouter_GetUnboundParameterlessFunction_NoParens_401Invokes(t *testing.T) {
	invoked := false
	invoker := func(_ http.ResponseWriter, _ *http.Request, name, key string, isBound bool, entitySet string) {
		invoked = true
		if name != "TopProducts" || key != "" || isBound || entitySet != "" {
			t.Fatalf("unexpected invocation parameters: name=%s key=%s bound=%v set=%s", name, key, isBound, entitySet)
		}
	}

	r := newTestRouter(nil, nil, map[string][]*actions.FunctionDefinition{
		"TopProducts": []*actions.FunctionDefinition{
			{Name: "TopProducts", IsBound: false, Parameters: nil},
		},
	}, invoker)

	req := httptest.NewRequest(http.MethodGet, "/TopProducts", nil)
	req.Header.Set("OData-MaxVersion", "4.01")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if !invoked {
		t.Fatal("expected action invoker to be called for OData 4.01 shorthand function call")
	}
}

func TestRouter_GetUnboundParameterlessFunction_NoParens_40Accepted(t *testing.T) {
	invoked := false
	r := newTestRouter(nil, nil, map[string][]*actions.FunctionDefinition{
		"TopProducts": []*actions.FunctionDefinition{
			{Name: "TopProducts", IsBound: false, Parameters: nil},
		},
	}, func(http.ResponseWriter, *http.Request, string, string, bool, string) {
		invoked = true
	})

	req := httptest.NewRequest(http.MethodGet, "/TopProducts", nil)
	req.Header.Set("OData-MaxVersion", "4.0")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if !invoked {
		t.Fatal("expected action invoker to be called for an OData 4.0 response shorthand function call")
	}
}

func TestRouter_GetUnboundFunction_NoParensWithFunctionParams_NotInvoked(t *testing.T) {
	invoked := false
	r := newTestRouter(nil, nil, map[string][]*actions.FunctionDefinition{
		"TopProducts": []*actions.FunctionDefinition{
			{Name: "TopProducts", IsBound: false, Parameters: []actions.ParameterDefinition{{Name: "count", Required: true}}},
		},
	}, func(http.ResponseWriter, *http.Request, string, string, bool, string) {
		invoked = true
	})

	req := httptest.NewRequest(http.MethodGet, "/TopProducts?count=3", nil)
	req.Header.Set("OData-MaxVersion", "4.01")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if invoked {
		t.Fatal("expected shorthand invocation without parentheses not to invoke function with explicit parameters")
	}
}

func TestRouter_StreamPropertyRefRejected(t *testing.T) {
	handler := newStubEntityHandler()
	handler.streamProps["Photo"] = true
	r := newTestRouter(handler, nil, nil, func(http.ResponseWriter, *http.Request, string, string, bool, string) {})

	req := httptest.NewRequest(http.MethodGet, "/Products(1)/Photo/$ref", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d", http.StatusBadRequest, rec.Code)
	}
}

// TestRouter_KeyAsSegments_Entity verifies that /Products/1 routes to HandleEntity under OData 4.01.
func TestRouter_KeyAsSegments_Entity(t *testing.T) {
	handler := newStubEntityHandler()
	r := newTestRouter(handler, nil, nil, func(http.ResponseWriter, *http.Request, string, string, bool, string) {})

	req := httptest.NewRequest(http.MethodGet, "/Products/1", nil)
	req.Header.Set("OData-MaxVersion", "4.01")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if len(handler.calls) != 1 || handler.calls[0] != "entity:1" {
		t.Fatalf("expected entity:1 call, got %v", handler.calls)
	}
}

// TestRouter_KeyAsSegments_NavigationProperty verifies that /Products/1/Category routes to
// HandleNavigationProperty when "Category" is a known navigation property.
func TestRouter_KeyAsSegments_NavigationProperty(t *testing.T) {
	handler := newStubEntityHandler()
	handler.navigationProps["Category"] = true
	r := newTestRouter(handler, nil, nil, func(http.ResponseWriter, *http.Request, string, string, bool, string) {})

	req := httptest.NewRequest(http.MethodGet, "/Products/1/Category", nil)
	req.Header.Set("OData-MaxVersion", "4.01")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if len(handler.calls) != 1 || handler.calls[0] != "navigation:1:Category:false" {
		t.Fatalf("expected navigation:1:Category:false call, got %v", handler.calls)
	}
}

// TestRouter_KeyAsSegments_StructuralProperty verifies that /Products/1/Name routes to
// HandleStructuralProperty when "Name" is a known structural property.
func TestRouter_KeyAsSegments_StructuralProperty(t *testing.T) {
	handler := newStubEntityHandler()
	handler.structuralProps["Name"] = true
	r := newTestRouter(handler, nil, nil, func(http.ResponseWriter, *http.Request, string, string, bool, string) {})

	req := httptest.NewRequest(http.MethodGet, "/Products/1/Name", nil)
	req.Header.Set("OData-MaxVersion", "4.01")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if len(handler.calls) != 1 || handler.calls[0] != "struct:1:Name:false" {
		t.Fatalf("expected struct:1:Name:false call, got %v", handler.calls)
	}
}

// TestRouter_KeyAsSegments_Ref verifies that /Products/1/$ref routes to HandleEntityRef.
func TestRouter_KeyAsSegments_Ref(t *testing.T) {
	handler := newStubEntityHandler()
	r := newTestRouter(handler, nil, nil, func(http.ResponseWriter, *http.Request, string, string, bool, string) {})

	req := httptest.NewRequest(http.MethodGet, "/Products/1/$ref", nil)
	req.Header.Set("OData-MaxVersion", "4.01")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if len(handler.calls) != 1 || handler.calls[0] != "entityref:1" {
		t.Fatalf("expected entityref:1 call, got %v", handler.calls)
	}
}

// TestRouter_KeyAsSegments_Active40 verifies that /Products/1 remains valid
// request syntax when OData-MaxVersion negotiates a 4.0 response.
func TestRouter_KeyAsSegments_Active40(t *testing.T) {
	handler := newStubEntityHandler()
	r := newTestRouter(handler, nil, nil, func(http.ResponseWriter, *http.Request, string, string, bool, string) {})

	req := httptest.NewRequest(http.MethodGet, "/Products/1", nil)
	req.Header.Set("OData-MaxVersion", "4.0")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if len(handler.calls) != 1 || handler.calls[0] != "entity:1" {
		t.Fatalf("expected entity:1 call under OData 4.0 response negotiation, got %v", handler.calls)
	}
}

// TestRouter_KeyAsSegments_CollectionFunctionNotTreatedAsKey verifies that
// /Products/GetAveragePrice() invokes the collection-bound function in 4.01 mode
// instead of interpreting "GetAveragePrice()" as a key segment.
func TestRouter_KeyAsSegments_CollectionFunctionNotTreatedAsKey(t *testing.T) {
	handler := newStubEntityHandler()
	invoked := false
	r := newTestRouter(handler, nil, map[string][]*actions.FunctionDefinition{"GetAveragePrice": nil},
		func(_ http.ResponseWriter, _ *http.Request, name, key string, isBound bool, entitySet string) {
			invoked = true
			if name != "GetAveragePrice" || key != "" || !isBound || entitySet != "Products" {
				t.Fatalf("unexpected invocation parameters: name=%s key=%s bound=%v set=%s", name, key, isBound, entitySet)
			}
		})

	req := httptest.NewRequest(http.MethodGet, "/Products/GetAveragePrice()", nil)
	req.Header.Set("OData-MaxVersion", "4.01")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if !invoked {
		t.Fatalf("expected collection-bound function invocation")
	}
	if len(handler.calls) != 0 {
		t.Fatalf("expected no entity handler calls, got %v", handler.calls)
	}
}

// TestRouter_KeyAsSegments_CollectionActionNotTreatedAsKey verifies that
// /Products/MarkAllAsReviewed invokes the collection-bound action in 4.01 mode
// instead of interpreting "MarkAllAsReviewed" as a key segment.
func TestRouter_KeyAsSegments_CollectionActionNotTreatedAsKey(t *testing.T) {
	handler := newStubEntityHandler()
	invoked := false
	r := newTestRouter(handler, map[string][]*actions.ActionDefinition{"MarkAllAsReviewed": nil}, nil,
		func(_ http.ResponseWriter, _ *http.Request, name, key string, isBound bool, entitySet string) {
			invoked = true
			if name != "MarkAllAsReviewed" || key != "" || !isBound || entitySet != "Products" {
				t.Fatalf("unexpected invocation parameters: name=%s key=%s bound=%v set=%s", name, key, isBound, entitySet)
			}
		})

	req := httptest.NewRequest(http.MethodPost, "/Products/MarkAllAsReviewed", nil)
	req.Header.Set("OData-MaxVersion", "4.01")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if !invoked {
		t.Fatalf("expected collection-bound action invocation")
	}
	if len(handler.calls) != 0 {
		t.Fatalf("expected no entity handler calls, got %v", handler.calls)
	}
}

// TestRouter_KeyAsSegments_KnownPropertyNotTreatedAsKey verifies that a segment matching a
// navigation property name is never treated as a key (even in 4.01 mode).
func TestRouter_KeyAsSegments_KnownPropertyNotTreatedAsKey(t *testing.T) {
	handler := newStubEntityHandler()
	handler.navigationProps["Details"] = true
	r := newTestRouter(handler, nil, nil, func(http.ResponseWriter, *http.Request, string, string, bool, string) {})

	// /Products/Details should be treated as collection operation (action/function or property error),
	// not as an entity with key "Details"
	req := httptest.NewRequest(http.MethodGet, "/Products/Details", nil)
	req.Header.Set("OData-MaxVersion", "4.01")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	// Without a key, attempting a navigation property lookup on a collection should yield an error
	if rec.Code == http.StatusOK {
		t.Fatalf("expected error status, got 200 – known property should not be treated as key")
	}
	if len(handler.calls) != 0 {
		t.Fatalf("expected no handler calls (property on collection is invalid), got %v", handler.calls)
	}
}

// TestRouter_KeyAsSegments_Singleton verifies that singletons are unaffected by key-as-segments.
func TestRouter_KeyAsSegments_Singleton(t *testing.T) {
	handler := newStubEntityHandler()
	handler.isSingleton = true
	r := newTestRouter(handler, nil, nil, func(http.ResponseWriter, *http.Request, string, string, bool, string) {})

	// /Me/1 should not treat "1" as a key for a singleton
	req := httptest.NewRequest(http.MethodGet, "/Me/1", nil)
	req.Header.Set("OData-MaxVersion", "4.01")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	// Singletons should not apply key-as-segments; "1" is not a property → 404
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected status 404 for singleton with unknown segment, got %d", rec.Code)
	}
}

// TestResolveKeyAsSegment_NoRemainingSegments checks that the key is extracted
// and all property fields are cleared when no segments follow the key.
func TestResolveKeyAsSegment_NoRemainingSegments(t *testing.T) {
	from := &response.ODataURLComponents{
		EntitySet:          "Products",
		NavigationProperty: "42",
		PropertySegments:   []string{"42"},
		PropertyPath:       "42",
		EntityKeyMap:       map[string]string{},
	}
	got := resolveKeyAsSegment(from)

	if got.EntityKey != "42" {
		t.Errorf("EntityKey = %q, want %q", got.EntityKey, "42")
	}
	if got.NavigationProperty != "" {
		t.Errorf("NavigationProperty = %q, want empty", got.NavigationProperty)
	}
	if len(got.PropertySegments) != 0 {
		t.Errorf("PropertySegments = %v, want nil/empty", got.PropertySegments)
	}
}

// TestResolveKeyAsSegment_WithPropertySegment checks that segments after the key are preserved.
func TestResolveKeyAsSegment_WithPropertySegment(t *testing.T) {
	from := &response.ODataURLComponents{
		EntitySet:          "Products",
		NavigationProperty: "42",
		PropertySegments:   []string{"42", "Name"},
		PropertyPath:       "42/Name",
		EntityKeyMap:       map[string]string{},
	}
	got := resolveKeyAsSegment(from)

	if got.EntityKey != "42" {
		t.Errorf("EntityKey = %q, want %q", got.EntityKey, "42")
	}
	if got.NavigationProperty != "Name" {
		t.Errorf("NavigationProperty = %q, want %q", got.NavigationProperty, "Name")
	}
	if len(got.PropertySegments) != 1 || got.PropertySegments[0] != "Name" {
		t.Errorf("PropertySegments = %v, want [Name]", got.PropertySegments)
	}
	if got.PropertyPath != "Name" {
		t.Errorf("PropertyPath = %q, want %q", got.PropertyPath, "Name")
	}
}

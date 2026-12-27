package odata_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
)

// A configurable Go hook and snapshot cannot be installed by the generic
// compliance runner. Exercise the public service API with disposable fixtures.
type CollectionSelectHookCase struct {
	ID     int                 `json:"ID" gorm:"primaryKey" odata:"key"`
	Labels databaseStringArray `json:"Labels"`
}

func (CollectionSelectHookCase) ODataAfterReadCollectionGeneric(_ context.Context, r *http.Request, _ *odata.QueryOptions, data interface{}) (interface{}, error) {
	rows, ok := data.([]CollectionSelectHookCase)
	if !ok {
		return nil, fmt.Errorf("expected typed collection before response projection, got %T", data)
	}
	switch r.Header.Get("X-Fixture-View") {
	case "redacted":
		out := make([]map[string]interface{}, len(rows))
		for i, row := range rows {
			out[i] = map[string]interface{}{"ID": row.ID}
		}
		return out, nil
	case "replaced":
		out := append([]CollectionSelectHookCase(nil), rows...)
		for i := range out {
			out[i].Labels = databaseStringArray{"visible"}
		}
		return out, nil
	default:
		return nil, nil
	}
}
func (CollectionSelectHookCase) ODataAfterReadEntityGeneric(_ context.Context, r *http.Request, _ *odata.QueryOptions, data interface{}) (interface{}, error) {
	row, ok := data.(*CollectionSelectHookCase)
	if !ok {
		return nil, fmt.Errorf("expected typed entity, got %T", data)
	}
	switch r.Header.Get("X-Fixture-View") {
	case "redacted":
		return map[string]interface{}{"ID": row.ID}, nil
	case "replaced":
		return &CollectionSelectHookCase{ID: row.ID, Labels: databaseStringArray{"visible"}}, nil
	default:
		return nil, nil
	}
}

func TestStructuralCollectionSelectRespectsReadHooksAndDoesNotMutateSnapshot(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached=%t", cached), func(t *testing.T) {
			db := openAuthorizationDB(t, sqlite.Open(":memory:"))
			if err := db.AutoMigrate(&CollectionSelectHookCase{}); err != nil {
				t.Fatal(err)
			}
			fixture := CollectionSelectHookCase{ID: 1, Labels: databaseStringArray{"zeta", "alpha", "beta"}}
			if err := db.Create(&fixture).Error; err != nil {
				t.Fatal(err)
			}
			svc, err := odata.NewService(db)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = svc.Close() })
			if cached {
				err = svc.RegisterEntity(&CollectionSelectHookCase{}, odata.EntityCacheConfig{Level: odata.CacheLevelFull, TTL: time.Minute})
			} else {
				err = svc.RegisterEntity(&CollectionSelectHookCase{})
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, version := range []string{"4.01", "4.02"} {
				read := func(single bool, expr, view string) map[string]interface{} {
					t.Helper()
					path := "/CollectionSelectHookCases"
					if single {
						path += "(1)"
					}
					path += "?$select=" + url.QueryEscape(expr)
					w := authorizationRequest(svc, http.MethodGet, path, "", map[string]string{"OData-Version": version, "OData-MaxVersion": version, "X-Fixture-View": view})
					var body map[string]interface{}
					if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
						t.Fatalf("%s %s: %d %s", path, view, w.Code, w.Body)
					}
					if single {
						return body
					}
					rows, ok := body["value"].([]interface{})
					if !ok || len(rows) != 1 {
						t.Fatalf("invalid rows: %v", body)
					}
					return rows[0].(map[string]interface{})
				}
				for _, single := range []bool{false, true} {
					baseline := read(single, "Labels", "")
					if !reflect.DeepEqual(baseline["Labels"], []interface{}{"zeta", "alpha", "beta"}) {
						t.Fatalf("unexpected baseline %v", baseline)
					}
					expr := "Labels($orderby=$it asc;$top=1;$count=true)"
					normal := read(single, expr, "")
					if !reflect.DeepEqual(normal["Labels"], []interface{}{"alpha"}) || normal["Labels@odata.count"] != float64(3) {
						t.Fatalf("wrong page %v", normal)
					}
					replaced := read(single, expr, "replaced")
					if !reflect.DeepEqual(replaced["Labels"], []interface{}{"visible"}) || replaced["Labels@odata.count"] != float64(1) {
						t.Fatalf("wrong replacement page/count %v", replaced)
					}
					redacted := read(single, expr, "redacted")
					if _, ok := redacted["Labels"]; ok {
						t.Fatalf("redacted property leaked %v", redacted)
					}
					if _, ok := redacted["Labels@odata.count"]; ok {
						t.Fatalf("redacted count leaked %v", redacted)
					}
					filteredExpr := "Labels($filter=$it ne 'zeta';$search=alpha OR visible;$top=1;$count=true)"
					filtered := read(single, filteredExpr, "")
					if !reflect.DeepEqual(filtered["Labels"], []interface{}{"alpha"}) || filtered["Labels@odata.count"] != float64(1) {
						t.Fatalf("wrong filtered page %v", filtered)
					}
					filteredReplacement := read(single, filteredExpr, "replaced")
					if !reflect.DeepEqual(filteredReplacement["Labels"], []interface{}{"visible"}) || filteredReplacement["Labels@odata.count"] != float64(1) {
						t.Fatalf("property predicate did not use authorized replacement %v", filteredReplacement)
					}
					filteredRedacted := read(single, filteredExpr, "redacted")
					if _, ok := filteredRedacted["Labels"]; ok {
						t.Fatalf("redacted property leaked %v", filteredRedacted)
					}
					if _, ok := filteredRedacted["Labels@odata.count"]; ok {
						t.Fatalf("redacted count leaked %v", filteredRedacted)
					}
					if version == "4.02" {
						countOnly := read(single, "Labels/$count($filter=$it ne 'zeta')", "")
						if _, ok := countOnly["Labels"]; ok || countOnly["Labels@odata.count"] != float64(2) {
							t.Fatalf("invalid count-only response %v", countOnly)
						}
						replacementCount := read(single, "Labels/$count", "replaced")
						if _, ok := replacementCount["Labels"]; ok || replacementCount["Labels@odata.count"] != float64(1) {
							t.Fatalf("invalid replacement count-only response %v", replacementCount)
						}
						redactedCount := read(single, "Labels/$count", "redacted")
						if _, ok := redactedCount["Labels"]; ok {
							t.Fatalf("redacted property leaked %v", redactedCount)
						}
						if _, ok := redactedCount["Labels@odata.count"]; ok {
							t.Fatalf("redacted count leaked %v", redactedCount)
						}
					}
					final := read(single, "Labels", "")
					if !reflect.DeepEqual(final["Labels"], baseline["Labels"]) {
						t.Fatalf("projection mutated stored/snapshot collection %v", final)
					}
				}
			}
		})
	}
}

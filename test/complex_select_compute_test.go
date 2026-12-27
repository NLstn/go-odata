package odata_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
)

// A generic compliance service cannot install the application's read hooks
// or switch cache strategies. Exercise those through the public Go API.
type ComplexComputeMeasurement struct {
	Length float64 `json:"Length"`
	Width  float64 `json:"Width"`
}
type ComplexSelectHookCase struct {
	ID          int                        `json:"ID" gorm:"primaryKey" odata:"key"`
	Measurement *ComplexComputeMeasurement `json:"Measurement" gorm:"embedded;embeddedPrefix:measurement_"`
}

func complexHookView(r *http.Request, row ComplexSelectHookCase) interface{} {
	switch r.Header.Get("X-Fixture-View") {
	case "missing-member":
		return map[string]interface{}{"ID": row.ID, "Measurement": map[string]interface{}{"Width": 2.0}}
	case "missing-complex":
		return map[string]interface{}{"ID": row.ID}
	case "null-complex":
		return map[string]interface{}{"ID": row.ID, "Measurement": nil}
	case "replaced":
		return map[string]interface{}{"ID": row.ID, "Measurement": map[string]interface{}{"Length": 3.0, "Width": 4.0}}
	}
	return nil
}
func (ComplexSelectHookCase) ODataAfterReadEntityGeneric(_ context.Context, r *http.Request, _ *odata.QueryOptions, data interface{}) (interface{}, error) {
	row, ok := data.(*ComplexSelectHookCase)
	if !ok {
		return nil, fmt.Errorf("expected typed source, got %T", data)
	}
	return complexHookView(r, *row), nil
}
func (ComplexSelectHookCase) ODataAfterReadCollectionGeneric(_ context.Context, r *http.Request, _ *odata.QueryOptions, data interface{}) (interface{}, error) {
	rows, ok := data.([]ComplexSelectHookCase)
	if !ok {
		return nil, fmt.Errorf("expected typed source rows, got %T", data)
	}
	if r.Header.Get("X-Fixture-View") == "" {
		return nil, nil
	}
	out := make([]map[string]interface{}, len(rows))
	for i, row := range rows {
		out[i] = complexHookView(r, row).(map[string]interface{})
	}
	return out, nil
}

func TestComplexSelectComputeUsesAuthorizedMaterializedValues(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached=%t", cached), func(t *testing.T) {
			db := openAuthorizationDB(t, sqlite.Open(":memory:"))
			if err := db.AutoMigrate(&ComplexSelectHookCase{}); err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&ComplexSelectHookCase{ID: 1, Measurement: &ComplexComputeMeasurement{Length: 5, Width: 2}}).Error; err != nil {
				t.Fatal(err)
			}
			svc, err := odata.NewService(db)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = svc.Close() })
			if cached {
				err = svc.RegisterEntity(&ComplexSelectHookCase{}, odata.EntityCacheConfig{Level: odata.CacheLevelFull, TTL: time.Minute})
			} else {
				err = svc.RegisterEntity(&ComplexSelectHookCase{})
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, version := range []string{"4.01", "4.02"} {
				for _, single := range []bool{false, true} {
					path := "/ComplexSelectHookCases"
					if single {
						path += "(1)"
					}
					read := func(expr, view string) map[string]interface{} {
						t.Helper()
						w := authorizationRequest(svc, http.MethodGet, path+"?$select="+url.QueryEscape(expr), "", map[string]string{"OData-Version": version, "OData-MaxVersion": version, "X-Fixture-View": view})
						var obj map[string]interface{}
						if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &obj) != nil {
							t.Fatalf("invalid result: %d %s", w.Code, w.Body)
						}
						if !single {
							obj = obj["value"].([]interface{})[0].(map[string]interface{})
						}
						return obj
					}
					expr := "Measurement($compute=Length mul Width as Area;$select=Area)"
					normal := read(expr, "")["Measurement"].(map[string]interface{})
					if normal["Area"] != float64(10) {
						t.Fatalf("wrong computed area %v", normal)
					}
					missing := read(expr, "missing-member")["Measurement"].(map[string]interface{})
					if _, ok := missing["Area"]; ok {
						t.Fatalf("unavailable dependency produced an alias %v", missing)
					}
					if _, ok := read(expr, "missing-complex")["Measurement"]; ok {
						t.Fatal("missing complex value was reintroduced")
					}
					if v, ok := read(expr, "null-complex")["Measurement"]; !ok || v != nil {
						t.Fatal("null complex replacement changed")
					}
					replacement := read(expr, "replaced")["Measurement"].(map[string]interface{})
					if replacement["Area"] != float64(12) {
						t.Fatalf("wrong computed replacement %v", replacement)
					}
					final := read("Measurement", "")["Measurement"].(map[string]interface{})
					if final["Length"] != float64(5) || final["Width"] != float64(2) {
						t.Fatalf("mutated source snapshot %v", final)
					}
					if _, ok := final["Area"]; ok {
						t.Fatalf("computed alias persisted %v", final)
					}
				}
			}
		})
	}
}

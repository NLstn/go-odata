package odata_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
)

// The generic compliance runner cannot install application-owned read hooks
// or custom storage column mappings. Exercise both through the public API.
type NullableComplexProjectionValue struct {
	Count   *int64  `json:"Count"`
	Size    float64 `json:"Size" gorm:"column:physical_size"`
	Ignored string  `json:"-" gorm:"-"`
}
type NullableComplexProjectionEntity struct {
	ID      int                             `json:"ID" gorm:"primaryKey" odata:"key"`
	Reading *NullableComplexProjectionValue `json:"Reading" gorm:"embedded;embeddedPrefix:reading_"`
}

func (NullableComplexProjectionEntity) ODataAfterReadEntityGeneric(_ context.Context, r *http.Request, _ *odata.QueryOptions, data interface{}) (interface{}, error) {
	row, ok := data.(*NullableComplexProjectionEntity)
	if !ok {
		return nil, fmt.Errorf("unexpected source type %T", data)
	}
	if row.ID == 1 && row.Reading != nil {
		return nil, fmt.Errorf("read hook received a fabricated embedded object")
	}
	if r.Header.Get("X-Fixture-View") == "redacted" {
		return map[string]interface{}{"ID": row.ID}, nil
	}
	return nil, nil
}
func (NullableComplexProjectionEntity) ODataAfterReadCollectionGeneric(_ context.Context, r *http.Request, _ *odata.QueryOptions, data interface{}) (interface{}, error) {
	// Flat selection preserves typed rows; complex member projection
	// uses maps. Both are legitimate public hook representations.
	switch rows := data.(type) {
	case []NullableComplexProjectionEntity:
		for _, row := range rows {
			if row.ID == 1 && row.Reading != nil {
				return nil, fmt.Errorf("collection hook received fabricated object")
			}
		}
		if r.Header.Get("X-Fixture-View") == "redacted" {
			out := make([]map[string]interface{}, len(rows))
			for i, row := range rows {
				out[i] = map[string]interface{}{"ID": row.ID}
			}
			return out, nil
		}
	case []map[string]interface{}:
		// Redaction and projection behavior is checked in the response.
		if r.Header.Get("X-Fixture-View") == "redacted" {
			out := make([]map[string]interface{}, len(rows))
			for i, row := range rows {
				out[i] = map[string]interface{}{"ID": row["ID"]}
			}
			return out, nil
		}
	default:
		return nil, fmt.Errorf("unexpected source type %T", data)
	}
	return nil, nil
}

func TestNullableComplexNativeProjectionAndReadHooks(t *testing.T) {
	db := openAuthorizationDB(t, sqlite.Open(":memory:"))
	if err := db.AutoMigrate(&NullableComplexProjectionEntity{}); err != nil {
		t.Fatal(err)
	}
	for _, row := range []NullableComplexProjectionEntity{{ID: 1}, {ID: 2, Reading: &NullableComplexProjectionValue{Size: 5}}, {ID: 3, Reading: &NullableComplexProjectionValue{}}} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	svc, err := odata.NewService(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if err = svc.RegisterEntity(&NullableComplexProjectionEntity{}); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"4.0", "4.01", "4.02"} {
		for _, single := range []bool{false, true} {
			for _, selection := range []string{"Reading", "Reading/Count"} {
				for id := 1; id <= 3; id++ {
					path := "/NullableComplexProjectionEntities"
					params := url.Values{"$select": {selection}}
					if single {
						path += fmt.Sprintf("(%d)", id)
					} else {
						params.Set("$filter", fmt.Sprintf("ID eq %d", id))
					}
					read := func(view string) map[string]interface{} {
						t.Helper()
						w := authorizationRequest(svc, http.MethodGet, path+"?"+params.Encode(), "", map[string]string{"OData-Version": version, "OData-MaxVersion": version, "X-Fixture-View": view})
						var obj map[string]interface{}
						if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &obj) != nil {
							t.Fatalf("%s %s: %d %s", path, selection, w.Code, w.Body)
						}
						if !single {
							obj = obj["value"].([]interface{})[0].(map[string]interface{})
						}
						return obj
					}
					obj := read("")
					reading, present := obj["Reading"]
					if id == 1 {
						if !present || reading != nil {
							t.Fatalf("absent root fabricated: %v", obj)
						}
					} else {
						val, ok := reading.(map[string]interface{})
						n, hasCount := val["Count"]
						if !ok || !hasCount || n != nil {
							t.Fatalf("present nullable member lost: %v", obj)
						}
					}
					if _, ok := read("redacted")["Reading"]; ok {
						t.Fatal("read-hook redaction was lost")
					}
				}
			}
		}
	}
}

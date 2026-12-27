package odata_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
)

type ExpandedSelectHookParent struct {
	ID    int                      `json:"ID" gorm:"primaryKey" odata:"key"`
	Items []ExpandedSelectHookItem `json:"Items" gorm:"foreignKey:ParentID"`
}
type ExpandedSelectHookItem struct {
	ID       int                            `json:"ID" gorm:"primaryKey" odata:"key"`
	ParentID int                            `json:"ParentID"`
	Reading  NullableComplexProjectionValue `json:"Reading" gorm:"embedded;embeddedPrefix:reading_"`
}

// Only the application can install a hook that replaces a child with an
// already-redacted map. Verify projection of that authorized representation,
// rather than re-reading the original storage values or manufacturing zeros.
func (ExpandedSelectHookParent) ODataAfterReadEntityGeneric(_ context.Context, r *http.Request, _ *odata.QueryOptions, data interface{}) (interface{}, error) {
	if r.Header.Get("X-Fixture-View") != "redacted" {
		return nil, nil
	}
	return map[string]interface{}{"ID": 1, "Items": []map[string]interface{}{{"ID": 2, "Reading": map[string]interface{}{"Count": nil}}}}, nil
}

func (ExpandedSelectHookParent) ODataAfterReadCollectionGeneric(_ context.Context, r *http.Request, _ *odata.QueryOptions, data interface{}) (interface{}, error) {
	if r.Header.Get("X-Fixture-View") != "redacted" {
		return nil, nil
	}
	return []map[string]interface{}{{"ID": 1, "Items": []map[string]interface{}{{"ID": 2, "Reading": map[string]interface{}{"Count": nil}}}}}, nil
}

func TestExpandedSelectPreservesHookProjection(t *testing.T) {
	db := openAuthorizationDB(t, sqlite.Open(":memory:"))
	if err := db.AutoMigrate(&ExpandedSelectHookParent{}, &ExpandedSelectHookItem{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&ExpandedSelectHookParent{ID: 1, Items: []ExpandedSelectHookItem{{ID: 2, Reading: NullableComplexProjectionValue{Size: 5}}}}).Error; err != nil {
		t.Fatal(err)
	}
	svc, err := odata.NewService(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if err = svc.RegisterEntity(&ExpandedSelectHookParent{}); err != nil {
		t.Fatal(err)
	}
	if err = svc.RegisterEntity(&ExpandedSelectHookItem{}); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"4.0", "4.01", "4.02"} {
		for _, single := range []bool{false, true} {
			for _, parentSelect := range []bool{false, true} {
				for _, selection := range []string{"Reading/Size,Reading/Count", "*"} {
					path := "/ExpandedSelectHookParents"
					if single {
						path += "(1)"
					}
					params := url.Values{"$expand": {"Items($select=" + selection + ")"}}
					if parentSelect {
						params.Set("$select", "ID")
					}
					for _, view := range []string{"", "redacted", ""} {
						w := authorizationRequest(svc, http.MethodGet, path+"?"+params.Encode(), "", map[string]string{"OData-Version": version, "OData-MaxVersion": version, "X-Fixture-View": view})
						var obj map[string]interface{}
						if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &obj) != nil {
							t.Fatalf("%s: %d %s", path, w.Code, w.Body)
						}
						if !single {
							obj = obj["value"].([]interface{})[0].(map[string]interface{})
						}
						items, ok := obj["Items"].([]interface{})
						if !ok || len(items) != 1 {
							t.Fatalf("missing expanded item: %v", obj)
						}
						child, ok := items[0].(map[string]interface{})
						if !ok {
							t.Fatalf("invalid expanded item: %v", items[0])
						}
						reading, ok := child["Reading"].(map[string]interface{})
						if !ok {
							t.Fatalf("missing projected complex value: %v", child)
						}
						size, present := reading["Size"]
						if view == "redacted" {
							if present {
								t.Fatalf("reintroduced redacted Size: %v", reading)
							}
						} else if !present || size != float64(5) {
							t.Fatalf("stored Size was lost: %v", reading)
						}
						if count, ok := reading["Count"]; !ok || count != nil {
							t.Fatalf("present null member lost: %v", reading)
						}
					}
				}
			}
		}
	}
}

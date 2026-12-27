package odata_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
)

type ExpandedOptionParent struct {
	ID    int                  `json:"ID" gorm:"primaryKey" odata:"key"`
	Items []ExpandedOptionItem `json:"Items" gorm:"foreignKey:ParentID"`
}
type ExpandedOptionItem struct {
	ID       int                            `json:"ID" gorm:"primaryKey" odata:"key"`
	ParentID int                            `json:"ParentID"`
	Labels   databaseStringArray            `json:"Labels"`
	Reading  NullableComplexProjectionValue `json:"Reading" gorm:"embedded;embeddedPrefix:reading_"`
	Parent   *ExpandedOptionParent          `json:"Parent" gorm:"foreignKey:ParentID"`
}
type expandedOptionFixtureKey struct{}

func (ExpandedOptionParent) ODataAfterReadEntityGeneric(ctx context.Context, r *http.Request, _ *odata.QueryOptions, data interface{}) (interface{}, error) {
	if replacement, ok := r.Context().Value(expandedOptionFixtureKey{}).(map[string]interface{}); ok {
		return replacement, nil
	}
	return nil, nil
}
func (ExpandedOptionParent) ODataAfterReadCollectionGeneric(ctx context.Context, r *http.Request, _ *odata.QueryOptions, data interface{}) (interface{}, error) {
	if replacement, ok := r.Context().Value(expandedOptionFixtureKey{}).(map[string]interface{}); ok {
		return []map[string]interface{}{replacement}, nil
	}
	return nil, nil
}

// The portable reference service cannot install app-defined redaction hooks
// or configure a snapshot. Verify the actual response and source ownership
// through the public Go API, with and without a cached parent.
func TestExpandedPropertyOptionsRespectAuthorizedValues(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached=%t", cached), func(t *testing.T) {
			db := openAuthorizationDB(t, sqlite.Open(":memory:"))
			if err := db.AutoMigrate(&ExpandedOptionParent{}, &ExpandedOptionItem{}); err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&ExpandedOptionParent{ID: 1, Items: []ExpandedOptionItem{{ID: 2, Labels: databaseStringArray{"zeta", "alpha", "beta"}, Reading: NullableComplexProjectionValue{Size: 5}}}}).Error; err != nil {
				t.Fatal(err)
			}
			svc, err := odata.NewService(db)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = svc.Close() })
			if cached {
				err = svc.RegisterEntity(&ExpandedOptionParent{}, odata.EntityCacheConfig{Level: odata.CacheLevelFull, TTL: time.Minute})
			} else {
				err = svc.RegisterEntity(&ExpandedOptionParent{})
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = svc.RegisterEntity(&ExpandedOptionItem{}); err != nil {
				t.Fatal(err)
			}
			for _, version := range []string{"4.01", "4.02"} {
				for _, single := range []bool{false, true} {
					for _, parentSelect := range []bool{false, true} {
						path := "/ExpandedOptionParents"
						if single {
							path += "(1)"
						}
						read := func(selection string, replacement map[string]interface{}) map[string]interface{} {
							t.Helper()
							params := url.Values{"$expand": {"Items($select=" + selection + ")"}}
							if parentSelect {
								params.Set("$select", "ID")
							}
							req := httptest.NewRequest(http.MethodGet, path+"?"+params.Encode(), nil)
							req.Header.Set("OData-Version", version)
							req.Header.Set("OData-MaxVersion", version)
							if replacement != nil {
								req = req.WithContext(context.WithValue(req.Context(), expandedOptionFixtureKey{}, replacement))
							}
							w := httptest.NewRecorder()
							svc.ServeHTTP(w, req)
							var obj map[string]interface{}
							if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &obj) != nil {
								t.Fatalf("%s: %d %s", path, w.Code, w.Body)
							}
							if !single {
								obj = obj["value"].([]interface{})[0].(map[string]interface{})
							}
							children, ok := obj["Items"].([]interface{})
							if !ok || len(children) != 1 {
								t.Fatalf("missing child: %v", obj)
							}
							return children[0].(map[string]interface{})
						}
						expr := "Labels($orderby=$it;$top=1;$count=true),Reading($compute=Size mul 2 as Twice;$select=Twice,Count)"
						normal := read(expr, nil)
						if !reflect.DeepEqual(normal["Labels"], []interface{}{"alpha"}) || normal["Labels@odata.count"] != float64(3) {
							t.Fatalf("wrong page: %v", normal)
						}
						if reading, ok := normal["Reading"].(map[string]interface{}); !ok || reading["Twice"] != float64(10) {
							t.Fatalf("wrong compute: %v", normal)
						}
						// Hooks can remove the collection and an operand. Do not recover
						// either from storage or synthesize the count or a computed value.
						redacted := map[string]interface{}{"ID": 1, "Items": []map[string]interface{}{{"ID": 2, "Reading": map[string]interface{}{"Count": nil}}}}
						got := read(expr, redacted)
						if _, present := got["Labels"]; present {
							t.Fatalf("redacted Labels was reintroduced")
						}
						if _, present := got["Labels@odata.count"]; present {
							t.Fatalf("count revealed a missing property")
						}
						reading, ok := got["Reading"].(map[string]interface{})
						if !ok {
							t.Fatalf("missing visible Reading")
						}
						if _, present := reading["Twice"]; present {
							t.Fatalf("redacted operand yielded an alias: %v", got)
						}
						if count, present := reading["Count"]; !present || count != nil {
							t.Fatalf("visible null disappeared: %v", got)
						}
						visible := map[string]interface{}{"ID": 1, "Items": []map[string]interface{}{{"ID": 2, "Labels": []string{"omega", "aardvark"}, "Reading": map[string]interface{}{"Size": float64(7), "Count": nil}}}}
						before, _ := json.Marshal(visible)
						for i := 0; i < 2; i++ {
							got = read(expr, visible)
							if !reflect.DeepEqual(got["Labels"], []interface{}{"aardvark"}) || got["Labels@odata.count"] != float64(2) {
								t.Fatalf("replacement's local page was lost: %v", got)
							}
							reading, ok = got["Reading"].(map[string]interface{})
							if !ok || reading["Twice"] != float64(14) {
								t.Fatalf("replacement's compute was lost: %v", got)
							}
						}
						after, _ := json.Marshal(visible)
						if string(before) != string(after) {
							t.Fatalf("response processing mutated hook-owned map")
						}
						plain := read("Labels,Reading", nil)
						if !reflect.DeepEqual(plain["Labels"], []interface{}{"zeta", "alpha", "beta"}) {
							t.Fatalf("response processing mutated stored values: %v", plain)
						}
					}
				}
			}
		})
	}
}

type expandedOptionScope struct{}

func (expandedOptionScope) Authorize(odata.AuthContext, odata.ResourceDescriptor, odata.Operation) odata.Decision {
	return odata.Allow()
}

func (expandedOptionScope) QueryFilter(_ odata.AuthContext, resource odata.ResourceDescriptor, _ odata.Operation) (*odata.FilterExpression, error) {
	if resource.EntitySetName == "ExpandedOptionItems" {
		return &odata.FilterExpression{Property: "ID", Operator: "eq", Value: 2}, nil
	}
	return nil, nil
}

// The related collection loader must continue to honor the application's
// target scope when loading a further expansion for property-local options.
func TestRelatedExpandedPropertyOptionScope(t *testing.T) {
	db := openAuthorizationDB(t, sqlite.Open(":memory:"))
	if err := db.AutoMigrate(&ExpandedOptionParent{}, &ExpandedOptionItem{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&ExpandedOptionParent{ID: 1, Items: []ExpandedOptionItem{
		{ID: 2, Labels: databaseStringArray{"alpha", "beta"}},
		{ID: 3, Labels: databaseStringArray{"gamma"}},
	}}).Error; err != nil {
		t.Fatal(err)
	}
	svc, err := odata.NewService(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if err = svc.RegisterEntity(&ExpandedOptionParent{}); err != nil {
		t.Fatal(err)
	}
	if err = svc.RegisterEntity(&ExpandedOptionItem{}); err != nil {
		t.Fatal(err)
	}
	if err = svc.SetPolicy(expandedOptionScope{}); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"4.01", "4.02"} {
		params := url.Values{"$select": {"ID"}, "$expand": {"Parent($expand=Items($select=ID,Labels($top=1;$count=true)))"}}
		w := authorizationRequest(svc, http.MethodGet, "/ExpandedOptionParents(1)/Items?"+params.Encode(), "", map[string]string{"OData-Version": version, "OData-MaxVersion": version})
		var obj map[string]interface{}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &obj) != nil {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		rows, ok := obj["value"].([]interface{})
		if !ok || len(rows) != 1 {
			t.Fatalf("incorrect related collection: %v", obj)
		}
		item := rows[0].(map[string]interface{})
		if item["ID"] != float64(2) {
			t.Fatalf("incorrect selected item")
		}
		parent, ok := item["Parent"].(map[string]interface{})
		if !ok {
			t.Fatalf("missing expanded parent")
		}
		children, ok := parent["Items"].([]interface{})
		if !ok || len(children) != 1 {
			t.Fatalf("incorrect scoped nested collection: %v", parent)
		}
		child := children[0].(map[string]interface{})
		if child["ID"] != float64(2) || !reflect.DeepEqual(child["Labels"], []interface{}{"alpha"}) || child["Labels@odata.count"] != float64(2) {
			t.Fatalf("incorrect scoped child projection: %v", child)
		}
	}
}

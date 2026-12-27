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

// Only the application can install a redacting hook and select the snapshot
// cache. Check the public HTTP response and ensure request-local count state
// cannot be reused after a hook replaces or removes the materialized page.
func TestExpandedCountRespectsHookAndCache(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached=%t", cached), func(t *testing.T) {
			db := openAuthorizationDB(t, sqlite.Open(":memory:"))
			if err := db.AutoMigrate(&ExpandedOptionParent{}, &ExpandedOptionItem{}); err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&ExpandedOptionParent{ID: 1, Items: []ExpandedOptionItem{{ID: 2}, {ID: 3}, {ID: 4}}}).Error; err != nil {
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
			for _, v := range []string{"4.0", "4.01", "4.02"} {
				for _, single := range []bool{false, true} {
					for _, projected := range []bool{false, true} {
						path := "/ExpandedOptionParents"
						if single {
							path += "(1)"
						}
						q := url.Values{"$expand": {"Items($orderby=ID;$top=1;$count=true;$select=ID)"}}
						if projected {
							q.Set("$select", "ID")
						}
						for _, tc := range []struct {
							name        string
							replacement map[string]interface{}
							count       bool
							ids         []interface{}
						}{
							{"normal", nil, true, []interface{}{float64(2)}},
							{"redacted_field", map[string]interface{}{"ID": 1, "Items": []map[string]interface{}{{"ID": 2}}}, true, []interface{}{float64(2)}},
							{"removed_relationship", map[string]interface{}{"ID": 1}, false, nil},
							{"removed_children", map[string]interface{}{"ID": 1, "Items": []map[string]interface{}{}}, false, []interface{}{}},
							{"replaced_page", map[string]interface{}{"ID": 1, "Items": []map[string]interface{}{{"ID": 4}}}, false, []interface{}{float64(4)}},
							{"redacted_key", map[string]interface{}{"ID": 1, "Items": []map[string]interface{}{{}}}, false, []interface{}{nil}},
							{"normal_again", nil, true, []interface{}{float64(2)}},
						} {
							req := httptest.NewRequest(http.MethodGet, path+"?"+q.Encode(), nil)
							req.Header.Set("OData-MaxVersion", v)
							if tc.replacement != nil {
								req = req.WithContext(context.WithValue(req.Context(), expandedOptionFixtureKey{}, tc.replacement))
							}
							w := httptest.NewRecorder()
							svc.ServeHTTP(w, req)
							var row map[string]interface{}
							if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &row) != nil {
								t.Fatalf("%s %d %s", tc.name, w.Code, w.Body)
							}
							if !single {
								row = row["value"].([]interface{})[0].(map[string]interface{})
							}
							count, present := row["Items@odata.count"]
							if present != tc.count || (present && count != float64(3)) {
								t.Fatalf("%s leaked or lost count: %v", tc.name, row)
							}
							if tc.ids == nil {
								if _, present = row["Items"]; present {
									t.Fatalf("redacted relationship reintroduced: %v", row)
								}
								continue
							}
							children, ok := row["Items"].([]interface{})
							if !ok {
								t.Fatalf("%s missing page: %v", tc.name, row)
							}
							got := make([]interface{}, 0, len(children))
							for _, child := range children {
								got = append(got, child.(map[string]interface{})["ID"])
							}
							if !reflect.DeepEqual(got, tc.ids) {
								t.Fatalf("%s page %v, want %v", tc.name, got, tc.ids)
							}
							if tc.replacement != nil {
								if _, present := tc.replacement["Items@odata.count"]; present {
									t.Fatalf("hook-owned map mutated: %v", tc.replacement)
								}
							}
						}
						q.Set("$expand", "Items($top=0;$count=true;$select=ID)")
						for _, replacement := range []bool{false, true, false} {
							req := httptest.NewRequest(http.MethodGet, path+"?"+q.Encode(), nil)
							req.Header.Set("OData-MaxVersion", v)
							if replacement {
								req = req.WithContext(context.WithValue(req.Context(), expandedOptionFixtureKey{}, map[string]interface{}{"ID": 1, "Items": []map[string]interface{}{}}))
							}
							w := httptest.NewRecorder()
							svc.ServeHTTP(w, req)
							var row map[string]interface{}
							if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &row) != nil {
								t.Fatalf("zero page failed: %d %s", w.Code, w.Body)
							}
							if !single {
								row = row["value"].([]interface{})[0].(map[string]interface{})
							}
							count, present := row["Items@odata.count"]
							if replacement && present || !replacement && (!present || count != float64(3)) {
								t.Fatalf("zero-page count redaction: %v", row)
							}
						}

						q.Set("$expand", "Items/$count")
						for _, replacement := range []map[string]interface{}{nil, {"ID": 1}, {"ID": 1, "Items": []map[string]interface{}{}}, {"ID": 1, "Items": []map[string]interface{}{{"ID": 2}}}, nil} {
							req := httptest.NewRequest(http.MethodGet, path+"?"+q.Encode(), nil)
							req.Header.Set("OData-MaxVersion", v)
							if replacement != nil {
								req = req.WithContext(context.WithValue(req.Context(), expandedOptionFixtureKey{}, replacement))
							}
							w := httptest.NewRecorder()
							svc.ServeHTTP(w, req)
							var row map[string]interface{}
							if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &row) != nil {
								t.Fatalf("count-only: %d %s", w.Code, w.Body)
							}
							if !single {
								row = row["value"].([]interface{})[0].(map[string]interface{})
							}
							count, present := row["Items@odata.count"]
							if replacement != nil && present || replacement == nil && (!present || count != float64(3)) {
								t.Fatalf("wrong count-only hook result %v", row)
							}
							if _, ok := row["Items"]; ok {
								t.Fatalf("count-only emitted entities: %v", row)
							}
						}

					}
				}
			}
		})
	}
}

type ExpandedCountManyParent struct {
	ID    int                     `json:"ID" gorm:"primaryKey" odata:"key"`
	Items []ExpandedCountManyItem `json:"Items" gorm:"many2many:expanded_count_many_links"`
}
type ExpandedCountManyItem struct {
	ID      int    `json:"ID" gorm:"primaryKey" odata:"key"`
	Visible bool   `json:"Visible"`
	Name    string `json:"Name" odata:"searchable"`
}
type expandedCountManyPolicy struct{}

func (expandedCountManyPolicy) Authorize(odata.AuthContext, odata.ResourceDescriptor, odata.Operation) odata.Decision {
	return odata.Allow()
}
func (expandedCountManyPolicy) QueryFilter(_ odata.AuthContext, resource odata.ResourceDescriptor, _ odata.Operation) (*odata.FilterExpression, error) {
	if resource.EntitySetName == "ExpandedCountManyItems" {
		return &odata.FilterExpression{Property: "Visible", Operator: "eq", Value: true}, nil
	}
	return nil, nil
}

// The portable reference does not seed nonempty many-to-many links with an
// application authorization policy. Verify that join membership and policy
// are applied before both the page and its count in an isolated fixture.
func TestExpandedCountManyToMany(t *testing.T) {
	db := openAuthorizationDB(t, sqlite.Open(":memory:"))
	if err := db.AutoMigrate(&ExpandedCountManyParent{}, &ExpandedCountManyItem{}); err != nil {
		t.Fatal(err)
	}
	items := []ExpandedCountManyItem{{ID: 1, Visible: true, Name: "Blue Alpha"}, {ID: 2, Visible: true, Name: "Red Alpha"}, {ID: 3, Visible: false, Name: "Blue Gamma"}, {ID: 4, Visible: true, Name: "Blue Beta"}}
	if err := db.Create(&items).Error; err != nil {
		t.Fatal(err)
	}
	parents := []ExpandedCountManyParent{{ID: 1, Items: items[:3]}, {ID: 2, Items: items[2:]}, {ID: 3}}
	if err := db.Create(&parents).Error; err != nil {
		t.Fatal(err)
	}
	svc, err := odata.NewService(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if err = svc.RegisterEntity(&ExpandedCountManyParent{}); err != nil {
		t.Fatal(err)
	}
	if err = svc.RegisterEntity(&ExpandedCountManyItem{}); err != nil {
		t.Fatal(err)
	}
	if err = svc.SetPolicy(expandedCountManyPolicy{}); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"4.0", "4.01", "4.02"} {
		for _, top := range []string{"0", "1"} {
			q := url.Values{"$orderby": {"ID"}, "$select": {"ID"}, "$expand": {"Items($orderby=ID;$top=" + top + ";$count=true;$select=ID)"}}
			w := authorizationRequest(svc, http.MethodGet, "/ExpandedCountManyParents?"+q.Encode(), "", map[string]string{"OData-MaxVersion": v})
			var body struct {
				Value []struct {
					ID    int
					Items []ExpandedCountManyItem
					Count *int `json:"Items@odata.count"`
				}
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Value) != 3 {
				t.Fatalf("many-to-many %s: %d %s", v, w.Code, w.Body)
			}
			for i, row := range body.Value {
				want := []int{2, 1, 0}[i]
				if row.ID != i+1 || row.Count == nil || *row.Count != want {
					t.Fatalf("wrong authorized many-to-many count: %s", w.Body)
				}
				n := 0
				if top == "1" && want > 0 {
					n = 1
				}
				if len(row.Items) != n {
					t.Fatalf("wrong many-to-many page: %s", w.Body)
				}
				if n == 1 && row.Items[0].ID != []int{1, 4, 0}[i] {
					t.Fatalf("wrong association membership: %s", w.Body)
				}
			}
		}
		q := url.Values{"$orderby": {"ID"}, "$select": {"ID"}, "$expand": {"Items/$count($filter=ID ne 1)"}}
		only := authorizationRequest(svc, http.MethodGet, "/ExpandedCountManyParents?"+q.Encode(), "", map[string]string{"OData-MaxVersion": v})
		var body struct{ Value []map[string]interface{} }
		if only.Code != 200 || json.Unmarshal(only.Body.Bytes(), &body) != nil || len(body.Value) != 3 {
			t.Fatalf("many-to-many count-only %d %s", only.Code, only.Body)
		}
		for i, row := range body.Value {
			if _, present := row["Items"]; present || row["Items@odata.count"] != float64([]int{1, 1, 0}[i]) {
				t.Fatalf("wrong many-to-many count-only: %s", only.Body)
			}
		}

		for _, only := range []bool{false, true} {
			expansion := "Items($search=Blue;$orderby=ID;$top=1;$count=true;$select=ID)"
			if only {
				expansion = "Items/$count($search=Blue)"
			}
			q.Set("$expand", expansion)
			r := authorizationRequest(svc, http.MethodGet, "/ExpandedCountManyParents?"+q.Encode(), "", map[string]string{"OData-MaxVersion": v})
			var result struct{ Value []map[string]interface{} }
			if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &result) != nil || len(result.Value) != 3 {
				t.Fatalf("many-to-many search %d %s", r.Code, r.Body)
			}
			for i, row := range result.Value {
				n := []int{1, 1, 0}[i]
				if row["Items@odata.count"] != float64(n) {
					t.Fatalf("wrong many-to-many search count: %s", r.Body)
				}
				raw, present := row["Items"]
				if only {
					if present {
						t.Fatalf("count-only emitted children: %s", r.Body)
					}
					continue
				}
				children, ok := raw.([]interface{})
				if !ok || len(children) != n {
					t.Fatalf("wrong many-to-many search page: %s", r.Body)
				}
				if n > 0 && children[0].(map[string]interface{})["ID"] != float64([]int{1, 4, 0}[i]) {
					t.Fatalf("wrong many-to-many search membership: %s", r.Body)
				}
			}
		}

	}
}

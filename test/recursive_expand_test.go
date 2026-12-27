package odata_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	odata "github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
)

type RecursiveExpandNode struct {
	ID       int                   `json:"ID" gorm:"primaryKey;autoIncrement:false" odata:"key"`
	Name     string                `json:"Name"`
	ParentID *int                  `json:"ParentID"`
	Parent   *RecursiveExpandNode  `json:"Parent,omitempty" gorm:"foreignKey:ParentID;references:ID"`
	Children []RecursiveExpandNode `json:"Children,omitempty" gorm:"foreignKey:ParentID;references:ID"`
	Visible  bool                  `json:"Visible"`
}
type recursiveExpandPolicy struct{}

func (recursiveExpandPolicy) Authorize(odata.AuthContext, odata.ResourceDescriptor, odata.Operation) odata.Decision {
	return odata.Allow()
}
func (recursiveExpandPolicy) QueryFilter(_ odata.AuthContext, resource odata.ResourceDescriptor, _ odata.Operation) (*odata.FilterExpression, error) {
	if resource.EntitySetName == "RecursiveExpandNodes" {
		return &odata.FilterExpression{Property: "Visible", Operator: "eq", Value: true}, nil
	}
	return nil, nil
}

// The portable reference does not configure a custom depth or policy and
// cannot provide an isolated cyclic graph. Exercise the public service here.
func TestRecursiveExpansionUsesRelationshipDirectionAndDepth(t *testing.T) {
	db := openAuthorizationDB(t, sqlite.Open(":memory:"))
	if err := db.AutoMigrate(&RecursiveExpandNode{}); err != nil {
		t.Fatal(err)
	}
	one, two, three := 1, 2, 3
	nodes := []RecursiveExpandNode{{ID: 1, Name: "One", Visible: true}, {ID: 2, Name: "Two", ParentID: &one, Visible: true}, {ID: 3, Name: "Private", ParentID: &two}, {ID: 4, Name: "Visible descendant", ParentID: &three, Visible: true}}
	if err := db.Create(&nodes).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&RecursiveExpandNode{}).Where("id = ?", 1).Update("parent_id", 2).Error; err != nil {
		t.Fatal(err)
	}
	svc, err := odata.NewServiceWithConfig(db, odata.ServiceConfig{MaxExpandDepth: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if err = svc.RegisterEntity(&RecursiveExpandNode{}); err != nil {
		t.Fatal(err)
	}
	if err = svc.SetPolicy(recursiveExpandPolicy{}); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"4.0", "4.01", "4.02"} {
		for _, ex := range []string{"Parent($levels=max)", "Parent($levels=max;$select=Name)", "Parent($levels=2)", "*($levels=2)", "*($levels=max)"} {
			t.Run(fmt.Sprintf("%s/%s", v, ex), func(t *testing.T) {
				q := url.Values{"$expand": {ex}, "$select": {"Name"}}
				r := authorizationRequest(svc, http.MethodGet, "/RecursiveExpandNodes(2)?"+q.Encode(), "", map[string]string{"OData-MaxVersion": v})
				var row map[string]interface{}
				if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &row) != nil || row["Name"] != "Two" {
					t.Fatalf("bad root: %d %s", r.Code, r.Body)
				}
				parent, ok := row["Parent"].(map[string]interface{})
				if !ok || parent["Name"] != "One" {
					t.Fatalf("wrong first parent %s", r.Body)
				}
				back, ok := parent["Parent"].(map[string]interface{})
				isRef := func(row map[string]interface{}) bool {
					id, ok := row["@odata.id"].(string)
					if !ok {
						id, ok = row["@id"].(string)
					}
					return ok && id == "RecursiveExpandNodes(2)" && len(row) == 1
				}
				if strings.Contains(ex, "=max") {
					if !ok || !isRef(back) {
						t.Fatalf("expected reference to repeated ancestor: %s", r.Body)
					}
				} else if !ok || back["Name"] != "Two" || back["Parent"] != nil {
					t.Fatalf("wrong second parent %s", r.Body)
				}
				if ex[0] == '*' {
					children, ok := row["Children"].([]interface{})
					if !ok || len(children) != 1 || children[0].(map[string]interface{})["Name"] != "One" {
						t.Fatalf("wrong authorized children: %s", r.Body)
					}
					grandchildren, ok := parent["Children"].([]interface{})
					if !ok || len(grandchildren) != 1 {
						t.Fatalf("wrong second-level children: %s", r.Body)
					}
					grand := grandchildren[0].(map[string]interface{})
					if strings.Contains(ex, "=max") {
						if !isRef(grand) {
							t.Fatalf("expected reference for repeated child: %s", r.Body)
						}
					} else if grand["Name"] != "Two" {
						t.Fatalf("wrong second-level child: %s", r.Body)
					}
				}
			})
		}
		for _, path := range []string{"/RecursiveExpandNodes(2)", "/RecursiveExpandNodes"} {
			for _, level := range []string{"minimal", "full", "none"} {
				q := url.Values{"$expand": {"Parent($levels=max)"}}
				if path == "/RecursiveExpandNodes" {
					q.Set("$filter", "ID eq 2")
				}
				r := authorizationRequest(svc, http.MethodGet, path+"?"+q.Encode(), "", map[string]string{"OData-MaxVersion": v, "Accept": "application/json;odata.metadata=" + level})
				var row map[string]interface{}
				if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &row) != nil {
					t.Fatalf("cycle reference response: %d %s", r.Code, r.Body)
				}
				if path == "/RecursiveExpandNodes" {
					row = row["value"].([]interface{})[0].(map[string]interface{})
				}
				parent, ok := row["Parent"].(map[string]interface{})
				if !ok || parent["Name"] != "One" {
					t.Fatalf("wrong first parent %s", r.Body)
				}
				ref, ok := parent["Parent"].(map[string]interface{})
				if !ok || len(ref) != 1 || ref["@odata.id"] != "RecursiveExpandNodes(2)" && ref["@id"] != "RecursiveExpandNodes(2)" {
					t.Fatalf("missing cyclic reference: %s", r.Body)
				}
			}
		}
		for _, ex := range []string{"Children($levels=2;$count=true;$top=1;$orderby=ID)", "Children($levels=2;$count=true;$top=0)"} {
			q := url.Values{"$expand": {ex}, "$select": {"Name"}}
			r := authorizationRequest(svc, http.MethodGet, "/RecursiveExpandNodes(2)?"+q.Encode(), "", map[string]string{"OData-MaxVersion": v})
			var row map[string]interface{}
			if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &row) != nil || row["Children@odata.count"] != float64(1) {
				t.Fatalf("wrong recursive collection count: %d %s", r.Code, r.Body)
			}
			children, ok := row["Children"].([]interface{})
			if !ok {
				t.Fatalf("missing recursive children: %s", r.Body)
			}
			if strings.Contains(ex, "$top=0") {
				if len(children) != 0 {
					t.Fatalf("zero recursive page not empty: %s", r.Body)
				}
				continue
			}
			if len(children) != 1 {
				t.Fatalf("wrong recursive child page: %s", r.Body)
			}
			child := children[0].(map[string]interface{})
			sub, ok := child["Children"].([]interface{})
			if child["Name"] != "One" || child["Children@odata.count"] != float64(1) || !ok || len(sub) != 1 || sub[0].(map[string]interface{})["Name"] != "Two" || sub[0].(map[string]interface{})["Children"] != nil {
				t.Fatalf("wrong recursive relation/count: %s", r.Body)
			}
		}
		// A visible descendant of a nonvisible parent must not substitute an
		// unrelated row or expose an ancestor behind that missing link.
		rHidden := authorizationRequest(svc, http.MethodGet, "/RecursiveExpandNodes(4)?"+url.Values{"$expand": {"Parent($levels=2)"}}.Encode(), "", map[string]string{"OData-MaxVersion": v})
		var hidden map[string]interface{}
		if rHidden.Code != 200 || json.Unmarshal(rHidden.Body.Bytes(), &hidden) != nil || hidden["Name"] != "Visible descendant" || hidden["Parent"] != nil {
			t.Fatalf("wrong scoped ancestor: %d %s", rHidden.Code, rHidden.Body)
		}
		// A directly addressed single navigation and Atom are not supported
		// response paths for max; report the limitation instead of ignoring it.
		q := url.Values{"$expand": {"Parent($levels=max)"}}
		direct := authorizationRequest(svc, http.MethodGet, "/RecursiveExpandNodes(2)/Parent?"+q.Encode(), "", map[string]string{"OData-MaxVersion": v})
		if direct.Code != 400 {
			t.Fatalf("expected unsupported max direct navigation response, got %d", direct.Code)
		}
		atom := authorizationRequest(svc, http.MethodGet, "/RecursiveExpandNodes(2)?"+q.Encode(), "", map[string]string{"OData-MaxVersion": v, "Accept": "application/atom+xml"})
		if atom.Code != 400 && atom.Code != 406 {
			t.Fatalf("expected unsupported max Atom response, got %d", atom.Code)
		}

		for _, ex := range []string{"Parent($levels=3)", "*($levels=3)", "Parent($expand=Parent($levels=2))"} {
			r := authorizationRequest(svc, http.MethodGet, "/RecursiveExpandNodes(2)?"+url.Values{"$expand": {ex}}.Encode(), "", map[string]string{"OData-MaxVersion": v})
			if r.Code != 400 {
				t.Fatalf("depth beyond configured maximum: %d %s", r.Code, r.Body)
			}
		}
		r := authorizationRequest(svc, http.MethodGet, "/RecursiveExpandNodes(2)?"+url.Values{"$expand": {"Parent($expand=*($levels=max))"}}.Encode(), "", map[string]string{"OData-MaxVersion": v})
		if r.Code != 200 {
			t.Fatalf("nested max did not honor remaining depth: %d %s", r.Code, r.Body)
		}
	}
}

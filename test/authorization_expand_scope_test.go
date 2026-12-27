package odata_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"testing"

	odata "github.com/nlstn/go-odata"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type ExpansionGroup struct {
	ID    int             `json:"Id" odata:"key"`
	Items []ExpansionItem `json:"Items" gorm:"foreignKey:GroupID"`
}

type ExpansionItem struct {
	ID      int    `json:"Id" odata:"key"`
	GroupID int    `json:"GroupId"`
	Region  string `json:"Region" gorm:"column:storage_region"`
	Active  bool   `json:"Active"`
}

func (ExpansionItem) IsAccessibleOnlyViaNavigation() bool { return true }

type expansionScope struct{ filter *odata.FilterExpression }

func (expansionScope) Authorize(odata.AuthContext, odata.ResourceDescriptor, odata.Operation) odata.Decision {
	return odata.Allow()
}

func (p expansionScope) QueryFilter(_ odata.AuthContext, resource odata.ResourceDescriptor, _ odata.Operation) (*odata.FilterExpression, error) {
	if resource.EntitySetName == "ExpansionItems" {
		return p.filter, nil
	}
	return nil, nil
}

// These authorization checks require a policy installed by the application;
// the portable OData compliance reference service does not install one.
func TestAuthorizedExpansionScope(t *testing.T) {
	testAuthorizedExpansionScope(t, sqlite.Open(":memory:"))
}

func TestAuthorizedExpansionScopePostgres(t *testing.T) {
	dsn := os.Getenv("ODATA_AUTH_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ODATA_AUTH_TEST_POSTGRES_DSN is not configured")
	}
	testAuthorizedExpansionScope(t, postgres.Open(dsn))
}

func testAuthorizedExpansionScope(t *testing.T, dialector gorm.Dialector) {
	t.Helper()
	db := openAuthorizationDB(t, dialector)
	if err := db.AutoMigrate(&ExpansionGroup{}, &ExpansionItem{}); err != nil {
		t.Fatal(err)
	}
	groups := []ExpansionGroup{{ID: 1, Items: []ExpansionItem{
		{ID: 1, Region: "east", Active: true}, {ID: 2, Region: "west", Active: true},
		{ID: 3, Region: "north", Active: true}, {ID: 4, Region: "east"},
	}}, {ID: 2, Items: []ExpansionItem{
		{ID: 5, Region: "west", Active: true}, {ID: 6, Region: "north", Active: true},
	}}}
	if err := db.Create(&groups).Error; err != nil {
		t.Fatal(err)
	}
	svc, err := odata.NewService(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := svc.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := svc.RegisterEntity(&ExpansionGroup{}); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterEntity(&ExpansionItem{}); err != nil {
		t.Fatal(err)
	}

	eq := func(value string) *odata.FilterExpression {
		return &odata.FilterExpression{Property: "Region", Operator: "eq", Value: value}
	}
	allowed := &odata.FilterExpression{Logical: "or", Left: eq("east"), Right: eq("west")}
	for _, tc := range []struct {
		name   string
		top    string
		scope  *odata.FilterExpression
		want   [][]int
		counts []int
	}{
		{"first page", "1", allowed, [][]int{{2}, {5}}, []int{2, 1}},
		{"larger page", "3", allowed, [][]int{{2, 1}, {5}}, []int{2, 1}},
		{"no grants", "1", &odata.FilterExpression{Value: false}, [][]int{{}, {}}, []int{0, 0}},
		{"unrestricted", "1", nil, [][]int{{3}, {6}}, []int{3, 2}},
		{"unmapped policy property", "1", &odata.FilterExpression{Property: "Unmapped", Operator: "eq", Value: "east"}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := svc.SetPolicy(expansionScope{filter: tc.scope}); err != nil {
				t.Fatal(err)
			}
			for _, version := range []string{"4.0", "4.01", "4.02"} {
				t.Run(version, func(t *testing.T) {
					params := url.Values{
						"$select": {"Id"}, "$orderby": {"Id"},
						"$expand": {"Items($filter=Active eq true;$orderby=Id desc;$top=" + tc.top + ";$select=Id)"},
					}
					res := authorizationRequest(svc, http.MethodGet, "/ExpansionGroups?"+params.Encode(), "", map[string]string{
						"OData-MaxVersion": version,
					})
					if tc.want == nil {
						if res.Code != http.StatusForbidden {
							t.Fatalf("want forbidden, got HTTP %d: %s", res.Code, res.Body)
						}
						return
					}
					if res.Code != http.StatusOK {
						t.Fatalf("want success, got HTTP %d: %s", res.Code, res.Body)
					}
					var body struct{ Value []ExpansionGroup }
					if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
						t.Fatal(err)
					}
					got := make([][]int, 0, len(body.Value))
					for _, row := range body.Value {
						ids := make([]int, 0, len(row.Items))
						for _, item := range row.Items {
							ids = append(ids, item.ID)
						}
						got = append(got, ids)
					}
					if !reflect.DeepEqual(got, tc.want) {
						t.Fatalf("expanded item IDs = %v, want %v", got, tc.want)
					}
					params.Set("$expand", "Items($filter=Active eq true;$orderby=Id desc;$top="+tc.top+";$select=Id;$count=true)")
					counted := authorizationRequest(svc, http.MethodGet, "/ExpansionGroups?"+params.Encode(), "", map[string]string{"OData-MaxVersion": version})
					var payload struct {
						Value []struct {
							Items []ExpansionItem
							Count *int `json:"Items@odata.count"`
						}
					}
					if counted.Code != http.StatusOK || json.Unmarshal(counted.Body.Bytes(), &payload) != nil || len(payload.Value) != len(tc.counts) {
						t.Fatalf("counted expansion failed: %d %s", counted.Code, counted.Body)
					}
					for i, row := range payload.Value {
						if row.Count == nil || *row.Count != tc.counts[i] {
							t.Fatalf("expanded authorized count for group %d: %s", i, counted.Body)
						}
						ids := make([]int, 0, len(row.Items))
						for _, item := range row.Items {
							ids = append(ids, item.ID)
						}
						if !reflect.DeepEqual(ids, tc.want[i]) {
							t.Fatalf("count changed authorized page: %v", ids)
						}
					}

					params.Set("$expand", "Items/$count($filter=Active eq true)")
					only := authorizationRequest(svc, http.MethodGet, "/ExpansionGroups?"+params.Encode(), "", map[string]string{"OData-MaxVersion": version})
					var countOnly struct{ Value []map[string]interface{} }
					if only.Code != http.StatusOK || json.Unmarshal(only.Body.Bytes(), &countOnly) != nil || len(countOnly.Value) != len(tc.counts) {
						t.Fatalf("count-only policy: %d %s", only.Code, only.Body)
					}
					for i, row := range countOnly.Value {
						if _, ok := row["Items"]; ok || row["Items@odata.count"] != float64(tc.counts[i]) {
							t.Fatalf("incorrect count-only policy: %s", only.Body)
						}
					}

				})
			}
		})
	}
	// Search is applied only to scoped child rows, before count and paging.
	// These fixtures exercise a hidden matching row and a zero-result parent.
	for _, tc := range []struct {
		scope  *odata.FilterExpression
		counts []int
		first  []int
	}{
		{allowed, []int{1, 0}, []int{1, 0}},
		{nil, []int{2, 1}, []int{3, 6}},
	} {
		if err := svc.SetPolicy(expansionScope{filter: tc.scope}); err != nil {
			t.Fatal(err)
		}
		for _, version := range []string{"4.0", "4.01", "4.02"} {
			for _, only := range []bool{false, true} {
				expand := "Items($search=east OR north;$filter=Active eq true;$orderby=Id desc;$top=1;$select=Id;$count=true)"
				if only {
					expand = "Items/$count($search=east OR north;$filter=Active eq true)"
				}
				q := url.Values{"$orderby": {"Id"}, "$select": {"Id"}, "$expand": {expand}}
				r := authorizationRequest(svc, http.MethodGet, "/ExpansionGroups?"+q.Encode(), "", map[string]string{"OData-MaxVersion": version})
				var body struct{ Value []map[string]interface{} }
				if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &body) != nil || len(body.Value) != 2 {
					t.Fatalf("scoped search: %d %s", r.Code, r.Body)
				}
				for i, row := range body.Value {
					if row["Items@odata.count"] != float64(tc.counts[i]) {
						t.Fatalf("wrong search count: %s", r.Body)
					}
					raw, present := row["Items"]
					if only {
						if present {
							t.Fatalf("count-only has child body: %s", r.Body)
						}
						continue
					}
					children, ok := raw.([]interface{})
					if !ok || len(children) != min(1, tc.counts[i]) {
						t.Fatalf("wrong search page: %s", r.Body)
					}
					if len(children) > 0 && children[0].(map[string]interface{})["Id"] != float64(tc.first[i]) {
						t.Fatalf("wrong search page identity: %s", r.Body)
					}
				}
			}
		}
	}

}

package odata_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	odata "github.com/nlstn/go-odata"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type analyticsScope struct{ filter *odata.FilterExpression }

func (p analyticsScope) Authorize(odata.AuthContext, odata.ResourceDescriptor, odata.Operation) odata.Decision {
	return odata.Allow()
}

func (p analyticsScope) QueryFilter(_ odata.AuthContext, resource odata.ResourceDescriptor, _ odata.Operation) (*odata.FilterExpression, error) {
	if resource.EntitySetName == "AuditChildren" {
		return p.filter, nil
	}
	return nil, nil
}

// The separate compliance-suite service does not install application-specific
// authorization policies. Exercise the access contract through public APIs here.
func TestAuthorizedAggregationSource(t *testing.T) {
	testAuthorizedAggregationSource(t, sqlite.Open(":memory:"))
}

// The DSN must point to a fresh, disposable PostgreSQL test database.
func TestAuthorizedAggregationSourcePostgres(t *testing.T) {
	dsn := os.Getenv("ODATA_AUTH_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ODATA_AUTH_TEST_POSTGRES_DSN is not configured")
	}
	testAuthorizedAggregationSource(t, postgres.Open(dsn))
}

func testAuthorizedAggregationSource(t *testing.T, dialector gorm.Dialector) {
	t.Helper()
	db := openAuthorizationDB(t, dialector)
	if err := db.AutoMigrate(&AuditParent{}, &AuditChild{}); err != nil {
		t.Fatal(err)
	}
	parent := AuditParent{ID: 1, Children: []AuditChild{
		{ID: 1, Label: "north"}, {ID: 2, Label: "west"}, {ID: 3, Label: "south"},
	}}
	if err := db.Create(&parent).Error; err != nil {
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
	if err := svc.RegisterEntity(&AuditParent{}); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterEntity(&AuditChild{}); err != nil {
		t.Fatal(err)
	}
	allowed := &odata.FilterExpression{Property: "Label", Operator: "in", Value: []interface{}{"north", "west"}}
	for _, tc := range []struct {
		name, path, apply, filter string
		policy                    *odata.FilterExpression
		wantTotals                []int
		wantStatus                int
	}{
		{"total", "/AuditChildren", "aggregate($count as Total)", "", allowed, []int{2}, http.StatusOK},
		{"group by scoped property", "/AuditChildren", "groupby((Label),aggregate($count as Total))", "", allowed, []int{1, 1}, http.StatusOK},
		{"group by other property", "/AuditChildren", "groupby((ParentId),aggregate($count as Total))", "", allowed, []int{2}, http.StatusOK},
		{"filtered transformed result", "/AuditChildren", "aggregate($count as Total)", "Total eq 2 or Total eq 5", allowed, []int{2}, http.StatusOK},
		{"filter compute and paging", "/AuditChildren", "filter(Id gt 0)/compute(Id add 10 as Shifted)/orderby(Shifted)/top(1)/aggregate($count as Total)", "", allowed, []int{1}, http.StatusOK},
		{"empty authorized population", "/AuditChildren", "aggregate($count as Total)", "", &odata.FilterExpression{Property: "Label", Operator: "in", Value: []interface{}{}}, []int{0}, http.StatusOK},
		{"navigation", "/AuditParents(1)/Children", "aggregate($count as Total)", "", allowed, []int{2}, http.StatusOK},
		{"invalid authorization predicate", "/AuditChildren", "aggregate($count as Total)", "", &odata.FilterExpression{Property: "MissingColumn", Operator: "eq", Value: "north"}, nil, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := svc.SetPolicy(analyticsScope{filter: tc.policy}); err != nil {
				t.Fatal(err)
			}
			for _, version := range []string{"4.0", "4.01", "4.02"} {
				t.Run(version, func(t *testing.T) {
					params := url.Values{"$apply": {tc.apply}, "$count": {"true"}}
					if tc.filter != "" {
						params.Set("$filter", tc.filter)
					}
					res := authorizationRequest(svc, http.MethodGet, tc.path+"?"+params.Encode(), "", map[string]string{
						"Authorization": "Bearer fixture", "OData-MaxVersion": version,
					})
					if res.Code != tc.wantStatus {
						t.Fatalf("want HTTP %d; got %d: %s", tc.wantStatus, res.Code, res.Body)
					}
					if tc.wantStatus != http.StatusOK {
						return
					}
					var got []string
					for key, values := range res.Header() {
						if strings.EqualFold(key, "OData-Version") {
							got = append(got, values...)
						}
					}
					if len(got) != 1 || got[0] != version {
						t.Fatalf("want OData-Version %s, got %q", version, got)
					}
					var body struct {
						Count *int `json:"@odata.count"`
						Value []struct{ Total *int }
					}
					if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
						t.Fatal(err)
					}
					if body.Count == nil || *body.Count != len(tc.wantTotals) || len(body.Value) != len(tc.wantTotals) {
						t.Fatalf("want %d result rows and count, got %s", len(tc.wantTotals), res.Body)
					}
					for i, total := range tc.wantTotals {
						if body.Value[i].Total == nil || *body.Value[i].Total != total {
							t.Fatalf("want aggregate %d at row %d, got %s", total, i, res.Body)
						}
					}
				})
			}
		})
	}
}

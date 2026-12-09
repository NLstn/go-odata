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

// The portable compliance service does not install a user-supplied policy.
func TestCollectionPolicyBindsStringLiterals(t *testing.T) {
	testCollectionPolicyBindsStringLiterals(t, sqlite.Open(":memory:"))
}

func TestCollectionPolicyBindsStringLiteralsPostgres(t *testing.T) {
	dsn := os.Getenv("ODATA_POLICY_LITERAL_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ODATA_POLICY_LITERAL_POSTGRES_DSN is not configured")
	}
	testCollectionPolicyBindsStringLiterals(t, postgres.Open(dsn))
}

func testCollectionPolicyBindsStringLiterals(t *testing.T, dialector gorm.Dialector) {
	t.Helper()
	db := openAuthorizationDB(t, dialector)
	if err := db.AutoMigrate(&AuditParent{}, &AuditChild{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&AuditParent{ID: 1, Children: []AuditChild{{ID: 1, Label: "Label"}}}).Error; err != nil {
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
	if err := svc.RegisterEntity(&AuditChild{}, odata.EntityCacheConfig{Level: odata.CacheLevelFull}); err != nil {
		t.Fatal(err)
	}

	for _, version := range []string{"4.0", "4.01", "4.02"} {
		t.Run(version, func(t *testing.T) {
			headers := map[string]string{"OData-MaxVersion": version}
			if err := svc.SetPolicy(analyticsScope{filter: &odata.FilterExpression{Property: "Label", Operator: "eq", Value: "Label"}}); err != nil {
				t.Fatal(err)
			}
			clientFilter := (url.Values{"$filter": {"Id eq ParentId"}}).Encode()
			for _, request := range []struct {
				path      string
				wantCount bool
			}{
				{"/AuditChildren?" + clientFilter, false},
				{"/AuditChildren/$ref", false},
				{"/AuditChildren/$count", true},
				{"/AuditParents(1)/Children", false},
				{"/AuditParents(1)/Children/$count", true},
			} {
				res := authorizationRequest(svc, http.MethodGet, request.path, "", headers)
				if res.Code != http.StatusOK {
					t.Fatalf("%s: want 200, got %d: %s", request.path, res.Code, res.Body)
				}
				if request.wantCount {
					if got := strings.TrimSpace(res.Body.String()); got != "1" {
						t.Fatalf("%s: want one authorized row, got %s", request.path, got)
					}
					continue
				}
				var body struct{ Value []json.RawMessage }
				if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil || len(body.Value) != 1 {
					t.Fatalf("%s: want one authorized row, got %s (decode: %v)", request.path, res.Body, err)
				}
			}

			// A policy that excludes the fixture yields the ordinary empty result.
			if err := svc.SetPolicy(analyticsScope{filter: &odata.FilterExpression{Property: "Label", Operator: "eq", Value: "unrelated"}}); err != nil {
				t.Fatal(err)
			}
			res := authorizationRequest(svc, http.MethodGet, "/AuditChildren/$count", "", headers)
			if res.Code != http.StatusOK || strings.TrimSpace(res.Body.String()) != "0" {
				t.Fatalf("want zero matching rows, got %d: %s", res.Code, res.Body)
			}

			if err := svc.SetPolicy(analyticsScope{filter: &odata.FilterExpression{Property: "Unmapped", Operator: "eq", Value: "fixture"}}); err != nil {
				t.Fatal(err)
			}
			res = authorizationRequest(svc, http.MethodGet, "/AuditChildren", "", headers)
			if res.Code != http.StatusForbidden {
				t.Fatalf("want unsupported policy refused, got %d: %s", res.Code, res.Body)
			}
		})
	}
}

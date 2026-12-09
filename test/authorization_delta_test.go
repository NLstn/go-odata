package odata_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	odata "github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
)

type allowDeltaFixturePolicy struct{}

func (allowDeltaFixturePolicy) Authorize(odata.AuthContext, odata.ResourceDescriptor, odata.Operation) odata.Decision {
	return odata.Allow()
}

// The portable compliance service does not install application authorization.
func TestDeltaAuthorizationPolicy(t *testing.T) {
	db := openAuthorizationDB(t, sqlite.Open(":memory:"))
	if err := db.AutoMigrate(&AuditChild{}); err != nil {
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
	if err := svc.RegisterEntity(&AuditChild{}); err != nil {
		t.Fatal(err)
	}
	if err := svc.EnableChangeTracking("AuditChildren"); err != nil {
		t.Fatal(err)
	}

	for _, version := range []string{"4.0", "4.01", "4.02"} {
		t.Run(version, func(t *testing.T) {
			headers := map[string]string{
				"OData-MaxVersion": version,
				"Prefer":           "odata.track-changes",
			}
			if err := svc.SetPolicy(nil); err != nil {
				t.Fatal(err)
			}
			initial := authorizationRequest(svc, http.MethodGet, "/AuditChildren", "", headers)
			if initial.Code != http.StatusOK {
				t.Fatalf("want collection success, got %d: %s", initial.Code, initial.Body)
			}
			token := extractDeltaToken(t, initial.Body.Bytes())
			deltaPath := "/AuditChildren?$deltatoken=" + url.QueryEscape(token)
			ordinary := authorizationRequest(svc, http.MethodGet, deltaPath, "", headers)
			if ordinary.Code != http.StatusOK {
				t.Fatalf("want ordinary delta control to succeed, got %d: %s", ordinary.Code, ordinary.Body)
			}

			policies := []odata.Policy{allowDeltaFixturePolicy{}, auditRowFilter{}}
			for _, policy := range policies {
				t.Run(fmt.Sprintf("%T", policy), func(t *testing.T) {
					if err := svc.SetPolicy(policy); err != nil {
						t.Fatal(err)
					}
					initial := authorizationRequest(svc, http.MethodGet, "/AuditChildren", "", headers)
					if initial.Code != http.StatusOK {
						t.Fatalf("want regular read to work, got %d: %s", initial.Code, initial.Body)
					}
					if strings.Contains(initial.Header().Get("Preference-Applied"), "track-changes") ||
						strings.Contains(initial.Body.String(), "deltaLink") {
						t.Fatalf("change tracking was applied to an authorized collection read: %s", initial.Body)
					}

					continued := authorizationRequest(svc, http.MethodGet, deltaPath, "", headers)
					if continued.Code != http.StatusForbidden {
						t.Fatalf("want existing link to be refused, got %d: %s", continued.Code, continued.Body)
					}
				})
			}
		})
	}
}

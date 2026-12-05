package odata_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	odata "github.com/nlstn/go-odata"
	odatasqlite "github.com/nlstn/go-odata/sqlite"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type UpgradeDocument struct {
	ID     int    `json:"ID" gorm:"primaryKey" odata:"key"`
	Tenant string `json:"Tenant"`
	Title  string `json:"Title"`
	Secret string `json:"Secret"`
}

const upgradeRedacted = "[redacted]"

func (UpgradeDocument) ODataAfterReadCollectionGeneric(_ context.Context, _ *http.Request, _ *odata.QueryOptions, result interface{}) (interface{}, error) {
	var documents []UpgradeDocument
	switch rows := result.(type) {
	case []UpgradeDocument:
		documents = rows
	case *[]UpgradeDocument:
		documents = *rows
	default:
		return nil, fmt.Errorf("unexpected collection result %T", result)
	}
	for i := range documents {
		documents[i].Secret = upgradeRedacted
	}
	return nil, nil
}

func (UpgradeDocument) ODataAfterReadEntityGeneric(_ context.Context, _ *http.Request, _ *odata.QueryOptions, result interface{}) (interface{}, error) {
	document, ok := result.(*UpgradeDocument)
	if !ok {
		return nil, fmt.Errorf("unexpected entity result %T", result)
	}
	document.Secret = upgradeRedacted
	return nil, nil
}

type upgradeTenantPolicy struct{}

var _ odata.QueryFilterProvider = upgradeTenantPolicy{}

func (upgradeTenantPolicy) Authorize(ctx odata.AuthContext, resource odata.ResourceDescriptor, _ odata.Operation) odata.Decision {
	tenant, ok := ctx.Claims["tenant"].(string)
	if !ok || tenant == "" {
		return odata.Deny("tenant required")
	}
	if resource.EntitySetName == "UpgradeDocuments" && len(resource.KeyValues) != 0 {
		// In this fixture, the two seeded owners are known. A real application
		// resolves the entity owner's tenant through its membership store.
		owners := map[string]string{"1": "north", "2": "south"}
		if owners[fmt.Sprint(resource.KeyValues["ID"])] != tenant {
			return odata.Deny("tenant does not own document")
		}
	}
	return odata.Allow()
}

func (upgradeTenantPolicy) QueryFilter(ctx odata.AuthContext, _ odata.ResourceDescriptor, _ odata.Operation) (*odata.FilterExpression, error) {
	tenant, ok := ctx.Claims["tenant"].(string)
	if !ok || tenant == "" {
		return nil, fmt.Errorf("tenant required")
	}
	return &odata.FilterExpression{Property: "Tenant", Operator: "eq", Value: tenant}, nil
}

// TestV1UpgradeContract uses only public APIs. It is also run from a clean
// downstream module during release verification.
func TestV1UpgradeContract(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(t.TempDir()+"/upgrade.db"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := odatasqlite.Configure(db); err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&UpgradeDocument{}); err != nil {
		t.Fatal(err)
	}
	seed := []UpgradeDocument{
		{ID: 1, Tenant: "north", Title: "Visible", Secret: "north-private"},
		{ID: 2, Tenant: "south", Title: "Hidden", Secret: "south-private"},
	}
	if err := db.Create(&seed).Error; err != nil {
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
	if err := svc.SetPreRequestHook(func(r *http.Request) (context.Context, error) {
		// Supply a fixed, already authenticated tenant for this test fixture.
		ctx := context.WithValue(r.Context(), odata.PrincipalContextKey, "north-user")
		return context.WithValue(ctx, odata.ClaimsContextKey, map[string]interface{}{"tenant": "north"}), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetPolicy(upgradeTenantPolicy{}); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterEntity(&UpgradeDocument{}); err != nil {
		t.Fatal(err)
	}

	request := func(method, resource, contentType, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, resource, strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		w := httptest.NewRecorder()
		svc.ServeHTTP(w, req)
		return w
	}

	t.Run("tenant filter and read redaction", func(t *testing.T) {
		w := request(http.MethodGet, "/UpgradeDocuments?$filter=ID%20gt%200", "", "")
		var visible struct{ Value []UpgradeDocument }
		if err := json.Unmarshal(w.Body.Bytes(), &visible); w.Code != http.StatusOK || err != nil || len(visible.Value) != 1 ||
			visible.Value[0].ID != 1 || visible.Value[0].Secret != upgradeRedacted {
			t.Fatalf("want only redacted north document, got %d: %s (%v)", w.Code, w.Body, err)
		}
		w = request(http.MethodGet, "/UpgradeDocuments(1)", "", "")
		var doc UpgradeDocument
		if err := json.Unmarshal(w.Body.Bytes(), &doc); w.Code != http.StatusOK || err != nil || doc.ID != 1 || doc.Secret != upgradeRedacted {
			t.Fatalf("want redacted single document, got %d: %s (%v)", w.Code, w.Body, err)
		}
		w = request(http.MethodGet, "/UpgradeDocuments(2)", "", "")
		if (w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden) ||
			!strings.Contains(w.Body.String(), "tenant does not own document") {
			t.Fatalf("want explicit policy denial for another tenant's key, got %d: %s", w.Code, w.Body)
		}
		if err := db.First(&doc, 1).Error; err != nil || doc.Secret != "north-private" {
			t.Fatalf("redaction modified persisted data: %v", err)
		}
	})

	t.Run("a rejected changeset leaves no partial write", func(t *testing.T) {
		const create = `{"ID":3,"Tenant":"north","Title":"New","Secret":"new-private"}`
		body := strings.ReplaceAll(`--batch
Content-Type: multipart/mixed; boundary=changeset

--changeset
Content-Type: application/http
Content-Transfer-Encoding: binary
Content-ID: 1

POST /UpgradeDocuments HTTP/1.1
Content-Type: application/json

`+create+`
--changeset
Content-Type: application/http
Content-Transfer-Encoding: binary
Content-ID: 2

POST /UpgradeDocuments HTTP/1.1
Content-Type: application/json

{"ID":4,"Tenant":"north","Title":123}
--changeset--
--batch--
`, "\n", "\r\n")
		w := request(http.MethodPost, "/$batch", "multipart/mixed; boundary=batch", body)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "HTTP/1.1 400") || strings.Contains(w.Body.String(), "HTTP/1.1 201") {
			t.Fatalf("want a single changeset rejection, got %d: %s", w.Code, w.Body)
		}
		var count int64
		if err := db.Model(&UpgradeDocument{}).Where("id IN ?", []int{3, 4}).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("partial batch write persisted: count=%d, error=%v", count, err)
		}
		w = request(http.MethodPost, "/UpgradeDocuments", "application/json", create)
		if w.Code != http.StatusCreated {
			t.Fatalf("the first payload should succeed outside the changeset, got %d: %s", w.Code, w.Body)
		}
	})
}

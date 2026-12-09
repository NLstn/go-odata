package odata_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	odata "github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type AuditParent struct {
	ID       int          `json:"Id" odata:"key"`
	Children []AuditChild `json:"Children" gorm:"foreignKey:ParentID"`
}
type AuditChild struct {
	ID       int    `json:"Id" odata:"key"`
	ParentID int    `json:"ParentId"`
	Label    string `json:"Label"`
}

func (AuditChild) EntitySetName() string { return "AuditChildren" }
func (AuditChild) TableName() string     { return "audit_children" }

type auditPolicy struct{}

func (auditPolicy) Authorize(_ odata.AuthContext, resource odata.ResourceDescriptor, _ odata.Operation) odata.Decision {
	if resource.EntitySetName == "AuditChildren" {
		return odata.Deny("child access denied")
	}
	return odata.Allow()
}

func authorizationRequest(svc *odata.Service, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	res := httptest.NewRecorder()
	svc.ServeHTTP(res, req)
	return res
}

func openAuthorizationDB(t *testing.T, dialector gorm.Dialector) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(dialector)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	if dialector.Name() == "sqlite" {
		pool.SetMaxOpenConns(1)
	}
	return db
}

func TestExpandHonorsTargetAuthorization(t *testing.T) {
	db := openAuthorizationDB(t, sqlite.Open(":memory:"))
	if err := db.AutoMigrate(&AuditParent{}, &AuditChild{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&AuditParent{ID: 1, Children: []AuditChild{{ID: 1, Label: "fixture-child"}}}).Error; err != nil {
		t.Fatal(err)
	}
	svc, err := odata.NewService(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterEntity(&AuditParent{}); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterEntity(&AuditChild{}); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetPolicy(auditPolicy{}); err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{"Authorization": "Bearer fixture"}
	for _, path := range []string{"/AuditChildren", "/AuditParents(1)/Children", "/AuditParents?$expand=Children", "/AuditParents(1)?$expand=Children"} {
		t.Run(path, func(t *testing.T) {
			res := authorizationRequest(svc, http.MethodGet, path, "", headers)
			if res.Code != http.StatusForbidden || strings.Contains(res.Body.String(), "fixture-child") {
				t.Errorf("want forbidden without child data, got %d: %s", res.Code, res.Body.String())
			}
		})
	}
}

type auditRowFilter struct{}

func (auditRowFilter) Authorize(_ odata.AuthContext, _ odata.ResourceDescriptor, _ odata.Operation) odata.Decision {
	return odata.Allow()
}
func (auditRowFilter) QueryFilter(_ odata.AuthContext, resource odata.ResourceDescriptor, _ odata.Operation) (*odata.FilterExpression, error) {
	if resource.EntitySetName == "AuditChildren" {
		return &odata.FilterExpression{Property: "Id", Operator: "eq", Value: -1}, nil
	}
	return nil, nil
}

func TestNavigationHonorsPolicyQueryFilter(t *testing.T) {
	db := openAuthorizationDB(t, sqlite.Open(":memory:"))
	if err := db.AutoMigrate(&AuditParent{}, &AuditChild{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&AuditParent{ID: 1, Children: []AuditChild{{ID: 1, Label: "fixture-child"}}}).Error; err != nil {
		t.Fatal(err)
	}
	svc, err := odata.NewService(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterEntity(&AuditParent{}); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterEntity(&AuditChild{}); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetPolicy(auditRowFilter{}); err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{"Authorization": "Bearer fixture"}
	for _, tc := range []struct {
		path     string
		status   int
		contains string
	}{
		{"/AuditChildren", http.StatusOK, `"value":[]`},
		{"/AuditChildren/$ref", http.StatusOK, `"value":[]`},
		{"/AuditParents(1)/Children", http.StatusOK, `"value":[]`},
		{"/AuditParents(1)/Children?$top=1", http.StatusOK, `"value":[]`},
		{"/AuditParents(1)/Children/$ref", http.StatusOK, `"value":[]`},
		{"/AuditParents(1)/Children/$count", http.StatusOK, "0"},
		{"/AuditParents(1)/Children(1)", http.StatusNotFound, ""},
		{"/AuditParents?$expand=Children", http.StatusOK, `"Children":[]`},
		{"/AuditParents(1)?$expand=Children", http.StatusOK, `"Children":[]`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			res := authorizationRequest(svc, http.MethodGet, tc.path, "", headers)
			body := res.Body.String()
			if res.Code != tc.status || !strings.Contains(body, tc.contains) || strings.Contains(body, "fixture-child") {
				t.Errorf("want status %d and %q without child data, got %d: %s", tc.status, tc.contains, res.Code, body)
			}
		})
	}
}

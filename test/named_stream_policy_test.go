package odata_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	odata "github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
)

// A configured application policy and hooks are Go API contracts not
// observable through the generic reference service.
type NamedStreamFixture struct {
	ID               uint     `json:"ID" gorm:"primaryKey" odata:"key"`
	Name             string   `json:"Name"`
	Photo            struct{} `json:"-" gorm:"-" odata:"stream"`
	PhotoContent     []byte   `json:"-"`
	PhotoContentType string   `json:"-"`
}

func (NamedStreamFixture) EntitySetName() string { return "NamedStreamFixtures" }
func (NamedStreamFixture) ODataBeforeReadEntityGeneric(_ context.Context, r *http.Request, _ *odata.QueryOptions) error {
	if r.Header.Get("X-Fixture-Read-Rule") == "deny" {
		return fmt.Errorf("fixture read denied")
	}
	return nil
}
func TestNamedStreamUsesConfiguredPolicy(t *testing.T) {
	db := openAuthorizationDB(t, sqlite.Open(":memory:"))
	if err := db.AutoMigrate(&NamedStreamFixture{}); err != nil {
		t.Fatal(err)
	}
	original := NamedStreamFixture{ID: 1, Name: "fixture", PhotoContent: []byte("original"), PhotoContentType: "text/plain"}
	if err := db.Create(&original).Error; err != nil {
		t.Fatal(err)
	}
	svc, err := odata.NewService(db)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.RegisterEntity(&NamedStreamFixture{}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, method, rule string
		policy             navMediaPolicy
		status             int
	}{
		{"read allowed", http.MethodGet, "", navMediaPolicy{}, http.StatusOK},
		{"read scoped", http.MethodGet, "", navMediaPolicy{filter: "NamedStreamFixtures"}, http.StatusNotFound},
		{"read denied", http.MethodGet, "", navMediaPolicy{deny: "NamedStreamFixtures"}, http.StatusForbidden},
		{"read hook", http.MethodGet, "deny", navMediaPolicy{}, http.StatusForbidden},
		{"write scoped", http.MethodPut, "", navMediaPolicy{filter: "NamedStreamFixtures"}, http.StatusNotFound},
		{"write denied", http.MethodPut, "", navMediaPolicy{deny: "NamedStreamFixtures"}, http.StatusForbidden},
		{"write allowed", http.MethodPut, "", navMediaPolicy{}, http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := svc.SetPolicy(tc.policy); err != nil {
				t.Fatal(err)
			}
			body := ""
			if tc.method == http.MethodPut {
				body = "updated"
			}
			res := authorizationRequest(svc, tc.method, "/NamedStreamFixtures(1)/Photo", body, map[string]string{"Authorization": "Bearer fixture", "Accept": "text/plain", "Content-Type": "text/plain", "X-Fixture-Read-Rule": tc.rule})
			if res.Code != tc.status {
				t.Fatalf("status %d, want %d", res.Code, tc.status)
			}
			var stored NamedStreamFixture
			if err := db.First(&stored, 1).Error; err != nil {
				t.Fatal(err)
			}
			want := "original"
			if tc.name == "write allowed" {
				want = "updated"
			}
			if string(stored.PhotoContent) != want || stored.Name != original.Name {
				t.Fatalf("unexpected resulting fixture state: %q, %q", stored.Name, stored.PhotoContent)
			}
			if tc.name == "read allowed" && res.Body.String() != "original" {
				t.Fatal("incorrect stream")
			}
		})
	}
}

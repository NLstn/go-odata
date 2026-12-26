package odata_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	odata "github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
)

// Unlike the protocol suite, this test configures a Go Policy and therefore
// checks the library's application-level authorization contract.
type NavMediaParent struct {
	ID      uint          `json:"ID" gorm:"primaryKey" odata:"key"`
	MediaID *uint         `json:"MediaID" odata:"nullable"`
	Media   *NavMediaItem `json:"Media,omitempty" gorm:"foreignKey:MediaID;references:ID"`
}

type NavMediaItem struct {
	ID       uint   `json:"ID" gorm:"primaryKey" odata:"key"`
	Type     string `json:"Type"`
	Contents []byte `json:"-"`
}

func (NavMediaParent) EntitySetName() string        { return "NavMediaParents" }
func (NavMediaItem) EntitySetName() string          { return "NavMediaItems" }
func (NavMediaItem) HasStream() bool                { return true }
func (m *NavMediaItem) GetMediaContent() []byte     { return m.Contents }
func (m *NavMediaItem) GetMediaContentType() string { return m.Type }

// These are ordinary application hooks on the disposable fixture, not an
// alternate read path. A raw stream must not ignore their restrictions.
func (NavMediaParent) ODataBeforeReadEntityGeneric(_ context.Context, r *http.Request, opts *odata.QueryOptions) error {
	switch r.Header.Get("X-Fixture-Read-Rule") {
	case "parent-deny":
		return fmt.Errorf("fixture parent read denied")
	case "parent-filter":
		opts.Filter = &odata.FilterExpression{Property: "ID", Operator: "eq", Value: 999}
	}
	return nil
}

func (NavMediaItem) ODataBeforeReadEntityGeneric(_ context.Context, r *http.Request, opts *odata.QueryOptions) error {
	switch r.Header.Get("X-Fixture-Read-Rule") {
	case "target-deny":
		return fmt.Errorf("fixture media read denied")
	case "target-filter":
		opts.Filter = &odata.FilterExpression{Property: "ID", Operator: "eq", Value: 999}
	}
	return nil
}

func (NavMediaItem) ODataAfterReadEntityGeneric(_ context.Context, r *http.Request, _ *odata.QueryOptions, _ interface{}) (interface{}, error) {
	if r.Header.Get("X-Fixture-Read-Rule") == "replacement" {
		return map[string]interface{}{"ID": 7}, nil
	}
	return nil, nil
}

type navMediaPolicy struct {
	deny   string
	filter string
}

func (p navMediaPolicy) Authorize(_ odata.AuthContext, resource odata.ResourceDescriptor, _ odata.Operation) odata.Decision {
	if p.deny == resource.EntitySetName {
		return odata.Deny("fixture policy denies resource")
	}
	if p.deny == "target-key" && resource.EntitySetName == "NavMediaItems" &&
		fmt.Sprint(resource.KeyValues["ID"]) == "7" {
		return odata.Deny("fixture policy denies specified media key")
	}
	return odata.Allow()
}

func (p navMediaPolicy) QueryFilter(_ odata.AuthContext, resource odata.ResourceDescriptor, _ odata.Operation) (*odata.FilterExpression, error) {
	if p.filter == resource.EntitySetName {
		return &odata.FilterExpression{Property: "ID", Operator: "eq", Value: 999}, nil
	}
	return nil, nil
}

func TestMediaNavigationHonorsConfiguredPolicy(t *testing.T) {
	db := openAuthorizationDB(t, sqlite.Open(":memory:"))
	if err := db.AutoMigrate(&NavMediaItem{}, &NavMediaParent{}); err != nil {
		t.Fatal(err)
	}
	media := NavMediaItem{ID: 7, Type: "image/png", Contents: []byte("controlled-fixture-stream")}
	if err := db.Create(&media).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&NavMediaParent{ID: 1, MediaID: &media.ID}).Error; err != nil {
		t.Fatal(err)
	}
	svc, err := odata.NewService(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterEntity(&NavMediaParent{}); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterEntity(&NavMediaItem{}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		policy navMediaPolicy
		status int
	}{
		{"allowed", navMediaPolicy{}, http.StatusOK},
		{"parent policy", navMediaPolicy{deny: "NavMediaParents"}, http.StatusForbidden},
		{"target policy", navMediaPolicy{deny: "NavMediaItems"}, http.StatusForbidden},
		{"target key policy", navMediaPolicy{deny: "target-key"}, http.StatusForbidden},
		{"parent scope", navMediaPolicy{filter: "NavMediaParents"}, http.StatusNotFound},
		{"target scope", navMediaPolicy{filter: "NavMediaItems"}, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := svc.SetPolicy(tc.policy); err != nil {
				t.Fatal(err)
			}
			res := authorizationRequest(svc, http.MethodGet, "/NavMediaParents(1)/Media/$value", "", map[string]string{
				"Authorization": "Bearer fixture", "Accept": "image/png",
			})
			if res.Code != tc.status {
				t.Fatalf("status %d, want %d", res.Code, tc.status)
			}
			if tc.status == http.StatusOK {
				if res.Header().Get("Content-Type") != media.Type || res.Body.String() != string(media.Contents) {
					t.Fatal("authorized media response does not match fixture")
				}
			} else if strings.Contains(res.Body.String(), string(media.Contents)) {
				t.Fatal("denied media response included fixture bytes")
			}
		})
	}
	if err := svc.SetPolicy(navMediaPolicy{}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		rule   string
		status int
	}{
		{"parent-deny", http.StatusForbidden},
		{"target-deny", http.StatusForbidden},
		{"parent-filter", http.StatusNotFound},
		{"target-filter", http.StatusNotFound},
		{"replacement", http.StatusNotImplemented},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			res := authorizationRequest(svc, http.MethodGet, "/NavMediaParents(1)/Media/$value", "", map[string]string{
				"Authorization": "Bearer fixture", "Accept": "image/png", "X-Fixture-Read-Rule": tc.rule,
			})
			if res.Code != tc.status || strings.Contains(res.Body.String(), string(media.Contents)) {
				t.Fatalf("restricted read status %d, want %d without fixture stream", res.Code, tc.status)
			}
		})
	}

}

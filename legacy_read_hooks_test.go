package odata

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"gorm.io/gorm"
)

type legacyHookEntity struct {
	ID int `json:"ID" gorm:"primaryKey" odata:"key"`
}

func (*legacyHookEntity) ODataBeforeReadCollection(context.Context, *http.Request, *QueryOptions) ([]func(*gorm.DB) *gorm.DB, error) {
	return nil, nil
}

type legacyAfterHookEntity struct {
	ID int `json:"ID" gorm:"primaryKey" odata:"key"`
}

func (legacyAfterHookEntity) ODataAfterReadEntity(context.Context, *http.Request, *QueryOptions, any) (any, error) {
	return nil, nil
}

type migratedHookEntity struct {
	ID int `json:"ID" gorm:"primaryKey" odata:"key"`
}

func (*migratedHookEntity) ODataBeforeReadCollection(context.Context, *http.Request, *QueryOptions) ([]func(*gorm.DB) *gorm.DB, error) {
	return nil, nil
}

func (migratedHookEntity) ODataBeforeReadCollectionGeneric(context.Context, *http.Request, *QueryOptions) error {
	return nil
}

type mismatchedReplacementEntity struct {
	ID int `json:"ID" gorm:"primaryKey" odata:"key"`
}

func (*mismatchedReplacementEntity) ODataBeforeReadEntity(context.Context, *http.Request, *QueryOptions) ([]func(*gorm.DB) *gorm.DB, error) {
	return nil, nil
}

func (*mismatchedReplacementEntity) ODataBeforeReadEntityGeneric() error {
	return nil
}

type unrelatedReplacementEntity struct {
	ID int `json:"ID" gorm:"primaryKey" odata:"key"`
}

func (*unrelatedReplacementEntity) ODataAfterReadCollection(context.Context, *http.Request, *QueryOptions, any) (any, error) {
	return nil, nil
}

func (*unrelatedReplacementEntity) ODataBeforeReadCollectionGeneric(context.Context, *http.Request, *QueryOptions) error {
	return nil
}

func TestRegistrationRejectsUnmigratedReadHooks(t *testing.T) {
	tests := []struct {
		name      string
		register  func(*Service) error
		oldMethod string
	}{
		{"entity pointer receiver with value argument", func(s *Service) error {
			return s.RegisterEntity(legacyHookEntity{})
		}, "ODataBeforeReadCollection"},
		{"singleton value receiver with pointer argument", func(s *Service) error {
			return s.RegisterSingleton(&legacyAfterHookEntity{}, "Company")
		}, "ODataAfterReadEntity"},
		{"virtual entity with invalid replacement", func(s *Service) error {
			return s.RegisterVirtualEntity(&mismatchedReplacementEntity{})
		}, "ODataBeforeReadEntity"},
		{"entity with a different generic hook", func(s *Service) error {
			return s.RegisterEntity(&unrelatedReplacementEntity{})
		}, "ODataAfterReadCollection"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			service, err := NewService(setupTestDB(t))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = service.Close() })
			err = tc.register(service)
			if err == nil || !strings.Contains(err.Error(), "legacy read hook "+tc.oldMethod) ||
				!strings.Contains(err.Error(), tc.oldMethod+"Generic") {
				t.Fatalf("expected migration error for %s, got %v", tc.oldMethod, err)
			}
			if len(service.entities) != 0 || len(service.handlers) != 0 {
				t.Fatal("failed registration must not add metadata or a handler")
			}
		})
	}
}

func TestRegistrationAcceptsMigratedReadHooks(t *testing.T) {
	service, err := NewService(setupTestDB(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	if err := service.RegisterEntity(&migratedHookEntity{}); err != nil {
		t.Fatalf("a corresponding generic hook must be accepted: %v", err)
	}
}

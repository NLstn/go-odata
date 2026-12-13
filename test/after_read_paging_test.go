package odata_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
)

type AfterReadPageRow struct {
	ID   int    `json:"ID" gorm:"primaryKey"`
	Name string `json:"Name"`
}

func (AfterReadPageRow) ODataAfterReadCollectionGeneric(_ context.Context, r *http.Request, _ *odata.QueryOptions, result any) (any, error) {
	rows := append([]AfterReadPageRow(nil), result.([]AfterReadPageRow)...)
	if r.Header.Get("X-Test-Replacement") == "oversized" {
		return append(rows, AfterReadPageRow{ID: 99}), nil
	}
	for i := range rows {
		rows[i].Name = "redacted"
	}
	return rows, nil
}

func TestAfterReadReplacementPaging(t *testing.T) {
	db := openAuthorizationDB(t, sqlite.Open(":memory:"))
	if err := db.AutoMigrate(&AfterReadPageRow{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&[]AfterReadPageRow{{ID: 1}, {ID: 2}, {ID: 3}}).Error; err != nil {
		t.Fatal(err)
	}
	svc, err := odata.NewServiceWithConfig(db, odata.ServiceConfig{MaxPageSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if err := svc.RegisterEntity(&AfterReadPageRow{}); err != nil {
		t.Fatal(err)
	}

	for _, version := range []string{"4.0", "4.01", "4.02"} {
		t.Run(version, func(t *testing.T) {
			headers := map[string]string{"OData-MaxVersion": version}
			for _, path := range []string{"/AfterReadPageRows", "/AfterReadPageRows/$ref", "/AfterReadPageRows?$top=1", "/AfterReadPageRows/$ref?$top=1"} {
				headers["X-Test-Replacement"] = "oversized"
				got := authorizationRequest(svc, http.MethodGet, path, "", headers)
				if got.Code != http.StatusInternalServerError || strings.Contains(got.Body.String(), "nextLink") {
					t.Fatalf("%s: expected an error instead of a partial page, got %d %s", path, got.Code, got.Body)
				}
			}

			delete(headers, "X-Test-Replacement")
			type page struct {
				Value []AfterReadPageRow `json:"value"`
				Next  string             `json:"@odata.nextLink"`
			}
			read := func(path string) page {
				t.Helper()
				w := authorizationRequest(svc, http.MethodGet, path, "", headers)
				var p page
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &p) != nil {
					t.Fatalf("%s: %d %s", path, w.Code, w.Body)
				}
				return p
			}
			first := read("/AfterReadPageRows?$orderby=ID")
			if len(first.Value) != 2 || first.Value[0] != (AfterReadPageRow{ID: 1, Name: "redacted"}) ||
				first.Value[1] != (AfterReadPageRow{ID: 2, Name: "redacted"}) || first.Next == "" {
				t.Fatalf("unexpected first page: %+v", first)
			}
			last := read(first.Next)
			if len(last.Value) != 1 || last.Value[0] != (AfterReadPageRow{ID: 3, Name: "redacted"}) || last.Next != "" {
				t.Fatalf("unexpected last page: %+v", last)
			}
		})
	}
}

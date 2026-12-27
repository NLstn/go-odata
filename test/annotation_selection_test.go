package odata_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
)

type SelectedAnnotationFixture struct {
	ID   int    `json:"ID" gorm:"primaryKey" odata:"key"`
	Name string `json:"Name"`
}

func annotationFixtureView(r *http.Request) map[string]interface{} {
	result := map[string]interface{}{"ID": 1, "Name": "visible", "@Org.OData.Core.V1.Description": "hook-specific description"}
	switch r.Header.Get("X-Fixture-View") {
	case "redacted":
	case "alias":
		result["@Core.LongDescription"] = "actual runtime annotation"
	default:
		result["@Org.OData.Core.V1.LongDescription"] = "actual runtime annotation"
	}
	return result
}
func (SelectedAnnotationFixture) ODataAfterReadEntityGeneric(_ context.Context, r *http.Request, _ *odata.QueryOptions, data interface{}) (interface{}, error) {
	return annotationFixtureView(r), nil
}
func (SelectedAnnotationFixture) ODataAfterReadCollectionGeneric(_ context.Context, r *http.Request, _ *odata.QueryOptions, data interface{}) (interface{}, error) {
	return []map[string]interface{}{annotationFixtureView(r)}, nil
}

// The portable suite cannot install arbitrary app-provided read hooks or
// snapshot configurations. Check authorized runtime annotation values through
// the public API rather than guessing them from the declared model.
func TestSelectedAnnotationsPreserveRuntimeValues(t *testing.T) {
	for _, cached := range []bool{false, true} {
		name := "uncached"
		if cached {
			name = "cached"
		}
		t.Run(name, func(t *testing.T) {
			db := openAuthorizationDB(t, sqlite.Open(":memory:"))
			if err := db.AutoMigrate(&SelectedAnnotationFixture{}); err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&SelectedAnnotationFixture{ID: 1, Name: "visible"}).Error; err != nil {
				t.Fatal(err)
			}
			svc, err := odata.NewService(db)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = svc.Close() })
			if cached {
				err = svc.RegisterEntity(&SelectedAnnotationFixture{}, odata.EntityCacheConfig{Level: odata.CacheLevelFull, TTL: time.Minute})
			} else {
				err = svc.RegisterEntity(&SelectedAnnotationFixture{})
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = svc.RegisterEntityAnnotation("SelectedAnnotationFixtures", "Org.OData.Core.V1.Description", "static description"); err != nil {
				t.Fatal(err)
			}
			for _, version := range []string{"4.01", "4.02"} {
				for _, single := range []bool{false, true} {
					for _, level := range []string{"full", "minimal", "none"} {
						for _, view := range []string{"", "redacted", "alias", ""} {
							path := "/SelectedAnnotationFixtures"
							if single {
								path += "(1)"
							}
							path += "?" + url.Values{"$select": {"Name,@Org.OData.Core.V1.Description,@Org.OData.Core.V1.LongDescription"}}.Encode()
							w := authorizationRequest(svc, http.MethodGet, path, "", map[string]string{"OData-Version": version, "OData-MaxVersion": version, "X-Fixture-View": view, "Accept": "application/json;odata.metadata=" + level, "Prefer": `odata.include-annotations="-*"`})
							var obj map[string]interface{}
							if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &obj) != nil {
								t.Fatalf("%d %s", w.Code, w.Body)
							}
							if !single {
								obj = obj["value"].([]interface{})[0].(map[string]interface{})
							}
							if obj["Name"] != "visible" || obj["@Org.OData.Core.V1.Description"] != "hook-specific description" {
								t.Fatalf("actual hook value lost: %v", obj)
							}
							value, present := obj["@Org.OData.Core.V1.LongDescription"]
							if alias, exists := obj["@Core.LongDescription"]; exists {
								if present {
									t.Fatalf("duplicate alias and namespace representations")
								}
								value, present = alias, true
							}
							if view == "redacted" {
								if present {
									t.Fatalf("redacted annotation restored: %v", obj)
								}
							} else if !present || value != "actual runtime annotation" {
								t.Fatalf("actual dynamic annotation lost: %v", obj)
							}
						}
					}
				}
			}
		})
	}
}

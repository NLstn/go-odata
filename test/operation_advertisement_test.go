package odata_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
)

type AdvertisementFixture struct {
	ID   int    `json:"ID" gorm:"primaryKey" odata:"key"`
	Name string `json:"Name"`
}

func (AdvertisementFixture) ODataAfterReadEntityGeneric(_ context.Context, r *http.Request, _ *odata.QueryOptions, data interface{}) (interface{}, error) {
	if r.Header.Get("X-Fixture-View") == "redacted" {
		return map[string]interface{}{"Name": "visible"}, nil
	}
	return nil, nil
}
func (AdvertisementFixture) ODataAfterReadCollectionGeneric(_ context.Context, r *http.Request, _ *odata.QueryOptions, data interface{}) (interface{}, error) {
	if r.Header.Get("X-Fixture-View") == "redacted" {
		return []map[string]interface{}{{"Name": "visible"}}, nil
	}
	return nil, nil
}

type advertisementPolicy struct{}

func (advertisementPolicy) Authorize(_ odata.AuthContext, resource odata.ResourceDescriptor, op odata.Operation) odata.Decision {
	if (op == odata.OperationAction || op == odata.OperationFunction) && len(resource.PropertyPath) == 1 && resource.PropertyPath[0] == "PrivateAction" {
		return odata.Deny("not available")
	}
	return odata.Allow()
}

// Generic compliance servers cannot install application-owned operation
// handlers, authorization policies or redaction hooks. Exercise that public
// API contract with disposable records and no operation execution.
func TestSelectedOperationAdvertisementsRespectAccessAndHooks(t *testing.T) {
	for _, cached := range []bool{false, true} {
		name := "uncached"
		if cached {
			name = "cached"
		}
		t.Run(name, func(t *testing.T) {
			db := openAuthorizationDB(t, sqlite.Open(":memory:"))
			if err := db.AutoMigrate(&AdvertisementFixture{}); err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&AdvertisementFixture{ID: 1, Name: "visible"}).Error; err != nil {
				t.Fatal(err)
			}
			svc, err := odata.NewService(db)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = svc.Close() })
			if err = svc.SetNamespace("Acme.Audit"); err != nil {
				t.Fatal(err)
			}
			if cached {
				err = svc.RegisterEntity(&AdvertisementFixture{}, odata.EntityCacheConfig{Level: odata.CacheLevelFull, TTL: time.Minute})
			} else {
				err = svc.RegisterEntity(&AdvertisementFixture{})
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = svc.SetPolicy(advertisementPolicy{}); err != nil {
				t.Fatal(err)
			}
			var executions atomic.Int32
			for _, name := range []string{"PublicAction", "PrivateAction"} {
				if err = svc.RegisterAction(odata.ActionDefinition{Name: name, IsBound: true, EntitySet: "AdvertisementFixtures", Handler: func(w http.ResponseWriter, _ *http.Request, _ interface{}, _ map[string]interface{}) error {
					executions.Add(1)
					w.WriteHeader(204)
					return nil
				}}); err != nil {
					t.Fatal(err)
				}
			}
			if err = svc.RegisterFunction(odata.FunctionDefinition{Name: "ReadProbe", IsBound: true, EntitySet: "AdvertisementFixtures", Parameters: []odata.ParameterDefinition{{Name: "value", Type: reflect.TypeOf(int64(0)), Required: true}}, ReturnType: reflect.TypeOf(int64(0)), Handler: func(_ http.ResponseWriter, _ *http.Request, _ interface{}, _ map[string]interface{}) (interface{}, error) {
				executions.Add(1)
				return int64(1), nil
			}}); err != nil {
				t.Fatal(err)
			}
			for _, version := range []string{"4.0", "4.01", "4.02"} {
				for _, single := range []bool{false, true} {
					for _, view := range []string{"", "redacted", ""} {
						path := "/AdvertisementFixtures"
						if single {
							path += "(1)"
						}
						path += "?" + url.Values{"$select": {"Name,Acme.Audit.*"}}.Encode()
						w := authorizationRequest(svc, http.MethodGet, path, "", map[string]string{"OData-Version": version, "OData-MaxVersion": version, "X-Fixture-View": view, "Accept": "application/json;odata.metadata=full"})
						var obj map[string]interface{}
						if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &obj) != nil {
							t.Fatalf("%d %s", w.Code, w.Body)
						}
						if !single {
							obj = obj["value"].([]interface{})[0].(map[string]interface{})
						}
						if obj["Name"] != "visible" {
							t.Fatalf("requested field lost")
						}
						if _, exists := obj["#Acme.Audit.PrivateAction"]; exists {
							t.Fatalf("denied action was advertised")
						}
						for _, key := range []string{"#Acme.Audit.PublicAction", "#Acme.Audit.ReadProbe(value)"} {
							ad, exists := obj[key]
							if view == "redacted" {
								if exists {
									t.Fatalf("advertisement disclosed a redacted binding key: %v", ad)
								}
							} else {
								info, ok := ad.(map[string]interface{})
								if !ok || info["target"] == nil || info["title"] == nil {
									t.Fatalf("missing allowed advertisement %s: %v", key, obj)
								}
							}
						}
					}
				}
			}
			if executions.Load() != 0 {
				t.Fatalf("GET executed %d operation handlers", executions.Load())
			}
		})
	}
}

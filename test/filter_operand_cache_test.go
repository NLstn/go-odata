package odata_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"testing"
	"time"

	odata "github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
)

// The reference service cannot enable the application's snapshot cache.
// Verify warm-cache requests use matching operand semantics, and unsupported
// property-to-property predicates fall back to SQL without changing the value.
func TestFilterOperandIdentityWithCache(t *testing.T) {
	for _, cacheOn := range []bool{false, true} {
		t.Run(fmt.Sprintf("cache=%v", cacheOn), func(t *testing.T) {
			db := openAuthorizationDB(t, sqlite.Open(":memory:"))
			if e := db.AutoMigrate(&ProductWithCost{}); e != nil {
				t.Fatal(e)
			}
			products := []ProductWithCost{{ID: 1, Name: "Name", Price: 100, Cost: 50}, {ID: 2, Name: "Other", Price: 75, Cost: 75}, {ID: 3, Name: "Price", Price: 60, Cost: 80}}
			if e := db.Create(&products).Error; e != nil {
				t.Fatal(e)
			}
			svc, e := odata.NewService(db)
			if e != nil {
				t.Fatal(e)
			}
			t.Cleanup(func() { _ = svc.Close() })
			if cacheOn {
				e = svc.RegisterEntity(&ProductWithCost{}, odata.EntityCacheConfig{Level: odata.CacheLevelFull, TTL: time.Minute})
			} else {
				e = svc.RegisterEntity(&ProductWithCost{})
			}
			if e != nil {
				t.Fatal(e)
			}
			warm := authorizationRequest(svc, http.MethodGet, "/ProductWithCosts", "", nil)
			if warm.Code != 200 {
				t.Fatalf("warm: %d %s", warm.Code, warm.Body)
			}
			for _, version := range []string{"4.0", "4.01", "4.02"} {
				for _, tc := range []struct {
					expr, alias string
					want        []uint
				}{
					{"Name eq 'Name'", "", []uint{1}},
					{"Name ne 'Name'", "", []uint{2, 3}},
					{"Name eq Name", "", []uint{1, 2, 3}},
					{"Price gt Cost", "", []uint{1}},
					{"Price eq Cost", "", []uint{2}},
					{"Name eq @p", "'Price'", []uint{3}},
					{"concat(Name,'') eq 'Name'", "", []uint{1}},
				} {
					q := url.Values{"$filter": {tc.expr}, "$orderby": {"ID"}}
					if tc.alias != "" {
						q.Set("@p", tc.alias)
					}
					w := authorizationRequest(svc, http.MethodGet, "/ProductWithCosts?"+q.Encode(), "", map[string]string{"OData-MaxVersion": version})
					var body struct{ Value []ProductWithCost }
					if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
						t.Fatalf("%s %s: %d %s", version, tc.expr, w.Code, w.Body)
					}
					got := make([]uint, 0, len(body.Value))
					for _, p := range body.Value {
						got = append(got, p.ID)
					}
					if !reflect.DeepEqual(got, tc.want) {
						t.Fatalf("%s %s: rows %v want %v", version, tc.expr, got, tc.want)
					}
				}
			}
		})
	}
}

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

type FunctionOperandFixture struct {
	ID     int32  `json:"ID" gorm:"primaryKey;autoIncrement:false" odata:"key"`
	Label  string `json:"Label" gorm:"column:mapped_label;not null"`
	Suffix string `json:"Suffix" gorm:"column:mapped_suffix;not null"`
}

// The portable compliance service cannot use application-defined column names
// or a configured snapshot cache. Exercise both through the public HTTP API.
func TestFunctionOperandIdentityWithCache(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprintf("cache=%v", on), func(t *testing.T) {
			db := openAuthorizationDB(t, sqlite.Open(":memory:"))
			if e := db.AutoMigrate(&FunctionOperandFixture{}); e != nil {
				t.Fatal(e)
			}
			if e := db.Create(&[]FunctionOperandFixture{{ID: 1, Label: "Alpha", Suffix: "One"}, {ID: 2, Label: "Beta", Suffix: "Two"}}).Error; e != nil {
				t.Fatal(e)
			}
			svc, e := odata.NewService(db)
			if e != nil {
				t.Fatal(e)
			}
			t.Cleanup(func() { _ = svc.Close() })
			if on {
				e = svc.RegisterEntity(&FunctionOperandFixture{}, odata.EntityCacheConfig{Level: odata.CacheLevelFull, TTL: time.Minute})
			} else {
				e = svc.RegisterEntity(&FunctionOperandFixture{})
			}
			if e != nil {
				t.Fatal(e)
			}
			if w := authorizationRequest(svc, http.MethodGet, "/FunctionOperandFixtures", "", nil); w.Code != 200 {
				t.Fatalf("warm: %d %s", w.Code, w.Body)
			}
			for _, v := range []string{"4.0", "4.01", "4.02"} {
				for _, tc := range []struct {
					expr string
					want []int32
				}{
					{"concat(Label,'Suffix') eq 'AlphaSuffix'", []int32{1}},
					{"concat(Label,Suffix) eq 'AlphaOne'", []int32{1}},
					{"concat('X',Label) eq 'XBeta'", []int32{2}},
					{"contains(Label,'Alpha') eq true", []int32{1}},
					{"contains(Label,'Alpha') eq false", []int32{2}},
					{"contains(Label,null) eq null", []int32{1, 2}},
					{"not contains(Label,null)", []int32{}},
				} {
					q := url.Values{"$filter": {tc.expr}, "$orderby": {"ID"}}
					w := authorizationRequest(svc, http.MethodGet, "/FunctionOperandFixtures?"+q.Encode(), "", map[string]string{"OData-MaxVersion": v})
					var body struct{ Value []FunctionOperandFixture }
					if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
						t.Fatalf("%s %s: %d %s", v, tc.expr, w.Code, w.Body)
					}
					got := make([]int32, 0, len(body.Value))
					for _, row := range body.Value {
						got = append(got, row.ID)
					}
					if !reflect.DeepEqual(got, tc.want) {
						t.Fatalf("%s %s: got %v want %v", v, tc.expr, got, tc.want)
					}
				}
			}
		})
	}
}

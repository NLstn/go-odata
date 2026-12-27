package odata_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"testing"
	"time"

	odata "github.com/nlstn/go-odata"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type NullFilterFixture struct {
	ID     int32   `json:"ID" gorm:"primaryKey;autoIncrement:false" odata:"key"`
	Number *int32  `json:"Number"`
	Label  *string `json:"Label"`
}

type nullFixturePolicy struct{}

func (nullFixturePolicy) Authorize(odata.AuthContext, odata.ResourceDescriptor, odata.Operation) odata.Decision {
	return odata.Allow()
}
func (nullFixturePolicy) QueryFilter(_ odata.AuthContext, resource odata.ResourceDescriptor, _ odata.Operation) (*odata.FilterExpression, error) {
	if resource.EntitySetName == "NullFilterFixtures" {
		return &odata.FilterExpression{Property: "Number", Operator: odata.OpNotEqual, Value: int32(1)}, nil
	}
	return nil, nil
}

// The portable reference service does not install application caches or policies.
// Check that cached client filters agree with native predicates and that the
// existing SQL authorization predicate is not widened by client null semantics.
func TestNullableFilterCacheAndPolicy(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprintf("cache=%v", on), func(t *testing.T) { testNullableFilterCacheAndPolicy(t, sqlite.Open(":memory:"), on) })
	}
}

func TestNullableFilterCacheAndPolicyPostgres(t *testing.T) {
	dsn := os.Getenv("ODATA_NULL_POLICY_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ODATA_NULL_POLICY_POSTGRES_DSN is not configured")
	}
	testNullableFilterCacheAndPolicy(t, postgres.Open(dsn), true)
}

func testNullableFilterCacheAndPolicy(t *testing.T, dialector gorm.Dialector, cache bool) {
	t.Helper()
	db := openAuthorizationDB(t, dialector)
	if e := db.AutoMigrate(&NullFilterFixture{}); e != nil {
		t.Fatal(e)
	}
	one, two := int32(1), int32(2)
	literal, other := "<nil>", "other"
	if e := db.Create(&[]NullFilterFixture{{ID: 1}, {ID: 2, Number: &one, Label: &literal}, {ID: 3, Number: &two, Label: &other}}).Error; e != nil {
		t.Fatal(e)
	}
	svc, e := odata.NewService(db)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if cache {
		e = svc.RegisterEntity(&NullFilterFixture{}, odata.EntityCacheConfig{Level: odata.CacheLevelFull, TTL: time.Minute})
	} else {
		e = svc.RegisterEntity(&NullFilterFixture{})
	}
	if e != nil {
		t.Fatal(e)
	}
	assert := func(version, expression string, want []int32) {
		t.Helper()
		q := url.Values{"$orderby": {"ID"}}
		if expression != "" {
			q.Set("$filter", expression)
		}
		w := authorizationRequest(svc, http.MethodGet, "/NullFilterFixtures?"+q.Encode(), "", map[string]string{"OData-MaxVersion": version})
		var body struct{ Value []NullFilterFixture }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("%s %s: %d %s", version, expression, w.Code, w.Body)
		}
		got := make([]int32, 0, len(body.Value))
		for _, row := range body.Value {
			got = append(got, row.ID)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s %s: got %v want %v", version, expression, got, want)
		}
	}
	for _, v := range []string{"4.0", "4.01", "4.02"} {
		assert(v, "", []int32{1, 2, 3})
		assert(v, "Number ne 1", []int32{1, 3})
		assert(v, "not (Number lt 2)", []int32{1, 3})
		assert(v, "Number ge null", []int32{1})
		assert(v, "Number eq Number", []int32{1, 2, 3})
		assert(v, "Label eq '<nil>'", []int32{2})
		assert(v, "Label eq null", []int32{1})
		assert(v, "not contains(Label,'other')", []int32{2})
		if v != "4.0" {
			assert(v, "Number in (null,2)", []int32{1, 3})
		}
	}
	if e = svc.SetPolicy(nullFixturePolicy{}); e != nil {
		t.Fatal(e)
	}
	for _, v := range []string{"4.0", "4.01", "4.02"} {
		assert(v, "Number ne 1", []int32{3})
		assert(v, "Number eq null", []int32{})
	}
}

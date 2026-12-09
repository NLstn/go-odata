package odata_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"testing"

	odata "github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
)

type ColumnScopeRecord struct {
	ID      int                `json:"ID" gorm:"primaryKey" odata:"key"`
	Code    string             `json:"Code"`
	GroupID *int               `json:"GroupID"`
	Group   *ColumnScopeGroup  `json:"Group" gorm:"foreignKey:GroupID;references:ID"`
	Config  *ColumnScopeConfig `json:"Config" gorm:"foreignKey:Code;references:Code"`
}

type ColumnScopeGroup struct {
	ID   int    `json:"ID" gorm:"primaryKey" odata:"key"`
	Code string `json:"Code"`
	Kind string `json:"Kind"`
}

type ColumnScopeConfig struct {
	Code string `json:"Code" gorm:"column:config_code;primaryKey" odata:"key"`
	Mode string `json:"Mode"`
}

func (ColumnScopeRecord) TableName() string { return "scope_records" }
func (ColumnScopeGroup) TableName() string  { return "scope_groups" }
func (ColumnScopeConfig) TableName() string { return "scope_config" }

type navigationColumnScope struct {
	filter *odata.FilterExpression
}

func (navigationColumnScope) Authorize(odata.AuthContext, odata.ResourceDescriptor, odata.Operation) odata.Decision {
	return odata.Allow()
}

func (p navigationColumnScope) QueryFilter(_ odata.AuthContext, entity odata.ResourceDescriptor, _ odata.Operation) (*odata.FilterExpression, error) {
	if entity.EntitySetName == "ColumnScopeRecords" {
		return p.filter, nil
	}
	return nil, nil
}

// The portable suite covers ordinary mixed-column filters. Keep this companion
// test here because the reference service does not install an application policy.
func TestNavigationFilterQualifiesRootPredicates(t *testing.T) {
	db := openAuthorizationDB(t, sqlite.Open(":memory:"))
	if err := db.AutoMigrate(&ColumnScopeRecord{}, &ColumnScopeGroup{}, &ColumnScopeConfig{}); err != nil {
		t.Fatal(err)
	}
	for _, rows := range []any{
		&[]ColumnScopeGroup{{ID: 1, Code: "other", Kind: "ready"}, {ID: 2, Code: "blue", Kind: "ready"}},
		&[]ColumnScopeConfig{{Code: "blue", Mode: "auto"}, {Code: "green", Mode: "auto"}},
	} {
		if err := db.Create(rows).Error; err != nil {
			t.Fatal(err)
		}
	}
	first, second := 1, 2
	rows := []ColumnScopeRecord{{ID: 1, Code: "blue", GroupID: &first}, {ID: 2, Code: "green", GroupID: &second}, {ID: 3, Code: "blue"}}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	svc, err := odata.NewService(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	for _, model := range []any{&ColumnScopeGroup{}, &ColumnScopeConfig{}, &ColumnScopeRecord{}} {
		if err := svc.RegisterEntity(model); err != nil {
			t.Fatal(err)
		}
	}
	for _, version := range []string{"4.0", "4.01", "4.02"} {
		t.Run(version, func(t *testing.T) {
			for _, tc := range []struct {
				name, query string
				filter      *odata.FilterExpression
				want        []int
			}{
				{"ordinary mixed filter", "Code eq 'blue' and Group/Kind eq 'ready'", nil, []int{1}},
				{"scoped with two joins", "Group/Kind eq 'ready' and Config/Mode eq 'auto'", &odata.FilterExpression{Property: "Code", Operator: "eq", Value: "blue"}, []int{1}},
				{"optional navigation", "Code eq 'blue' and Group/Kind eq null", nil, []int{3}},
				{"empty selection", "Group/Kind eq 'ready'", &odata.FilterExpression{Value: false}, []int{}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if err := svc.SetPolicy(navigationColumnScope{tc.filter}); err != nil {
						t.Fatal(err)
					}
					args := url.Values{"$filter": {tc.query}, "$count": {"true"}, "$orderby": {"ID"}}
					res := authorizationRequest(svc, http.MethodGet, "/ColumnScopeRecords?"+args.Encode(), "", map[string]string{"OData-MaxVersion": version})
					if res.Code != http.StatusOK {
						t.Fatalf("want 200, got %d: %s", res.Code, res.Body)
					}
					var body struct {
						Count *int `json:"@odata.count"`
						Value []struct{ ID int }
					}
					if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
						t.Fatal(err)
					}
					ids := make([]int, 0, len(body.Value))
					for _, row := range body.Value {
						ids = append(ids, row.ID)
					}
					if body.Count == nil || *body.Count != len(tc.want) || !reflect.DeepEqual(ids, tc.want) {
						t.Fatalf("want %v and matching count; got %s", tc.want, res.Body)
					}
				})
			}
		})
	}
}

package odata_test

import (
	"database/sql/driver"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	odata "github.com/nlstn/go-odata"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

type databaseStringArray []string

func (a *databaseStringArray) Scan(src interface{}) error {
	if src == nil {
		*a = nil
		return nil
	}
	var text []byte
	switch v := src.(type) {
	case string:
		text = []byte(v)
	case []byte:
		text = v
	default:
		return fmt.Errorf("unexpected TEXT[] source: %T", src)
	}
	return pgtype.NewMap().Scan(pgtype.TextArrayOID, pgtype.TextFormatCode, text, (*pgtype.FlatArray[string])(a))
}

func (a databaseStringArray) Value() (driver.Value, error) {
	if a == nil {
		return nil, nil
	}
	text, err := pgtype.NewMap().Encode(pgtype.TextArrayOID, pgtype.TextFormatCode, pgtype.FlatArray[string](a), nil)
	return string(text), err
}

func (databaseStringArray) GormDataType() string { return "string" }

func (databaseStringArray) GormDBDataType(db *gorm.DB, _ *schema.Field) string {
	if db.Dialector.Name() == "postgres" {
		return "text[]"
	}
	return "text"
}

// This type has the same persistence shape but a different wire contract.
type scalarStringArray databaseStringArray

func (a scalarStringArray) MarshalJSON() ([]byte, error) {
	return json.Marshal(strings.Join(a, ","))
}

func (a *scalarStringArray) Scan(src interface{}) error {
	return (*databaseStringArray)(a).Scan(src)
}

func (a scalarStringArray) Value() (driver.Value, error) { return databaseStringArray(a).Value() }
func (scalarStringArray) GormDataType() string           { return "string" }
func (scalarStringArray) GormDBDataType(db *gorm.DB, field *schema.Field) string {
	return databaseStringArray(nil).GormDBDataType(db, field)
}

type StringArrayMetadataCase struct {
	ID         int                 `json:"id" gorm:"primaryKey" odata:"key"`
	JiraIssues databaseStringArray `json:"jiraIssues" gorm:"column:jira_issues"`
	Bytes      []byte              `json:"bytes"`
	Custom     scalarStringArray   `json:"custom"`
}

func (StringArrayMetadataCase) TableName() string { return "string_array_metadata_cases" }

func TestDatabaseBackedStringArrayMetadata(t *testing.T) {
	runDatabaseBackedStringArrayMetadata(t, sqlite.Open(":memory:"))
}

func TestPostgresDatabaseBackedStringArrayMetadata(t *testing.T) {
	dsn := os.Getenv("ODATA_STRING_ARRAY_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ODATA_STRING_ARRAY_TEST_POSTGRES_DSN not set (requires a disposable PostgreSQL database)")
	}
	runDatabaseBackedStringArrayMetadata(t, postgres.Open(dsn))
}

// This uses the public service APIs but lives here because the shared
// compliance reference model does not exercise custom Go SQL adapters.
func runDatabaseBackedStringArrayMetadata(t *testing.T, dialector gorm.Dialector) {
	t.Helper()
	db := openAuthorizationDB(t, dialector)
	if err := db.AutoMigrate(&StringArrayMetadataCase{}); err != nil {
		t.Fatal(err)
	}
	fixtures := []StringArrayMetadataCase{
		{ID: 1, JiraIssues: databaseStringArray{"CFX-1", "with,comma"}, Bytes: []byte{0xff}, Custom: scalarStringArray{"custom", "scalar"}},
		{ID: 2, JiraIssues: databaseStringArray{}},
		{ID: 3, JiraIssues: nil},
	}
	if err := db.Create(&fixtures).Error; err != nil {
		t.Fatal(err)
	}
	service, err := odata.NewService(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := service.RegisterEntity(&StringArrayMetadataCase{}); err != nil {
		t.Fatal(err)
	}

	for _, version := range []string{"4.0", "4.01", "4.02"} {
		t.Run(version, func(t *testing.T) {
			request := func(path, accept string) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.Header.Set("Accept", accept)
				req.Header.Set("OData-MaxVersion", version)
				rec := httptest.NewRecorder()
				service.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s: got HTTP %d: %s", path, rec.Code, rec.Body)
				}
				return rec
			}
			t.Run("XML", func(t *testing.T) {
				rec := request("/$metadata", "application/xml")
				type property struct {
					Name     string `xml:"Name,attr"`
					Type     string `xml:"Type,attr"`
					Nullable string `xml:"Nullable,attr"`
				}
				var edmx struct {
					Entities []struct {
						Properties []property `xml:"Property"`
					} `xml:"DataServices>Schema>EntityType"`
				}
				if err := xml.Unmarshal(rec.Body.Bytes(), &edmx); err != nil {
					t.Fatal(err)
				}
				properties := make(map[string]property)
				for _, entity := range edmx.Entities {
					for _, p := range entity.Properties {
						properties[p.Name] = p
					}
				}
				if got := properties["jiraIssues"]; got.Type != "Collection(Edm.String)" || got.Nullable != "false" {
					t.Errorf("jiraIssues should be a collection of non-null strings, got %+v", got)
				}
				if properties["bytes"].Type != "Edm.Binary" || properties["custom"].Type != "Edm.String" {
					t.Errorf("binary and custom scalar should keep their types: %+v", properties)
				}
			})
			if version != "4.0" {
				t.Run("JSON metadata", func(t *testing.T) {
					rec := request("/$metadata", "application/json")
					var csdl map[string]json.RawMessage
					if err := json.Unmarshal(rec.Body.Bytes(), &csdl); err != nil {
						t.Fatal(err)
					}
					var fields map[string]interface{}
					for name, raw := range csdl {
						if strings.HasPrefix(name, "$") {
							continue
						}
						var namespace map[string]map[string]interface{}
						if json.Unmarshal(raw, &namespace) == nil {
							fields = namespace["StringArrayMetadataCase"]
						}
						if fields != nil {
							break
						}
					}
					p, _ := fields["jiraIssues"].(map[string]interface{})
					if p["$Collection"] != true || (p["$Type"] != nil && p["$Type"] != "Edm.String") || p["$Nullable"] != false {
						t.Errorf("jiraIssues should be a collection of non-null strings, got %v", p)
					}
					binary, _ := fields["bytes"].(map[string]interface{})
					custom, _ := fields["custom"].(map[string]interface{})
					if binary["$Type"] != "Edm.Binary" || binary["$Collection"] == true ||
						(custom["$Type"] != nil && custom["$Type"] != "Edm.String") || custom["$Collection"] == true {
						t.Errorf("binary and custom scalar should keep their types: %v, %v", binary, custom)
					}
				})
			}
			t.Run("entity payload", func(t *testing.T) {
				for _, suffix := range []string{"?$orderby=id", "?$orderby=id&$select=jiraIssues"} {
					rec := request("/StringArrayMetadataCases"+suffix, "application/json")
					var body struct {
						Value []struct {
							JiraIssues json.RawMessage `json:"jiraIssues"`
							Bytes      json.RawMessage `json:"bytes"`
							Custom     json.RawMessage `json:"custom"`
						} `json:"value"`
					}
					if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body.Value) != 3 {
						t.Fatalf("want three cases, got %s (%v)", rec.Body, err)
					}
					for i, want := range []string{`["CFX-1","with,comma"]`, "[]", "[]"} {
						if got := string(body.Value[i].JiraIssues); got != want {
							t.Errorf("case %d: want %s, got %s", i+1, want, got)
						}
					}
					if suffix == "?$orderby=id" && (string(body.Value[0].Bytes) != `"_w"` || string(body.Value[0].Custom) != `"custom,scalar"`) {
						t.Errorf("binary and custom scalar wire values changed: %s", rec.Body)
					}
				}
			})
			t.Run("property payload", func(t *testing.T) {
				rec := request("/StringArrayMetadataCases(3)/jiraIssues", "application/json")
				var body struct {
					Value json.RawMessage `json:"value"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || string(body.Value) != "[]" {
					t.Errorf("want an empty array, got %s (%v)", rec.Body, err)
				}
			})
		})
	}
}

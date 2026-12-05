package handlers

import (
	"reflect"
	"testing"
	"time"

	"github.com/nlstn/go-odata/internal/metadata"
)

func TestPostgresWireEntityCopiesOnlyNativeDateTimeOffsetValues(t *testing.T) {
	type row struct {
		Created time.Time
		Updated *time.Time
		Date    time.Time
		Custom  time.Time
	}
	local := time.Date(2024, 7, 1, 0, 30, 0, 0, time.FixedZone("summer", 7200))
	instant := local.UTC()
	md := &metadata.EntityMetadata{
		EntityType: reflect.TypeFor[row](),
		Properties: []metadata.PropertyMetadata{
			{Name: "Created", FieldName: "Created", EdmType: metadata.PrimitiveTypeDateTimeOffset},
			{Name: "Updated", FieldName: "Updated", EdmType: metadata.PrimitiveTypeDateTimeOffset},
			{Name: "Date", FieldName: "Date", EdmType: metadata.PrimitiveTypeDate},
			{Name: "Custom", FieldName: "Custom", EdmType: metadata.PrimitiveTypeDateTimeOffset, GormTag: "serializer:custom"},
		},
	}
	source := []row{{Created: local, Updated: &local, Date: local, Custom: local}, {Created: instant}}
	got := postgresWireEntity(reflect.ValueOf(source), md, 0).Interface().([]row)
	if got[0].Created != instant || *got[0].Updated != instant || got[0].Date != local || got[0].Custom != local {
		t.Fatalf("unexpected normalized entity: %+v", got[0])
	}
	if source[0].Created.Location() == time.UTC || source[0].Updated.Location() == time.UTC || got[1] != source[1] {
		t.Fatal("serialization changed the original row, or altered an already normalized row")
	}
	projected := map[string]interface{}{"Created": local, "Date": local, "Custom": local, "Computed": local}
	out := postgresWireEntity(reflect.ValueOf(projected), md, 0).Interface().(map[string]interface{})
	if out["Created"] != instant || out["Date"] != local || out["Custom"] != local || out["Computed"] != local || projected["Created"] != local {
		t.Fatalf("unexpected normalized projection: %v", out)
	}
}

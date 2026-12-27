package fastscan

import (
	"reflect"
	"testing"
)

type NullEmbeddedInner struct {
	Number  *int64
	Raw     []byte
	Payload Payload `gorm:"type:text"`
}
type NullEmbeddedDimensions struct {
	Length      float64
	Width       float64
	SampleCount *int64
	Inner       *NullEmbeddedInner `gorm:"embedded;embeddedPrefix:inner_"`
}
type NullEmbeddedRecord struct {
	ID         int                     `gorm:"primaryKey"`
	Dimensions *NullEmbeddedDimensions `gorm:"embedded;embeddedPrefix:dim_"`
}

func TestEmbeddedPointerPresenceUsesSQLNullness(t *testing.T) {
	db := openDB(t)
	if err := db.AutoMigrate(&NullEmbeddedRecord{}); err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	rows := []NullEmbeddedRecord{
		{ID: 1},
		{ID: 2, Dimensions: &NullEmbeddedDimensions{}},
		{ID: 3, Dimensions: &NullEmbeddedDimensions{SampleCount: &zero}},
		{ID: 4, Dimensions: &NullEmbeddedDimensions{Length: 2}},
		{ID: 5, Dimensions: &NullEmbeddedDimensions{Inner: &NullEmbeddedInner{Number: &zero, Raw: []byte{0}, Payload: Payload{Raw: "visible"}}}},
	}
	for i := range rows {
		if err := db.Create(&rows[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	var got []NullEmbeddedRecord
	if err := Find(db.Model(&NullEmbeddedRecord{}).Order("id"), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, rows) {
		t.Fatalf("presence changed: got %#v; want %#v", got, rows)
	}
	// Reuse a destination which previously contained a non-NULL object.
	var first NullEmbeddedRecord
	if err := First(db.Where("id = ?", 5), &first); err != nil {
		t.Fatal(err)
	}
	if first.Dimensions == nil || first.Dimensions.Inner == nil {
		t.Fatal("non-NULL nested embed missing")
	}
	first.ID = 0 // GORM treats a populated primary key as an extra filter.
	if err := First(db.Where("id = ?", 1), &first); err != nil {
		t.Fatal(err)
	}
	if first.Dimensions != nil {
		t.Fatalf("all-NULL data left a stale pointer: %+v", first.Dimensions)
	}
	// Reusing the slice's storage also must clear a previously present
	// embedded value when the full group is NULL.
	if err := Find(db.Model(&NullEmbeddedRecord{}).Order("id DESC"), &got); err != nil {
		t.Fatal(err)
	}
	for i, row := range rows {
		if !reflect.DeepEqual(got[len(rows)-1-i], row) {
			t.Fatalf("reused slice row %d changed", row.ID)
		}
	}
}

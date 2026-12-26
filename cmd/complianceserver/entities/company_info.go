package entities

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// FixtureLabels stores a primitive string collection portably across the reference databases.
type FixtureLabels []string

func (FixtureLabels) GormDataType() string { return "string" }
func (a FixtureLabels) Value() (driver.Value, error) {
	b, err := json.Marshal(a)
	return string(b), err
}
func (a *FixtureLabels) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*a = nil
		return nil
	case string:
		return json.Unmarshal([]byte(v), a)
	case []byte:
		return json.Unmarshal(v, a)
	default:
		return fmt.Errorf("invalid fixture label type %T", src)
	}
}

// CompanyInfo represents a singleton entity for company information
type CompanyInfo struct {
	ID          uuid.UUID     `json:"ID" gorm:"type:char(36);primaryKey" odata:"key,generate=uuid"`
	Name        string        `json:"Name" gorm:"not null" odata:"required,maxlength=200"`
	CEO         string        `json:"CEO" gorm:"not null" odata:"required,maxlength=100"`
	Founded     int           `json:"Founded" gorm:"not null"`
	HeadQuarter string        `json:"HeadQuarter" gorm:"not null" odata:"maxlength=200"`
	Website     string        `json:"Website" gorm:"not null" odata:"maxlength=100"`
	Logo        []byte        `json:"Logo" odata:"nullable,annotation:Core.MediaType=image/svg+xml"` // Binary data example (company logo)
	Active      bool          `json:"Active"`
	Greeting    string        `json:"Greeting"`
	Labels      FixtureLabels `json:"Labels"`
	Version     int           `json:"Version" gorm:"default:1" odata:"etag"`
	UpdatedAt   time.Time     `json:"UpdatedAt" gorm:"not null"`
}

// TableName overrides the table name used by GORM to match OData singleton name
func (CompanyInfo) TableName() string {
	return "Company"
}

// BeforeUpdate is a GORM hook that increments the Version field before each update
// This ensures the ETag changes whenever the entity is modified
func (c *CompanyInfo) BeforeUpdate(tx *gorm.DB) error {
	c.Version++
	return nil
}

// GetCompanyInfo returns the singleton company information
// Note: ID is server-generated
func GetCompanyInfo() CompanyInfo {
	// Create a simple SVG logo as binary data
	svgLogo := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="100" height="100" viewBox="0 0 100 100">
  <rect width="100" height="100" fill="#4A90E2"/>
  <text x="50" y="55" font-family="Arial" font-size="24" fill="white" text-anchor="middle">TS</text>
</svg>`)

	return CompanyInfo{
		Name:        "TechStore Inc.",
		CEO:         "Sarah Johnson",
		Founded:     2010,
		HeadQuarter: "Seattle, WA, USA",
		Website:     "https://techstore.example.com",
		Logo:        svgLogo,
		Active:      true,
		Greeting:    "Grüße 世界",
		Labels:      FixtureLabels{"one", "two"},
		Version:     1,
		UpdatedAt:   time.Now(),
	}
}

package handlers

import (
	"strings"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type tupleDeleteFixture struct {
	Tenant       int `gorm:"primaryKey;autoIncrement:false"`
	ID           int `gorm:"primaryKey;autoIncrement:false"`
	Version      int
	DeletedAt    gorm.DeletedAt
	BeforeCalled bool `gorm:"-"`
	AfterCalled  bool `gorm:"-"`
}

func (f *tupleDeleteFixture) BeforeDelete(*gorm.DB) error {
	f.BeforeCalled = true
	return nil
}
func (f *tupleDeleteFixture) AfterDelete(*gorm.DB) error {
	f.AfterCalled = true
	return nil
}

func TestSQLServerCompositeDeletePredicate(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(t.TempDir()+"/test.db"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err = db.AutoMigrate(&tupleDeleteFixture{}); err != nil {
		t.Fatal(err)
	}
	rows := []tupleDeleteFixture{{Tenant: 1, ID: 1, Version: 2}, {Tenant: 1, ID: 2, Version: 2}, {Tenant: 2, ID: 1, Version: 2}}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	// GORM's stock predicate is the row-value IN reported by SQL Server CI.
	base := db.Session(&gorm.Session{DryRun: true}).Unscoped().Delete(&rows[0])
	if base.Error != nil || !strings.Contains(base.Statement.SQL.String(), ") IN (") {
		t.Fatalf("expected tuple IN, got %s (%v)", base.Statement.SQL.String(), base.Error)
	}
	for _, hard := range []bool{false, true} {
		target := &tupleDeleteFixture{Tenant: 1, ID: 1, Version: 2}
		query := db.Where(clause.Eq{Column: clause.Column{Name: "version"}, Value: 2}).Clauses(sqlServerDeleteWhere{})
		if hard {
			query = query.Unscoped()
		}
		dry := query.Session(&gorm.Session{DryRun: true}).Delete(target)
		if dry.Error != nil {
			t.Fatal(dry.Error)
		}
		sql := dry.Statement.SQL.String()
		if strings.Contains(sql, ") IN (") || !strings.Contains(sql, "`tenant` = ?") || !strings.Contains(sql, "`id` = ?") || !strings.Contains(sql, "`version` = ?") {
			t.Fatalf("expected bound scalar predicates, got %s", sql)
		}
		target.BeforeCalled = false
		target.AfterCalled = false
		result := query.Session(&gorm.Session{}).Delete(target)
		if result.Error != nil || result.RowsAffected != 1 || !target.BeforeCalled || !target.AfterCalled {
			t.Fatalf("delete and model hooks failed: %v, %d, %+v", result.Error, result.RowsAffected, target)
		}
		var count int64
		if err := db.Model(&tupleDeleteFixture{}).Count(&count).Error; err != nil || count != 2 {
			t.Fatalf("neighboring composite-key rows changed: %d %v", count, err)
		}
	}
}

package odata_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	odata "github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type groupedCountLogger struct {
	logger.Interface
	mu      sync.Mutex
	queries []string
}

func (l *groupedCountLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.queries = append(l.queries, sql)
}

// The portable suite cannot observe SQL. This checks the public HTTP count-only
// path counts a composite-key association in one grouped child query without
// retrieving child payloads.
func TestCountOnlyExpansionGroupsCompositeKeys(t *testing.T) {
	log := &groupedCountLogger{Interface: logger.Default}
	db, e := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: log})
	if e != nil {
		t.Fatal(e)
	}
	if e = db.AutoMigrate(&CompositeParent{}, &CompositeChild{}); e != nil {
		t.Fatal(e)
	}
	parents := []CompositeParent{{Region: "US", Code: 1, Name: "A"}, {Region: "US", Code: 2, Name: "B"}, {Region: "EU", Code: 1, Name: "C"}}
	if e = db.Create(&parents).Error; e != nil {
		t.Fatal(e)
	}
	children := []CompositeChild{{ID: 1, ParentRegion: "US", ParentCode: 1, Detail: "Included"}, {ID: 2, ParentRegion: "US", ParentCode: 1, Detail: "Excluded"}, {ID: 3, ParentRegion: "US", ParentCode: 2, Detail: "Included"}, {ID: 4, ParentRegion: "US", ParentCode: 2, Detail: "Included"}, {ID: 5, ParentRegion: "EU", ParentCode: 2, Detail: "Included"}}
	if e = db.Create(&children).Error; e != nil {
		t.Fatal(e)
	}
	svc, e := odata.NewService(db)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if e = svc.RegisterEntity(&CompositeParent{}); e != nil {
		t.Fatal(e)
	}
	if e = svc.RegisterEntity(&CompositeChild{}); e != nil {
		t.Fatal(e)
	}
	log.mu.Lock()
	log.queries = nil
	log.mu.Unlock()
	w := httptest.NewRecorder()
	svc.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/CompositeParents?$expand=Children/$count($filter=Detail%20eq%20'Included')", nil))
	var body struct{ Value []map[string]interface{} }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Value) != 3 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	expected := map[string]float64{"A": 1, "B": 2, "C": 0}
	for _, row := range body.Value {
		name, ok := row["Name"].(string)
		n, exists := expected[name]
		if _, present := row["Children"]; present || !ok || !exists || row["Children@odata.count"] != n {
			t.Fatalf("wrong count %v", row)
		}
		delete(expected, name)
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	childQueries := 0
	for _, sql := range log.queries {
		lower := strings.ToLower(sql)
		if !strings.HasPrefix(strings.TrimSpace(lower), "select") || !strings.Contains(lower, "composite_children") {
			continue
		}
		childQueries++
		if !strings.Contains(lower, "count(*)") || !strings.Contains(lower, "group by") || strings.Contains(lower, "select *") {
			t.Fatalf("expected grouped count query; got %s", sql)
		}
	}
	if childQueries != 1 {
		t.Fatalf("wanted one child count query, got %d", childQueries)
	}
}

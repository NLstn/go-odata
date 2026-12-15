package odata_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	odata "github.com/nlstn/go-odata"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type ChangesetActionRecord struct {
	ID      int    `json:"ID" gorm:"primaryKey"`
	Label   string `json:"Label"`
	Touched bool   `json:"Touched"`
}

type changesetActionRequest struct {
	method, path, body string
}

func TestChangesetActions(t *testing.T) {
	testChangesetActions(t, "")
}

func TestChangesetActionsPostgres(t *testing.T) {
	dsn := os.Getenv("ODATA_ACTIONS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ODATA_ACTIONS_TEST_POSTGRES_DSN is not configured")
	}
	testChangesetActions(t, dsn)
}

func testChangesetActions(t *testing.T, dsn string) {
	t.Helper()
	id := 0
	formats := []struct{ version, format string }{
		{"4.0", "multipart"}, {"4.01", "multipart"}, {"4.02", "multipart"},
		{"4.01", "json"}, {"4.02", "json"},
	}
	for _, format := range formats {
		t.Run(format.version+"/"+format.format, func(t *testing.T) {
			for _, outcome := range []struct {
				name, path                string
				wantFailure               int
				wantTouched, callsHandler bool
			}{
				{"bound commit", "/ChangesetActionRecords(1)/ODataService.Touch", 0, true, true},
				{"bound rollback", "/ChangesetActionRecords(1)/Touch", http.StatusBadRequest, false, true},
				{"handler error after response", "/ChangesetActionRecords(1)/Reject", http.StatusConflict, false, true},
				{"unbound commit", "/TouchAll", 0, true, true},
				{"legacy action rejected", "/ChangesetActionRecords(1)/Legacy", http.StatusBadRequest, false, false},
				{"bound action scoped out", "/ChangesetActionRecords(1)/Touch", http.StatusNotFound, false, false},
			} {
				t.Run(outcome.name, func(t *testing.T) {
					var dialector gorm.Dialector
					if dsn == "" {
						dialector = sqlite.Open(filepath.Join(t.TempDir(), "changeset.db") + "?_busy_timeout=1000&_journal_mode=WAL")
					} else {
						dialector = postgres.Open(dsn)
					}
					db := openAuthorizationDB(t, dialector)
					id++
					id := id
					if err := db.AutoMigrate(&ChangesetActionRecord{}); err != nil {
						t.Fatal(err)
					}
					if err := db.Create(&ChangesetActionRecord{ID: id, Label: "before"}).Error; err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() {
						if err := db.Delete(&ChangesetActionRecord{}, id).Error; err != nil {
							t.Error(err)
						}
					})
					svc, err := odata.NewService(db)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = svc.Close() })
					if err := svc.RegisterEntity(&ChangesetActionRecord{}); err != nil {
						t.Fatal(err)
					}

					if outcome.name == "bound action scoped out" {
						if err := svc.SetPolicy(changesetActionPolicy{}); err != nil {
							t.Fatal(err)
						}
					}

					called := false
					handler := func(w http.ResponseWriter, _ *http.Request, binding any, _ map[string]any, tx *gorm.DB) error {
						called = true
						if outcome.name == "unbound commit" {
							if binding != nil {
								return fmt.Errorf("unexpected binding %T", binding)
							}
						} else if record, ok := binding.(*ChangesetActionRecord); !ok || record.Label != "changed" {
							return fmt.Errorf("expected action to see uncommitted PATCH, got %+v", binding)
						}
						if err := tx.Model(&ChangesetActionRecord{}).Where("id = ?", id).Update("touched", true).Error; err != nil {
							return err
						}
						w.WriteHeader(http.StatusNoContent)
						if outcome.name == "handler error after response" {
							return odata.NewHookError(http.StatusConflict, "abort action")
						}
						return nil
					}
					name := outcome.path[strings.LastIndexByte(outcome.path, '/')+1:]
					name = strings.TrimPrefix(name, "ODataService.")
					definition := odata.ActionDefinition{Name: name, IsBound: name != "TouchAll"}
					if definition.IsBound {
						definition.EntitySet = "ChangesetActionRecords"
					}
					if name == "Legacy" {
						definition.Handler = func(http.ResponseWriter, *http.Request, any, map[string]any) error {
							called = true
							return nil
						}
						if err := svc.RegisterAction(definition); err != nil {
							t.Fatal(err)
						}
					} else {
						definition.TransactionalHandler = handler
						if err := svc.RegisterAction(definition); err != nil {
							t.Fatal(err)
						}
					}
					requests := []changesetActionRequest{
						{http.MethodPatch, "/ChangesetActionRecords(1)", `{"Label":"changed"}`},
						{http.MethodPost, outcome.path, `{}`},
					}
					if outcome.name == "bound rollback" {
						requests = append(requests, changesetActionRequest{http.MethodPatch, "/ChangesetActionRecords(1)", `{"NotAProperty":true}`})
					}
					for i := range requests {
						requests[i].path = strings.ReplaceAll(requests[i].path, "(1)", fmt.Sprintf("(%d)", id))
					}
					body, contentType := changesetActionBatch(t, format.format, requests)
					w := authorizationRequest(svc, http.MethodPost, "/$batch", body, map[string]string{"Content-Type": contentType, "OData-MaxVersion": format.version})
					if w.Code != http.StatusOK || called != outcome.callsHandler {
						t.Fatalf("batch=%d, handler called=%t; body: %s", w.Code, called, w.Body)
					}
					wantStatus := outcome.wantFailure
					if wantStatus == 0 {
						wantStatus = http.StatusNoContent
					}
					if !strings.Contains(w.Body.String(), fmt.Sprintf("HTTP/1.1 %d ", wantStatus)) &&
						!strings.Contains(w.Body.String(), fmt.Sprintf(`"status":%d`, wantStatus)) {
						t.Fatalf("expected subresponse %d, body: %s", wantStatus, w.Body)
					}
					var saved ChangesetActionRecord
					if err := db.First(&saved, id).Error; err != nil {
						t.Fatal(err)
					}
					wantLabel := "before"
					if outcome.wantFailure == 0 {
						wantLabel = "changed"
					}
					if saved.Touched != outcome.wantTouched || saved.Label != wantLabel {
						t.Fatalf("database state: got %+v; want touched=%t, label=%q", saved, outcome.wantTouched, wantLabel)
					}
				})
			}
		})
	}
}

type changesetActionPolicy struct{}

func (changesetActionPolicy) Authorize(odata.AuthContext, odata.ResourceDescriptor, odata.Operation) odata.Decision {
	return odata.Allow()
}

func (changesetActionPolicy) QueryFilter(_ odata.AuthContext, resource odata.ResourceDescriptor, _ odata.Operation) (*odata.FilterExpression, error) {
	if resource.EntitySetName == "ChangesetActionRecords" {
		return &odata.FilterExpression{Property: "Label", Operator: "eq", Value: "permitted"}, nil
	}
	return nil, nil
}

func changesetActionBatch(t *testing.T, format string, requests []changesetActionRequest) (string, string) {
	t.Helper()
	if format == "json" {
		items := make([]map[string]any, 0, len(requests))
		for i, req := range requests {
			items = append(items, map[string]any{"id": fmt.Sprint(i + 1), "atomicityGroup": "group", "method": req.method, "url": strings.TrimPrefix(req.path, "/"), "headers": map[string]string{"Content-Type": "application/json"}, "body": json.RawMessage(req.body)})
		}
		data, err := json.Marshal(map[string]any{"requests": items})
		if err != nil {
			t.Fatal(err)
		}
		return string(data), "application/json"
	}
	lines := []string{"--batch", "Content-Type: multipart/mixed; boundary=group", ""}
	for i, req := range requests {
		lines = append(lines, "--group", "Content-Type: application/http", "Content-Transfer-Encoding: binary", fmt.Sprintf("Content-ID: %d", i+1), "", req.method+" "+req.path+" HTTP/1.1", "Content-Type: application/json", "", req.body)
	}
	lines = append(lines, "--group--", "--batch--", "")
	return strings.Join(lines, "\r\n"), "multipart/mixed; boundary=batch"
}

func TestStandaloneTransactionalAction(t *testing.T) {
	for _, tc := range []struct {
		name        string
		wantStatus  int
		wantTouched bool
	}{
		{"commit", http.StatusNoContent, true},
		{"handler error after response", http.StatusConflict, false},
		{"handler error status", http.StatusBadRequest, false},
		{"commit error after response", http.StatusInternalServerError, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openAuthorizationDB(t, sqlite.Open("file:"+filepath.Join(t.TempDir(), "standalone.db")+"?_foreign_keys=1"))
			if err := db.AutoMigrate(&ChangesetActionRecord{}); err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&ChangesetActionRecord{ID: 1}).Error; err != nil {
				t.Fatal(err)
			}
			for _, ddl := range []string{
				"CREATE TABLE action_parents (id INTEGER PRIMARY KEY)",
				"CREATE TABLE action_items (parent_id INTEGER REFERENCES action_parents(id) DEFERRABLE INITIALLY DEFERRED)",
			} {
				if err := db.Exec(ddl).Error; err != nil {
					t.Fatal(err)
				}
			}
			service, err := odata.NewService(db)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = service.Close() })
			if err := service.RegisterAction(odata.ActionDefinition{Name: "Touch", TransactionalHandler: func(w http.ResponseWriter, _ *http.Request, _ any, _ map[string]any, tx *gorm.DB) error {
				if err := tx.Model(&ChangesetActionRecord{}).Where("id = ?", 1).Update("touched", true).Error; err != nil {
					return err
				}
				switch tc.name {
				case "handler error status":
					w.WriteHeader(http.StatusBadRequest)
				case "handler error after response":
					w.WriteHeader(http.StatusNoContent)
					return odata.NewHookError(http.StatusConflict, "abort action")
				case "commit error after response":
					if err := tx.Exec("INSERT INTO action_items (parent_id) VALUES (123)").Error; err != nil {
						return fmt.Errorf("deferred insert unexpectedly failed: %w", err)
					}
					w.Header().Set("X-Action-Success", "true")
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNoContent)
				}
				return nil
			}}); err != nil {
				t.Fatal(err)
			}
			res := authorizationRequest(service, "POST", "/Touch", `{}`, map[string]string{"Content-Type": "application/json"})
			if res.Code != tc.wantStatus {
				t.Fatalf("status: got %d, want %d; %s", res.Code, tc.wantStatus, res.Body)
			}
			if tc.name == "commit error after response" && (!strings.Contains(res.Body.String(), "Failed to commit action transaction") || res.Header().Get("X-Action-Success") != "") {
				t.Fatalf("commit error was masked: headers=%v body=%s", res.Header(), res.Body)
			}
			var row ChangesetActionRecord
			if err := db.First(&row, 1).Error; err != nil {
				t.Fatal(err)
			}
			if row.Touched != tc.wantTouched {
				t.Fatalf("write: got touched=%t, want %t", row.Touched, tc.wantTouched)
			}
		})
	}
}

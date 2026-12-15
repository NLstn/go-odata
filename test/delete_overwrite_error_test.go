package odata_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type DeleteOverwriteItem struct {
	ID int `json:"ID" gorm:"primaryKey"`
}

func TestDeleteOverwriteErrorResponse(t *testing.T) {
	type detail struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Target  string `json:"target"`
	}
	type payload struct {
		detail
		Details []detail `json:"details"`
	}

	db := openAuthorizationDB(t, sqlite.Open(":memory:"))
	svc, err := odata.NewService(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if err := svc.RegisterEntity(&DeleteOverwriteItem{}); err != nil {
		t.Fatal(err)
	}

	for _, version := range []string{"4.0", "4.01", "4.02"} {
		t.Run(version, func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				err    error
				status int
				want   payload
			}{
				{"HookError", odata.NewHookError(http.StatusConflict, "item is running"), http.StatusConflict, payload{detail: detail{Code: "409", Message: "item is running"}}},
				{"wrapped ODataError", fmt.Errorf("delete failed: %w", &odata.ODataError{
					StatusCode: http.StatusConflict,
					Code:       "ItemBusy",
					Message:    "item is running",
					Target:     "Item",
					Details:    []odata.ErrorDetail{{Code: "Running", Message: "stop the item first", Target: "Status"}},
				}), http.StatusConflict, payload{detail: detail{Code: "ItemBusy", Message: "item is running", Target: "Item"}, Details: []detail{{Code: "Running", Message: "stop the item first", Target: "Status"}}}},
				{"not found", fmt.Errorf("delete failed: %w", gorm.ErrRecordNotFound), http.StatusNotFound, payload{
					detail:  detail{Code: "404", Message: "Entity not found"},
					Details: []detail{{Code: "404", Message: "Entity with key '1' not found"}},
				}},
				{"unexpected error", errors.New("delete failed"), http.StatusInternalServerError, payload{
					detail:  detail{Code: "500", Message: "Error deleting entity"},
					Details: []detail{{Code: "500", Message: "delete failed"}},
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if err := svc.SetDeleteOverwrite("DeleteOverwriteItems", func(*odata.OverwriteContext) error { return tc.err }); err != nil {
						t.Fatal(err)
					}
					w := authorizationRequest(svc, http.MethodDelete, "/DeleteOverwriteItems(1)", "", map[string]string{"OData-MaxVersion": version})
					if w.Code != tc.status {
						t.Fatalf("status: got %d, want %d; body: %s", w.Code, tc.status, w.Body)
					}
					var envelope struct {
						Error payload `json:"error"`
					}
					if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(envelope.Error, tc.want) {
						t.Fatalf("error: got %+v, want %+v", envelope.Error, tc.want)
					}
				})
			}
		})
	}
}

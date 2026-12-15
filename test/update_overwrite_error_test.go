package odata_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	odata "github.com/nlstn/go-odata"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type UpdateOverwriteItem struct {
	ID   int    `json:"ID" gorm:"primaryKey"`
	Name string `json:"Name"`
}

func TestUpdateOverwriteErrorResponse(t *testing.T) {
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
	if err := svc.RegisterEntity(&UpdateOverwriteItem{}); err != nil {
		t.Fatal(err)
	}

	for _, method := range []string{http.MethodPatch, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			for _, version := range []string{"4.0", "4.01", "4.02"} {
				t.Run(version, func(t *testing.T) {
					for _, tc := range []struct {
						name   string
						err    error
						status int
						want   payload
					}{
						{"wrapped HookError", fmt.Errorf("update failed: %w", odata.NewHookError(http.StatusConflict, "item is running")), http.StatusConflict, payload{detail: detail{Code: "409", Message: "item is running"}}},
						{"wrapped ODataError", fmt.Errorf("update failed: %w", &odata.ODataError{
							StatusCode: http.StatusConflict,
							Code:       "ItemBusy",
							Message:    "item is running",
							Target:     "Item",
							Details:    []odata.ErrorDetail{{Code: "Running", Message: "stop the item first", Target: "Status"}},
						}), http.StatusConflict, payload{detail: detail{Code: "ItemBusy", Message: "item is running", Target: "Item"}, Details: []detail{{Code: "Running", Message: "stop the item first", Target: "Status"}}}},
						{"not found", fmt.Errorf("update failed: %w", gorm.ErrRecordNotFound), http.StatusNotFound, payload{
							detail:  detail{Code: "404", Message: "Entity not found"},
							Details: []detail{{Code: "404", Message: "Entity with key '1' not found"}},
						}},
						{"unexpected error", errors.New("update failed"), http.StatusInternalServerError, payload{
							detail:  detail{Code: "500", Message: "Error updating entity"},
							Details: []detail{{Code: "500", Message: "update failed"}},
						}},
					} {
						t.Run(tc.name, func(t *testing.T) {
							if err := svc.SetUpdateOverwrite("UpdateOverwriteItems", func(_ *odata.OverwriteContext, _ map[string]interface{}, fullReplace bool) (interface{}, error) {
								if fullReplace != (method == http.MethodPut) {
									t.Errorf("full replacement: got %t for %s", fullReplace, method)
								}
								return nil, tc.err
							}); err != nil {
								t.Fatal(err)
							}
							w := authorizationRequest(svc, method, "/UpdateOverwriteItems(1)", `{"Name":"updated"}`, map[string]string{"OData-MaxVersion": version, "Content-Type": "application/json"})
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
		})
	}
}

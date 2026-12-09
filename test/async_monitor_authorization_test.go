package odata_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	odata "github.com/nlstn/go-odata"
)

type asyncCaller struct{ principal, tenant string }
type asyncCallerKey struct{}
type allowAsyncOwnerFixturePolicy struct{}

func (allowAsyncOwnerFixturePolicy) Authorize(odata.AuthContext, odata.ResourceDescriptor, odata.Operation) odata.Decision {
	return odata.Allow()
}

func TestAsyncMonitorOwnerIsolation(t *testing.T) {
	for _, version := range []string{"4.0", "4.01", "4.02"} {
		t.Run(version, func(t *testing.T) {
			svc, db := setupPreferTestService(t)
			t.Cleanup(func() { _ = svc.Close() })
			enableAsyncProcessing(t, svc, 2*time.Second)
			owner := asyncCaller{"owner", "blue"}
			setProtected := func(s *odata.Service) {
				t.Helper()
				if err := s.SetPolicy(allowAsyncOwnerFixturePolicy{}); err != nil {
					t.Fatal(err)
				}
				if err := s.SetPreRequestHook(func(r *http.Request) (context.Context, error) {
					ctx := r.Context()
					if caller, ok := ctx.Value(asyncCallerKey{}).(asyncCaller); ok {
						return odata.WithAsyncJobOwner(ctx, caller.principal, caller.tenant), nil
					}
					return ctx, nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			request := func(s *odata.Service, method, path string, caller asyncCaller, submit bool) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, path, nil)
				req.Header.Set("OData-MaxVersion", version)
				if caller != (asyncCaller{}) {
					req = req.WithContext(context.WithValue(req.Context(), asyncCallerKey{}, caller))
				}
				if submit {
					req.Header.Set("Prefer", "respond-async")
				}
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, req)
				return rec
			}
			submit := func(caller asyncCaller) string {
				t.Helper()
				rec := request(svc, http.MethodGet, "/PreferTestProducts", caller, true)
				location := rec.Header().Get("Location")
				if rec.Code != http.StatusAccepted || location == "" || rec.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("want private async acknowledgement, got %d: %s", rec.Code, rec.Body)
				}
				svc.WaitForAsyncJobs()
				return location
			}
			assertMonitor := func(s *odata.Service, method, location string, caller asyncCaller, want int) {
				t.Helper()
				rec := request(s, method, location, caller, false)
				if rec.Code != want || rec.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("want uncached monitor status %d, got %d: %s", want, rec.Code, rec.Body)
				}
			}

			legacy := submit(asyncCaller{})
			setProtected(svc)
			fallback := request(svc, http.MethodGet, "/PreferTestProducts", asyncCaller{}, true)
			if fallback.Code != http.StatusOK || fallback.Header().Get("Location") != "" {
				t.Fatalf("want synchronous fallback, got %d: %s", fallback.Code, fallback.Body)
			}
			location := submit(owner)
			for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodDelete} {
				assertMonitor(svc, method, legacy, owner, http.StatusNotFound)
				for _, caller := range []asyncCaller{{}, {"other", "blue"}, {"owner", "green"}} {
					assertMonitor(svc, method, location, caller, http.StatusNotFound)
				}
			}
			assertMonitor(svc, http.MethodGet, location, owner, http.StatusOK)

			if err := svc.Close(); err != nil {
				t.Fatal(err)
			}
			restarted, err := odata.NewService(db)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = restarted.Close() })
			setProtected(restarted)
			enableAsyncProcessing(t, restarted, 2*time.Second)
			assertMonitor(restarted, http.MethodGet, location, owner, http.StatusOK)
			assertMonitor(restarted, http.MethodGet, location, asyncCaller{"owner", "green"}, http.StatusNotFound)
			if err := restarted.SetPolicy(nil); err != nil {
				t.Fatal(err)
			}
			assertMonitor(restarted, http.MethodGet, location, asyncCaller{}, http.StatusNotFound)
			assertMonitor(restarted, http.MethodGet, legacy, asyncCaller{}, http.StatusOK)
		})
	}
}

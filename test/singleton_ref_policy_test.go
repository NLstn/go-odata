package odata_test

import (
	"net/http"
	"strings"
	"testing"

	odata "github.com/nlstn/go-odata"
)

type singletonRefPolicy struct {
	denyOperation odata.Operation
	deny          bool
	exclude       bool
}

func (p singletonRefPolicy) Authorize(_ odata.AuthContext, _ odata.ResourceDescriptor, operation odata.Operation) odata.Decision {
	if p.deny && operation == p.denyOperation {
		return odata.Deny("fixture policy denied")
	}
	return odata.Allow()
}
func (p singletonRefPolicy) QueryFilter(_ odata.AuthContext, _ odata.ResourceDescriptor, _ odata.Operation) (*odata.FilterExpression, error) {
	if p.exclude {
		return &odata.FilterExpression{Property: "Name", Operator: odata.OpEqual, Value: "excluded-fixture"}, nil
	}
	return nil, nil
}

// A singleton reference used to be processed as a collection query. The
// representation fix must preserve that query's policy and row scope.
func TestSingletonReferenceRespectsExistingPolicy(t *testing.T) {
	_, svc := setupSingletonTestDB(t)
	t.Cleanup(func() { _ = svc.Close() })
	for _, version := range []string{"4.0", "4.01", "4.02"} {
		for _, tc := range []struct {
			name   string
			policy singletonRefPolicy
			want   int
		}{
			{"allowed", singletonRefPolicy{}, 200},
			{"query-denied", singletonRefPolicy{deny: true, denyOperation: odata.OperationQuery}, 403},
			{"read-denied", singletonRefPolicy{deny: true, denyOperation: odata.OperationRead}, 403},
			{"row-excluded", singletonRefPolicy{exclude: true}, 404},
		} {
			t.Run(version+"/"+tc.name, func(t *testing.T) {
				if err := svc.SetPolicy(tc.policy); err != nil {
					t.Fatal(err)
				}
				w := authorizationRequest(svc, http.MethodGet, "/Company/$ref", "", map[string]string{"OData-MaxVersion": version, "Authorization": "Bearer fixture"})
				if w.Code != tc.want {
					t.Fatalf("status %d, want %d: %s", w.Code, tc.want, w.Body)
				}
				if tc.want != 200 && (strings.Contains(w.Body.String(), "Contoso Corporation") || strings.Contains(w.Body.String(), "@odata.id") || strings.Contains(w.Body.String(), "@id")) {
					t.Fatalf("denied result contained fixture reference")
				}
			})
		}
	}
}

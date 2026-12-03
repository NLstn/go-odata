package response

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/nlstn/go-odata/internal/version"
)

// TestIsAcceptableFormat tests the IsAcceptableFormat function for data endpoints
func TestIsAcceptableFormat(t *testing.T) {
	tests := []struct {
		name         string
		acceptHeader string
		formatParam  string
		want         bool
		description  string
	}{
		{
			name:         "No Accept header",
			acceptHeader: "",
			want:         true,
			description:  "Should accept when no Accept header is provided (defaults to JSON)",
		},
		{
			name:         "Accept JSON",
			acceptHeader: "application/json",
			want:         true,
			description:  "Should accept application/json",
		},
		{
			name:         "Unknown JSON format parameter",
			acceptHeader: "application/json;odata.compliance-unknown=true",
			want:         false,
			description:  "Unknown format parameters must be rejected",
		},
		{
			name:         "Unknown parameter on one of two alternatives",
			acceptHeader: "application/json;odata.compliance-unknown=true, application/json",
			want:         true,
			description:  "A separate supported alternative remains acceptable",
		},
		{
			name:         "Accept XML only",
			acceptHeader: "application/xml",
			want:         false,
			description:  "Should reject application/xml (not supported for data)",
		},
		{
			name:         "Accept text/xml only",
			acceptHeader: "text/xml",
			want:         false,
			description:  "Should reject text/xml (not supported for data)",
		},
		{
			name:         "Accept atom+xml only",
			acceptHeader: "application/atom+xml",
			want:         true,
			description:  "Should accept application/atom+xml (Atom format is supported for data)",
		},
		{
			name:         "Accept wildcard",
			acceptHeader: "*/*",
			want:         true,
			description:  "Should accept wildcard (can return JSON)",
		},
		{
			name:         "Accept application wildcard",
			acceptHeader: "application/*",
			want:         true,
			description:  "Should accept application/* (can return JSON)",
		},
		{
			name:         "JSON with higher quality than XML",
			acceptHeader: "application/xml;q=0.5, application/json;q=0.9",
			want:         true,
			description:  "Should accept when JSON has higher quality",
		},
		{
			name:         "XML with higher quality but wildcard present",
			acceptHeader: "application/xml;q=0.9, application/json;q=0.5, */*;q=0.1",
			want:         true,
			description:  "Should accept when wildcard is present (can return JSON via wildcard)",
		},
		{
			name:         "XML with higher quality and no wildcard",
			acceptHeader: "application/xml;q=0.9, application/json;q=0.5",
			want:         true,
			description:  "Should accept when JSON is explicitly listed (even with lower quality)",
		},
		{
			name:         "Browser-like Accept header",
			acceptHeader: "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
			want:         true,
			description:  "Should accept browser-like headers with wildcard",
		},
		{
			name:         "Accept text/html only",
			acceptHeader: "text/html",
			want:         false,
			description:  "Should reject text/html when no supported media type is offered",
		},
		{
			name:         "Accept JSON explicitly disallowed",
			acceptHeader: "application/json;q=0",
			want:         false,
			description:  "Should reject when JSON is explicitly not acceptable",
		},
		{
			name:        "Format parameter json",
			formatParam: "json",
			want:        true,
			description: "Should accept $format=json",
		},
		{
			name:        "Format parameter application/json",
			formatParam: "application/json",
			want:        true,
			description: "Should accept $format=application/json",
		},
		{
			name:        "Format parameter xml",
			formatParam: "xml",
			want:        false,
			description: "Should reject $format=xml for data endpoints",
		},
		{
			name:        "Format parameter application/xml",
			formatParam: "application/xml",
			want:        false,
			description: "Should reject $format=application/xml for data endpoints",
		},
		{
			name:        "Format parameter atom",
			formatParam: "atom",
			want:        true,
			description: "Should accept $format=atom for Atom/XML responses",
		},
		{
			name:        "Format parameter application/atom+xml",
			formatParam: "application/atom+xml",
			want:        true,
			description: "Should accept $format=application/atom+xml for Atom/XML responses",
		},
		{
			name:         "Format parameter overrides Accept",
			acceptHeader: "application/json",
			formatParam:  "xml",
			want:         false,
			description:  "Format parameter should take precedence over Accept header",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rawURL := "/test"
			if tt.formatParam != "" {
				rawURL += "?$format=" + url.QueryEscape(tt.formatParam)
			}

			req := httptest.NewRequest(http.MethodGet, rawURL, nil)
			if tt.acceptHeader != "" {
				req.Header.Set("Accept", tt.acceptHeader)
			}

			got := IsAcceptableFormat(req)
			if got != tt.want {
				t.Errorf("IsAcceptableFormat() = %v, want %v\nTest: %s\nAccept: %q, Format: %q",
					got, tt.want, tt.description, tt.acceptHeader, tt.formatParam)
			}
		})
	}
}

func TestIsAcceptableFormat_UnprefixedFormatAcceptedRegardlessOfResponseVersion(t *testing.T) {
	t.Run("odata 4.01 accepts unprefixed format", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/test?format=atom", nil)
		req = req.WithContext(version.WithVersion(req.Context(), version.Version{Major: 4, Minor: 1}))
		if !IsAcceptableFormat(req) {
			t.Fatalf("expected unprefixed format to be accepted for OData 4.01")
		}
	})

	t.Run("odata 4.0 response accepts unprefixed format", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/test?format=atom", nil)
		req = req.WithContext(version.WithVersion(req.Context(), version.Version{Major: 4, Minor: 0}))
		if !IsAcceptableFormat(req) {
			t.Fatalf("expected unprefixed format to remain active for an OData 4.0 response")
		}
	})
}

// TestDataEndpointsRejectXML tests that data endpoints properly handle XML requests
func TestDataEndpointsRejectXML(t *testing.T) {
	tests := []struct {
		name         string
		acceptHeader string
		expectReject bool
	}{
		{"Pure XML", "application/xml", true},
		{"Pure text/xml", "text/xml", true},
		{"Pure atom+xml", "application/atom+xml", false}, // Atom format is now supported
		{"XML with quality", "application/xml;q=0.9", true},
		{"JSON only", "application/json", false},
		{"Wildcard only", "*/*", false},
		{"JSON and XML with wildcard", "application/json, application/xml, */*", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			if tt.acceptHeader != "" {
				req.Header.Set("Accept", tt.acceptHeader)
			}

			acceptable := IsAcceptableFormat(req)
			rejected := !acceptable

			if rejected != tt.expectReject {
				t.Errorf("Expected rejection=%v, but got rejection=%v for Accept: %q",
					tt.expectReject, rejected, tt.acceptHeader)
			}
		})
	}
}

func TestPreferredResponseFormatWildcardPrecedence(t *testing.T) {
	tests := []struct {
		accept string
		want   responseFormat
	}{
		{"application/json;q=0, application/*;q=1", responseFormatAtom},
		{"application/atom+xml;q=0, application/*;q=1", responseFormatJSON},
		{"*/*;q=1, application/json;q=0.1, application/atom+xml;q=0.5", responseFormatAtom},
		{"*/*;q=1, application/*;q=0", responseFormatNone},
		{"application/*;q=0, application/json;q=0.5, */*;q=1", responseFormatJSON},
		{"application/json;q=0, application/atom+xml;q=0, application/*;q=1", responseFormatNone},
		{"*/*", responseFormatJSON},
		{"application/atom+xml, application/json", responseFormatAtom},
	}
	for _, tc := range tests {
		t.Run(tc.accept, func(t *testing.T) {
			if got := preferredResponseFormat(tc.accept); got != tc.want {
				t.Errorf("preferredResponseFormat(%q) = %v, want %v", tc.accept, got, tc.want)
			}
		})
	}
}

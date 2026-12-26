package response

import (
	"net/http/httptest"
	"testing"
)

func TestIsMediaStreamAcceptable(t *testing.T) {
	tests := []struct {
		name, media, accept, format, charset string
		want                                 bool
	}{
		{name: "binary without preferences", media: "image/png", want: true},
		{name: "type wildcard", media: "image/png", accept: "image/*", want: true},
		{name: "exclusion", media: "image/png", accept: "image/png;q=0,*/*", want: false},
		{name: "specific inclusion", media: "image/png", accept: "*/*;q=0,image/png;q=0.1", want: true},
		{name: "unknown parameter", media: "image/png", accept: "image/png;profile=unknown", want: false},
		{name: "quoted comma", media: `application/json;profile="urn:example,a"`, accept: `application/json;profile="urn:example,a"`, want: true},
		{name: "parameter exclusion", media: `application/json;profile="urn:example,a"`, accept: `application/json,application/json;profile="urn:example,a";q=0`, want: false},
		{name: "charset exclusion", media: "text/plain;charset=iso-8859-1", accept: "text/plain", charset: "iso-8859-1;q=0,*;q=1", want: false},
		{name: "charset overrides range", media: "text/plain;charset=iso-8859-1", accept: "text/plain;charset=utf-8", charset: "iso-8859-1", want: true},
		{name: "binary not subject to charset", media: "image/png", accept: "image/png", charset: "utf-8;q=0", want: true},
		{name: "format overrides", media: "image/png", accept: "application/pdf", format: "image/png", want: true},
		{name: "format cannot transcode", media: "image/png", accept: "image/png", format: "application/pdf", want: false},
		{name: "json shorthand", media: "application/json", format: "json", want: true},
		{name: "invalid quality", media: "image/png", accept: "image/png;q=NaN", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/MediaItems(1)/$value", nil)
			if tt.format != "" {
				q := r.URL.Query()
				q.Set("$format", tt.format)
				r.URL.RawQuery = q.Encode()
			}
			r.Header.Set("Accept", tt.accept)
			r.Header.Set("Accept-Charset", tt.charset)
			if got := IsMediaStreamAcceptable(r, tt.media); got != tt.want {
				t.Fatalf("IsMediaStreamAcceptable = %v, want %v", got, tt.want)
			}
		})
	}
	// Separate header fields must participate in the same preference list.
	r := httptest.NewRequest("GET", "/MediaItems(1)/$value", nil)
	r.Header.Add("Accept", "*/*")
	r.Header.Add("Accept", "image/png;q=0")
	if IsMediaStreamAcceptable(r, "image/png") {
		t.Fatal("specific exclusion in another Accept field was ignored")
	}
}

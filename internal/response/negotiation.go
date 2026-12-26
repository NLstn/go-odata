package response

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	oquery "github.com/nlstn/go-odata/internal/query"
)

// negotiationContextKey is the context key under which a *negotiation computed
// once at the start of a request is stored.
const negotiationContextKey ContextKey = "odata.negotiation"

// negotiation holds the result of content negotiation for a single request.
//
// Metadata level, format acceptability, the Atom/JSON decision, IEEE754
// compatibility and the presence of $index all derive solely from the request's
// $format query parameter, Accept and Accept-Charset headers, both of which are immutable for the
// lifetime of a request. Computing them once and reusing the result avoids
// re-parsing the raw query string (two url.Values allocations plus percent
// decoding) on each of the four to eight negotiation helper calls per request.
type negotiation struct {
	metadataLevel     string
	isAtom            bool
	acceptable        bool
	ieee754           bool
	hasIndex          bool
	charsetRequested  bool
	charsetAcceptable bool
	metadataErr       error
}

// computeNegotiation performs all format/Accept parsing for a request exactly
// once. The raw query string is parsed a single time to derive both the $format
// value and the presence of $index, and that result is threaded through the
// per-field helpers instead of each of them re-parsing the query.
func computeNegotiation(r *http.Request) *negotiation {
	format, hasIndex := parseQueryNegotiation(r.URL.RawQuery)
	accept := r.Header.Get("Accept")
	acceptableCharset := true
	// $format has precedence over Accept; do not rewrite an explicit format.
	// All supported data representations are emitted in UTF-8. When both
	// Accept and Accept-Charset specify a charset, §8.2.1 requires the
	// latter to take precedence, in every supported OData edition.
	if format == "" {
		if charset := strings.Join(r.Header.Values("Accept-Charset"), ","); strings.TrimSpace(charset) != "" {
			acceptableCharset = acceptsUTF8(charset)
			if acceptableCharset {
				accept = replaceAcceptCharset(accept)
			}
		}
	}
	charsetRequested := false
	if format != "" {
		for _, parameter := range strings.Split(format, ";")[1:] {
			name, _, ok := strings.Cut(strings.TrimSpace(parameter), "=")
			if ok && strings.EqualFold(strings.TrimSpace(name), "charset") {
				charsetRequested = true
			}
		}
	} else if strings.Contains(strings.ToLower(accept), "charset") {
		_, charsetRequested = preferredResponseFormatAndCharset(accept)
	}

	n := &negotiation{
		metadataLevel:     metadataLevelFrom(format, accept),
		isAtom:            isAtomFrom(format, accept),
		acceptable:        acceptableCharset && isAcceptableFrom(format, accept),
		charsetRequested:  charsetRequested,
		charsetAcceptable: acceptableCharset,
		ieee754:           ieee754From(format, accept),
		hasIndex:          hasIndex,
		metadataErr:       validateMetadataFrom(format, accept),
	}
	return n
}

// acceptsUTF8 applies RFC 7231's charset quality rule. An explicit UTF-8
// entry takes precedence over a wildcard, including an explicit q=0.
func acceptsUTF8(header string) bool {
	exact, wildcard := -1.0, -1.0
	for _, entry := range strings.Split(header, ",") {
		parts := strings.Split(entry, ";")
		charset := strings.ToLower(strings.TrimSpace(parts[0]))
		if charset != "utf-8" && charset != "*" {
			continue
		}
		quality := 1.0
		for _, parameter := range parts[1:] {
			name, value, ok := strings.Cut(strings.TrimSpace(parameter), "=")
			if ok && strings.EqualFold(strings.TrimSpace(name), "q") {
				q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if err != nil || !(q >= 0 && q <= 1) {
					quality = 0
				} else {
					quality = q
				}
			}
		}
		if charset == "utf-8" && quality > exact {
			exact = quality
		} else if charset == "*" && quality > wildcard {
			wildcard = quality
		}
	}
	if exact >= 0 {
		return exact > 0
	}
	return wildcard > 0
}

// replaceAcceptCharset substitutes only charset parameters. Preserve all
// existing format parameters and quality/order decisions; requests without
// a charset parameter must not gain one.
func replaceAcceptCharset(accept string) string {
	if !strings.Contains(strings.ToLower(accept), "charset") {
		return accept
	}
	ranges := strings.Split(accept, ",")
	for i, mediaRange := range ranges {
		parts := strings.Split(mediaRange, ";")
		for j := 1; j < len(parts); j++ {
			name, _, ok := strings.Cut(strings.TrimSpace(parts[j]), "=")
			if ok && strings.EqualFold(strings.TrimSpace(name), "charset") {
				parts[j] = "charset=utf-8"
			}
		}
		ranges[i] = strings.Join(parts, ";")
	}
	return strings.Join(ranges, ",")
}

// IsAcceptableCharset reports whether the request can accept the UTF-8 data
// representation. Write paths call this before mutations that return content.
func IsAcceptableCharset(r *http.Request) bool {
	return getNegotiation(r).charsetAcceptable
}

// parseQueryNegotiation parses the raw query string once and reports the $format
// value (empty when absent) and whether the $index system query option is
// present in either its prefixed or normalized form.
func parseQueryNegotiation(rawQuery string) (format string, hasIndex bool) {
	raw := oquery.ParseRawQuery(rawQuery)
	if _, ok := raw["$index"]; ok {
		hasIndex = true
	}

	normalized := oquery.NormalizeQueryParams(raw)
	if !hasIndex {
		_, hasIndex = normalized["$index"]
	}

	return normalized.Get("$format"), hasIndex
}

// WithNegotiation computes the request's content negotiation once and returns a
// context carrying the result. Call it at the start of request handling so that
// the response helpers reuse the cached decision instead of re-parsing.
func WithNegotiation(ctx context.Context, r *http.Request) context.Context {
	return context.WithValue(ctx, negotiationContextKey, computeNegotiation(r))
}

// getNegotiation returns the negotiation cached on the request context, computing
// it on demand (without caching) when absent. The fallback keeps direct callers
// of the exported helpers — tests and alternate entry points that never went
// through WithNegotiation — correct.
func getNegotiation(r *http.Request) *negotiation {
	if n, ok := r.Context().Value(negotiationContextKey).(*negotiation); ok {
		return n
	}
	return computeNegotiation(r)
}

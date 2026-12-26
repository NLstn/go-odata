package response

import (
	"mime"
	"net/http"
	"strconv"
	"strings"
)

// IsMediaStreamAcceptable checks a fixed, already encoded media representation.
// It deliberately does not use the JSON/Atom entity-response negotiation: media
// entities may have any MIME type, and their bytes cannot be transcoded here.
func IsMediaStreamAcceptable(r *http.Request, contentType string) bool {
	actual, actualParams, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	typePart, _, ok := strings.Cut(actual, "/")
	if !ok {
		return false
	}
	matchesParams := func(params map[string]string, overrideCharset bool) bool {
		for name, value := range params {
			if name == "charset" && overrideCharset {
				continue
			}
			actualValue, exists := actualParams[name]
			if !exists {
				return false
			}
			if name == "charset" {
				if !strings.EqualFold(value, actualValue) {
					return false
				}
			} else if value != actualValue {
				return false
			}
		}
		return true
	}
	if format, _ := parseQueryNegotiation(r.URL.RawQuery); format != "" {
		switch strings.ToLower(format) {
		case "json":
			format = "application/json"
		case "atom":
			format = "application/atom+xml"
		}
		media, params, err := mime.ParseMediaType(format)
		return err == nil && media == actual && matchesParams(params, false)
	}

	// A byte stream with no declared charset need not be UTF-8. When the
	// representation does declare a charset, honor an explicit Accept-Charset
	// preference without pretending to transcode its bytes.
	charsets := strings.Join(r.Header.Values("Accept-Charset"), ",")
	overrideCharset := strings.TrimSpace(charsets) != "" && actualParams["charset"] != ""
	if overrideCharset && !acceptsCharset(charsets, actualParams["charset"]) {
		return false
	}
	accept := strings.Join(r.Header.Values("Accept"), ",")
	if strings.TrimSpace(accept) == "" {
		return true
	}
	bestSpecificity, bestParams, bestQuality := -1, -1, 0.0
	for _, part := range splitMediaRanges(accept) {
		media, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		quality := 1.0
		if q, exists := params["q"]; exists {
			quality, err = strconv.ParseFloat(q, 64)
			if err != nil || !(quality >= 0 && quality <= 1) {
				continue
			}
			delete(params, "q")
		}
		if !matchesParams(params, overrideCharset) {
			continue
		}
		specificity := -1
		switch media {
		case actual:
			specificity = 2
		case typePart + "/*":
			specificity = 1
		case "*/*":
			specificity = 0
		}
		if specificity < 0 {
			continue
		}
		// The most specific matching media range assigns the quality, including
		// explicit q=0 exclusions. Matching parameters increase specificity.
		if specificity > bestSpecificity ||
			specificity == bestSpecificity && (len(params) > bestParams ||
				len(params) == bestParams && quality > bestQuality) {
			bestSpecificity, bestParams, bestQuality = specificity, len(params), quality
		}
	}
	return bestQuality > 0
}

// Commas inside quoted media parameters are not list delimiters.
func splitMediaRanges(header string) []string {
	var ranges []string
	start := 0
	quoted, escaped := false, false
	for i, ch := range header {
		if escaped {
			escaped = false
			continue
		}
		switch ch {
		case '\\':
			escaped = quoted
		case '"':
			quoted = !quoted
		case ',':
			if !quoted {
				ranges = append(ranges, header[start:i])
				start = i + 1
			}
		}
	}
	return append(ranges, header[start:])
}

package response

import (
	"mime"
	"net/http"
	"strconv"
	"strings"
)

// MetadataDocumentContentType negotiates the XML and JSON CSDL representations.
// XML is the default when no representation is preferred. The empty string
// means none of the supported representations satisfies the request.
func MetadataDocumentContentType(r *http.Request) string {
	return negotiateDocument(r, true)
}

// Service documents have a different format surface from entity responses:
// this implementation provides the JSON service document, not AtomPub.
func serviceDocumentContentType(r *http.Request) string {
	return negotiateDocument(r, false)
}

// PropertyJSONFormat describes the selected JSON representation for an
// individual property. Unlike entity collections, these handlers do not emit
// Atom; a JSON fallback in Accept may still satisfy the request.
type PropertyJSONFormat struct {
	ContentType       string
	MetadataLevel     string
	IEEE754Compatible bool
}

func NegotiatePropertyJSON(r *http.Request) PropertyJSONFormat {
	media, params := negotiateDocumentSelection(r, false)
	if media == "" {
		return PropertyJSONFormat{}
	}
	level := params["odata.metadata"]
	if level == "" {
		level = params["metadata"]
	}
	if level == "" {
		level = MetadataMinimal
	}
	level = strings.ToLower(level)
	contentType := media + ";odata.metadata=" + level
	ieee := strings.EqualFold(params["ieee754compatible"], "true")
	if ieee {
		contentType += ";IEEE754Compatible=true"
	}
	if _, ok := params["charset"]; ok {
		contentType += ";charset=utf-8"
	}
	return PropertyJSONFormat{ContentType: contentType, MetadataLevel: level, IEEE754Compatible: ieee}
}

func negotiateDocument(r *http.Request, metadata bool) string {
	media, params := negotiateDocumentSelection(r, metadata)
	if _, ok := params["charset"]; ok {
		return media + ";charset=utf-8"
	}
	return media
}

func negotiateDocumentSelection(r *http.Request, metadata bool) (string, map[string]string) {
	format, _ := parseQueryNegotiation(r.URL.RawQuery)
	defaultType := "application/json"
	if metadata {
		defaultType = "application/xml"
	}
	charset := strings.Join(r.Header.Values("Accept-Charset"), ",")
	supported := func(media string) bool { return media == "application/json" || metadata && media == "application/xml" }
	normalize := func(media string) string {
		// Retain the historically accepted text/xml alias for explicit metadata requests.
		if metadata && media == "text/xml" {
			return "application/xml"
		}
		return media
	}
	acceptableParams := func(params map[string]string, overrideCharset bool) bool {
		for name, value := range params {
			if name == "q" {
				continue
			}
			if name == "charset" {
				if !overrideCharset && !strings.EqualFold(value, "utf-8") {
					return false
				}
				continue
			}
			if metadata {
				return false
			}
			if !supportedFormatParameters([]string{name + "=" + value}, true) {
				return false
			}
		}
		return true
	}
	if format != "" {
		switch format {
		case "json":
			format = "application/json"
		case "xml":
			if metadata {
				format = "application/xml"
			}
		}
		media, params, err := mime.ParseMediaType(format)
		media = normalize(media)
		if err != nil || !supported(media) || !acceptableParams(params, false) {
			return "", nil
		}
		return media, params
	}
	overrideCharset := strings.TrimSpace(charset) != ""
	if overrideCharset && !acceptsUTF8(charset) {
		return "", nil
	}
	accept := strings.Join(r.Header.Values("Accept"), ",")
	if strings.TrimSpace(accept) == "" {
		return defaultType, nil
	}
	type match struct {
		quality     float64
		specificity int
		params      map[string]string
	}
	best := map[string]match{"application/xml": {specificity: -1}, "application/json": {specificity: -1}}
	// Specificity determines the quality assigned to each representation, so an
	// explicit q=0 exclusion must not be overridden by a less specific wildcard.
	for _, part := range strings.Split(accept, ",") {
		media, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil || !acceptableParams(params, overrideCharset) {
			continue
		}
		media = normalize(media)
		quality := 1.0
		if q, ok := params["q"]; ok {
			quality, err = strconv.ParseFloat(q, 64)
			if err != nil || !(quality >= 0 && quality <= 1) {
				continue
			}
		}
		for candidate, previous := range best {
			if !supported(candidate) {
				continue
			}
			specificity := -1
			switch media {
			case candidate:
				specificity = 2
			case "application/*":
				specificity = 1
			case "*/*":
				specificity = 0
			}
			if specificity < 0 {
				continue
			}
			if specificity > previous.specificity || specificity == previous.specificity && quality > previous.quality {
				best[candidate] = match{quality, specificity, params}
			}
		}
	}
	chosen := defaultType
	json, xml := best["application/json"], best["application/xml"]
	if metadata && (json.quality > xml.quality || json.quality == xml.quality && json.specificity >= xml.specificity && json.specificity == 2) {
		chosen = "application/json"
	}
	if best[chosen].quality <= 0 {
		return "", nil
	}
	return chosen, best[chosen].params
}

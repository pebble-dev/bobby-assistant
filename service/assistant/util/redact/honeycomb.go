package redact

import (
	"context"
	"golang.org/x/exp/slices"
	"net/url"
	"regexp"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

var sensitiveQueryParams = []string{
	"access_token", // our mapbox API key
	"prompt",       // the user's prompt
	"threadId",     // the thread the prompt belongs to, if any
	"lon", "lat",   // user's location as sent to us
	"geocode",   // the user's location as sent to the weather API
	"apiKey",    // the API key for the weather service
	"proximity", // the target location for a POI lookup
	"tzOffset",  // user's timezone offset as sent to us
	"token",     // user's auth (timeline) token, identifies them uniquely.
}
var mapboxPathRegex = regexp.MustCompile(`^/geocoding/v5/mapbox\.places/.+?.json$`)

func redactQuery(query string) string {
	values, err := url.ParseQuery(query)
	if err != nil {
		return "[parse error redacted for safety]"
	}
	newValues := url.Values{}
	for k, v := range values {
		if slices.Contains(sensitiveQueryParams, k) {
			newValues[k] = []string{"redacted"}
		} else {
			newValues[k] = v
		}
	}
	return newValues.Encode()
}

func cleanPath(path string) string {
	if mapboxPathRegex.MatchString(path) {
		return "/geocoding/v5/mapbox.places/[place].json"
	}
	return path
}

func cleanUrl(u string) string {
	parsedUrl, err := url.Parse(u)
	if err != nil {
		return "[parse error redacted for safety]"
	}
	parsedUrl.Path = cleanPath(parsedUrl.Path)
	parsedUrl.RawQuery = redactQuery(parsedUrl.RawQuery)
	return parsedUrl.String()
}

func CleanHoneycomb(data map[string]any) {
	// HTTP requests contain a bunch of PII. We don't want to send that to Honeycomb.
	if query, ok := data["request.query"]; ok {
		if queryStr, ok := query.(string); ok {
			data["request.query"] = redactQuery(queryStr)
		}
	}
	if path, ok := data["request.path"]; ok {
		if pathStr, ok := path.(string); ok {
			data["request.path"] = cleanPath(pathStr)
		}
	}
	if u, ok := data["request.url"]; ok {
		if urlStr, ok := u.(string); ok {
			data["request.url"] = cleanUrl(urlStr)
		}
	}
}

// urlRegex finds URLs embedded in free text, such as the message of a *url.Error.
var urlRegex = regexp.MustCompile(`https?://[^\s"]+`)

// cleanText cleans every URL embedded in a free-text string.
func cleanText(s string) string {
	return urlRegex.ReplaceAllStringFunc(s, cleanUrl)
}

// Exporter scrubs sensitive HTTP attributes, and URLs in recorded errors, before delegating to the real exporter.
// Wrap it around the OTLP exporter: trace.WithBatcher(redact.Exporter{exporter}).
type Exporter struct{ sdktrace.SpanExporter }

func (e Exporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	out := make([]sdktrace.ReadOnlySpan, len(spans))
	for i, s := range spans {
		out[i] = redactSpan(s)
	}
	return e.SpanExporter.ExportSpans(ctx, out)
}

// span overrides the parts of a ReadOnlySpan that can contain sensitive data.
type span struct {
	sdktrace.ReadOnlySpan
	attrs  []attribute.KeyValue
	events []sdktrace.Event
	status sdktrace.Status
}

func (s span) Attributes() []attribute.KeyValue { return s.attrs }
func (s span) Events() []sdktrace.Event         { return s.events }
func (s span) Status() sdktrace.Status          { return s.status }

func redactSpan(s sdktrace.ReadOnlySpan) sdktrace.ReadOnlySpan {
	attrs := s.Attributes()
	out := make([]attribute.KeyValue, 0, len(attrs))
	for _, a := range attrs {
		if a.Value.Type() == attribute.STRING {
			if v, ok := cleanAttr(string(a.Key), a.Value.AsString()); ok {
				a.Value = attribute.StringValue(v)
			}
		}
		out = append(out, a)
	}
	status := s.Status()
	status.Description = cleanText(status.Description)
	return span{s, out, redactEvents(s.Events()), status}
}

// redactEvents cleans URLs in event attributes. RecordError puts the error message there, and errors from
// http.Client include the full request URL. The input is copied, not modified.
func redactEvents(events []sdktrace.Event) []sdktrace.Event {
	out := make([]sdktrace.Event, len(events))
	for i, e := range events {
		attrs := make([]attribute.KeyValue, len(e.Attributes))
		for j, a := range e.Attributes {
			if a.Value.Type() == attribute.STRING {
				a.Value = attribute.StringValue(cleanText(a.Value.AsString()))
			}
			attrs[j] = a
		}
		e.Attributes = attrs
		out[i] = e
	}
	return out
}

// cleanAttr maps OTel attribute names to the cleaner for that value.
func cleanAttr(key, val string) (string, bool) {
	switch key {
	case "url.query":
		return redactQuery(val), true
	case "url.path":
		return cleanPath(val), true
	case "url.full", "http.url", "http.target":
		// url.full (client) and http.target (legacy server) carry path+query
		// together, so cleanUrl covers both the mapbox path and the params.
		return cleanUrl(val), true
	}
	return "", false
}

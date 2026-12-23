package cdpmonitor

import (
	"encoding/json"
	"strings"

	"github.com/kernel/kernel-images/server/lib/events"
	oapi "github.com/kernel/kernel-images/server/lib/oapi"
)

func ptrOf[T any](v T) *T { return &v }

// optPtr returns a pointer to s, or nil when s is empty.
func optPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// marshalNavEventContext marshals a navContext and sequence number into the
// BrowserEventContext JSON payload used by network_idle, page_layout_settled,
// and page_navigation_settled events.
func marshalNavEventContext(ctx navContext, seq int) json.RawMessage {
	data, _ := json.Marshal(oapi.BrowserEventContext{
		SessionId:  ctx.sessionID,
		TargetId:   ctx.targetID,
		TargetType: oapi.BrowserTargetType(ctx.targetType),
		FrameId:    ptrOf(ctx.frameID),
		LoaderId:   ptrOf(ctx.loaderID),
		Url:        ptrOf(ctx.url),
		NavSeq:     int64(seq),
	})
	return data
}

// consoleArgString extracts a display string from a CDP console argument.
// For strings it unquotes the JSON value; for other types it returns the raw JSON.
func consoleArgString(a cdpRuntimeRemoteObject) string {
	if len(a.Value) == 0 {
		return a.Type // e.g. "undefined", "null"
	}
	if a.Type == "string" {
		var s string
		if json.Unmarshal(a.Value, &s) == nil {
			return s
		}
	}
	return string(a.Value)
}

// isTextualResource reports whether the resource warrants body capture.
// resourceType is checked first; mimeType is a fallback for resources with no type (e.g. in-flight at attach time).
func isTextualResource(resourceType, mimeType string) bool {
	switch resourceType {
	case "Font", "Image", "Media", "Stylesheet", "Script":
		return false
	}
	return isCapturedMIME(mimeType)
}

// isCapturedMIME returns true for MIME types whose bodies are worth capturing.
// Uses an allow-list of known textual types; everything else is excluded.
func isCapturedMIME(mime string) bool {
	if mime == "" {
		return false
	}
	// Allow plain text subtypes.
	if strings.HasPrefix(mime, "text/plain") ||
		strings.HasPrefix(mime, "text/html") ||
		strings.HasPrefix(mime, "text/xml") ||
		strings.HasPrefix(mime, "text/csv") {
		return true
	}
	// Allow structured application types.
	if strings.HasPrefix(mime, "application/json") ||
		strings.HasPrefix(mime, "application/xml") ||
		strings.HasPrefix(mime, "application/x-www-form-urlencoded") ||
		strings.HasPrefix(mime, "application/graphql") {
		return true
	}
	// Allow application types with text-based suffixes (vnd.api+json, problem+json, ld+json).
	return hasStructuredSuffix(mime)
}

// hasStructuredSuffix reports whether mime is an application/ type ending in
// +json, +xml or +csv. CDP normally reports mimeType without parameters; they
// are cut anyway so a suffix inside a parameter value never matches.
func hasStructuredSuffix(mime string) bool {
	sub, ok := strings.CutPrefix(mime, "application/")
	if !ok {
		return false
	}
	sub, _, _ = strings.Cut(sub, ";")
	sub = strings.TrimSpace(sub)
	for _, textSuffix := range []string{"+json", "+xml", "+csv"} {
		if strings.HasSuffix(sub, textSuffix) {
			return true
		}
	}
	return false
}

// structuredPrefixes lists MIME type prefixes that warrant full (8 KB) body capture.
var structuredPrefixes = []string{
	"application/json",
	"application/xml",
	"application/x-www-form-urlencoded",
	"application/graphql",
	"text/xml",
	"text/csv",
}

// bodyCapFor returns the max body capture size for a MIME type.
// Structured data (JSON, XML, CSV, form data) gets 8 KB; everything else gets 4 KB.
// Application types with +json, +xml, or +csv suffixes are also treated as structured,
// matching the allow-list in isCapturedMIME.
func bodyCapFor(mime string) int {
	const fullCap = events.CapturedFieldCap
	const contextCap = 4 * 1024
	for _, p := range structuredPrefixes {
		if strings.HasPrefix(mime, p) {
			return fullCap
		}
	}
	if hasStructuredSuffix(mime) {
		return fullCap
	}
	return contextCap
}

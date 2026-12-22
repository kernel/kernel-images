package cdpmonitor

import (
	"testing"

	"github.com/kernel/kernel-images/server/lib/events"
	"github.com/stretchr/testify/assert"
)

func TestIsTextualResourceStructuredSuffix(t *testing.T) {
	tests := []struct {
		resourceType string
		mime         string
		want         bool
	}{
		{"XHR", "application/json", true},
		{"Fetch", "application/vnd.api+json", true},
		{"XHR", "application/vnd.api+json; charset=utf-8", true},
		{"Fetch", "application/problem+json", true},
		{"XHR", "application/ld+json", true},
		{"Fetch", "application/atom+xml", true},
		{"", "application/problem+xml", true},
		{"Fetch", "application/octet-stream", false},
		{"Fetch", "application/octet-stream; profile=foo+json", false},
		{"XHR", "image/svg+xml", false},
		{"Image", "image/svg+xml", false},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, isTextualResource(tt.resourceType, tt.mime), "%s %s", tt.resourceType, tt.mime)
	}
}

func TestBodyCapForStructuredSuffix(t *testing.T) {
	assert.Equal(t, events.CapturedFieldCap, bodyCapFor("application/problem+json"))
	assert.Equal(t, events.CapturedFieldCap, bodyCapFor("application/vnd.api+json; charset=utf-8"))
	assert.Equal(t, 4*1024, bodyCapFor("application/octet-stream; profile=foo+json"))
	assert.Equal(t, 4*1024, bodyCapFor("text/html"))
}

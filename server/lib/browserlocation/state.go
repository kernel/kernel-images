package browserlocation

import (
	"encoding/json"
	"os"
	"strings"
)

const defaultStatePath = "/run/kernel/browser-location.json"

// StatePath is where the image API persists the accepted location bundle.
func StatePath() string {
	if value := strings.TrimSpace(os.Getenv("KERNEL_BROWSER_LOCATION_STATE_PATH")); value != "" {
		return value
	}
	return defaultStatePath
}

// AcceptedLocation is the location of the persisted accepted bundle.
type AcceptedLocation struct {
	Generation int64    `json:"generation"`
	Locale     string   `json:"locale"`
	TimeZone   string   `json:"timezone"`
	Languages  []string `json:"languages"`
}

// ReadAccepted returns the location of the persisted accepted bundle, or nil
// when none has been accepted.
func ReadAccepted(data []byte) *AcceptedLocation {
	var state struct {
		Accepted *AcceptedLocation `json:"accepted"`
	}
	if json.Unmarshal(data, &state) != nil {
		return nil
	}
	return state.Accepted
}

// ReadConfirmed excludes records written before the image distinguished a
// requested location from one acknowledged by Chromium.
func ReadConfirmed(data []byte) (*AcceptedLocation, error) {
	var state struct {
		Accepted  *AcceptedLocation `json:"accepted"`
		Confirmed bool              `json:"confirmed"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	if !state.Confirmed {
		return nil, nil
	}
	return state.Accepted, nil
}

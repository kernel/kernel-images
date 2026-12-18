package browserlocation

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"golang.org/x/text/language"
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

// MaxGeneration is the largest integer a CDP number holds exactly.
const MaxGeneration = 1<<53 - 1

func (location AcceptedLocation) Validate() error {
	if location.Generation < 1 {
		return fmt.Errorf("location generation must be positive")
	}
	if location.Generation > MaxGeneration {
		return fmt.Errorf("location generation must not exceed 2^53-1")
	}
	capabilities := Current()
	if !capabilities.SupportsTimeZone(location.TimeZone) {
		return fmt.Errorf("unsupported location timezone")
	}
	zonePath, err := ZonePath(location.TimeZone)
	if err != nil {
		return err
	}
	if _, err := os.Stat(zonePath); err != nil {
		return fmt.Errorf("unsupported location timezone")
	}
	if !capabilities.SupportsLocale(location.Locale) {
		return fmt.Errorf("unsupported location locale")
	}
	if len(location.Languages) == 0 || location.Languages[0] != location.Locale {
		return fmt.Errorf("location languages must start with locale")
	}
	for _, value := range location.Languages {
		tag, err := language.Parse(value)
		if err != nil || tag.String() != value {
			return fmt.Errorf("location languages must be canonical BCP 47")
		}
	}
	return nil
}

type State struct {
	Accepted  *AcceptedLocation `json:"accepted,omitempty"`
	Confirmed bool              `json:"confirmed,omitempty"`
}

// Legacy records may be retried over CDP but cannot seed Chromium.
func (s State) StartupLocation() *AcceptedLocation {
	if !s.Confirmed {
		return nil
	}
	return s.Accepted
}

func LoadState(readFile func(string) ([]byte, error)) State {
	data, err := readFile(StatePath())
	if errors.Is(err, os.ErrNotExist) {
		return State{}
	}
	var state State
	if err == nil {
		err = json.Unmarshal(data, &state)
	}
	if err == nil && state.Accepted != nil {
		err = state.Accepted.Validate()
	}
	if err == nil && state.Confirmed && state.Accepted == nil {
		err = errors.New("missing confirmed location")
	}
	if err != nil {
		slog.Warn("ignoring unreadable or invalid browser location record", "error", err)
		return State{}
	}
	return state
}

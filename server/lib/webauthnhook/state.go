// The on/off switch set by PUT /webauthn/hook is written to
// /run/kernel/webauthn-hook.json. If the kernel-images API process restarts,
// it reads the file and turns the hook back on, so browsers with armed
// passkeys keep working. /run is per boot, so a new VM always starts with the
// hook off. A file that cannot be read means off.

package webauthnhook

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"

	"github.com/kernel/kernel-images/server/lib/statefile"
)

// DefaultStatePath sits with the other per-boot state the control plane
// hands the VM.
const DefaultStatePath = "/run/kernel/webauthn-hook.json"

type persisted struct {
	Enabled bool   `json:"enabled"`
	Rebind  string `json:"rebind,omitempty"`
}

// loadState reads the state a previous run left. Anything unreadable leaves
// the hook off, which is the browser's own behavior.
func loadState(path string, log *slog.Logger) persisted {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return persisted{}
	}
	var p persisted
	if err == nil {
		err = json.Unmarshal(data, &p)
	}
	if err != nil {
		log.Error("webauthn: could not read the hook state; leaving the hook off", "path", path, "err", err)
		return persisted{}
	}
	return p
}

func saveState(path string, p persisted) error {
	if err := statefile.WriteJSON(path, p); err != nil {
		return fmt.Errorf("persist webauthn hook state: %w", err)
	}
	return nil
}

package browserlocation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// Record is Chromium's validated selection, not the image's requested bundle.
// The generation is stored as a string, like Chromium's other 64-bit prefs.
type Record struct {
	Version         int    `json:"version"`
	Generation      string `json:"generation"`
	Locale          string `json:"locale"`
	AcceptLanguages string `json:"acceptLanguages"`
	Timezone        string `json:"timezone"`
}

const prefKey = "browser_location"

type object = map[string]json.RawMessage

func localStatePath(dir string) string {
	// Do not clean a browser-provided directory: symlink/.. is resolved by the OS.
	return dir + string(os.PathSeparator) + "Local State"
}

func readLocalState(dir string) (object, object, os.FileInfo, error) {
	path := localStatePath(dir)
	root, kernel := object{}, object{}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return root, kernel, nil, nil
	}
	if err != nil {
		return nil, nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, nil, fmt.Errorf("Local State is not a regular file")
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := json.Unmarshal(data, &root); err != nil || root == nil {
		return nil, nil, nil, fmt.Errorf("Local State is not a JSON object")
	}
	if v, ok := root["kernel"]; ok {
		if err := json.Unmarshal(v, &kernel); err != nil || kernel == nil {
			return nil, nil, nil, fmt.Errorf("Local State kernel is not a JSON object")
		}
	}
	return root, kernel, info, nil
}

func VerifyRecord(dir string, want Record) error {
	_, kernel, _, err := readLocalState(dir)
	if err != nil {
		return err
	}
	var got Record
	if json.Unmarshal(kernel[prefKey], &got) != nil || got != want {
		return fmt.Errorf("Local State does not contain the selected browser location (generation %s)", want.Generation)
	}
	return nil
}

// StageRecord runs on the extracted archive before it can replace live user-data.
func StageRecord(dir string, record *Record) error {
	path := localStatePath(dir)
	root, kernel, info, err := readLocalState(dir)
	if err != nil {
		return err
	}
	if info != nil && info.Mode().Perm()&0600 != 0600 {
		return fmt.Errorf("staged Local State must be readable and writable by its owner")
	}
	if record == nil {
		if _, ok := kernel[prefKey]; !ok {
			return nil
		}
		delete(kernel, prefKey)
	} else {
		value, err := json.Marshal(record)
		if err != nil {
			return err
		}
		kernel[prefKey] = value
	}
	if len(kernel) == 0 {
		delete(root, "kernel")
	} else {
		value, err := json.Marshal(kernel)
		if err != nil {
			return err
		}
		root["kernel"] = value
	}
	mode := os.FileMode(0600)
	if info == nil {
		info, err = os.Stat(dir)
		if err != nil {
			return err
		}
	} else {
		mode = info.Mode().Perm()
	}
	f, err := os.CreateTemp(dir, ".local-state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	owner := info.Sys().(*syscall.Stat_t)
	if err = f.Chown(int(owner.Uid), int(owner.Gid)); err != nil {
		return err
	}
	if err = f.Chmod(mode); err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	if err = enc.Encode(root); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// StartupZone recovers the OS half of the saved selection even when the old
// process died between writing Local State and the live /etc/localtime change.
func StartupZone(dir, bootDefault string) (string, error) {
	bootDefault = strings.TrimSpace(bootDefault)
	if dir == "" {
		return bootDefault, fmt.Errorf("empty Chromium user data directory")
	}
	_, kernel, _, err := readLocalState(dir)
	if err != nil {
		return bootDefault, err
	}
	raw, exists := kernel[prefKey]
	if !exists {
		return bootDefault, nil
	}
	var record Record
	if json.Unmarshal(raw, &record) != nil || record.Version != 1 || !Current().SupportsTimeZone(record.Timezone) {
		return bootDefault, fmt.Errorf("invalid saved browser location")
	}
	generation, err := strconv.ParseUint(record.Generation, 10, 53)
	first, _, _ := strings.Cut(record.AcceptLanguages, ",")
	if err != nil || generation == 0 || record.Locale == "" || first != record.Locale {
		return bootDefault, fmt.Errorf("invalid saved browser location")
	}
	return record.Timezone, nil
}

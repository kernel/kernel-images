package api

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	oapi "github.com/kernel/kernel-images/server/lib/oapi"
	"github.com/kernel/kernel-images/server/lib/profilerecover"
	"github.com/kernel/kernel-images/server/lib/zstdutil"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func TestFlagsContentNonEmpty(t *testing.T) {
	emptyArr := `{}`
	fl := `{"flags":[]}`
	real := `{"flags":["--kiosk"]}`
	require.False(t, flagsContentNonEmpty(&emptyArr))
	require.False(t, flagsContentNonEmpty(&fl))
	require.True(t, flagsContentNonEmpty(&real))
}

func TestPoliciesContentNonEmpty(t *testing.T) {
	emptyObj := `{}`
	real := `{"DefaultCookiesSetting": 1}`
	require.False(t, policiesContentNonEmpty(&emptyObj))
	require.True(t, policiesContentNonEmpty(&real))
}

func TestChromiumConfigureModeFor(t *testing.T) {
	stringPtr := func(value string) *string { return &value }

	tests := []struct {
		name     string
		state    chromiumConfigureState
		strategy oapi.ChromiumConfigureParamsExtensionLoadStrategy
		want     chromiumConfigureMode
	}{
		{name: "no restart fields", strategy: oapi.Restart, want: chromiumConfigureModeLive},
		{name: "display only", state: chromiumConfigureState{displayJSON: stringPtr(`{"width":1280}`)}, strategy: oapi.Restart, want: chromiumConfigureModeLive},
		{name: "start URL only", state: chromiumConfigureState{startURLRaw: stringPtr("https://example.com")}, strategy: oapi.Restart, want: chromiumConfigureModeLive},
		{name: "empty policies", state: chromiumConfigureState{chromePoliciesJSON: stringPtr(`{}`)}, strategy: oapi.Restart, want: chromiumConfigureModeLive},
		{name: "nonempty policies", state: chromiumConfigureState{chromePoliciesJSON: stringPtr(`{"QuicAllowed":false}`)}, strategy: oapi.PreferCdp, want: chromiumConfigureModeRestart},
		{name: "invalid policies", state: chromiumConfigureState{chromePoliciesJSON: stringPtr(`{bad-json`)}, strategy: oapi.PreferCdp, want: chromiumConfigureModeRestart},
		{name: "empty flags", state: chromiumConfigureState{chromiumFlagsJSON: stringPtr(`{"flags":[]}`)}, strategy: oapi.Restart, want: chromiumConfigureModeLive},
		{name: "nonempty flags", state: chromiumConfigureState{chromiumFlagsJSON: stringPtr(`{"flags":["--kiosk"]}`)}, strategy: oapi.PreferCdp, want: chromiumConfigureModeRestart},
		{name: "invalid flags", state: chromiumConfigureState{chromiumFlagsJSON: stringPtr(`{bad-json`)}, strategy: oapi.PreferCdp, want: chromiumConfigureModeRestart},
		{name: "profile", state: chromiumConfigureState{hasProfile: true}, strategy: oapi.PreferCdp, want: chromiumConfigureModeRestart},
		{name: "extensions default restart", state: chromiumConfigureState{extItems: []extensionZipItem{{name: "test"}}}, strategy: oapi.Restart, want: chromiumConfigureModeRestart},
		{name: "extensions prefer CDP", state: chromiumConfigureState{extItems: []extensionZipItem{{name: "test"}}}, strategy: oapi.PreferCdp, want: chromiumConfigureModePreferCDPExtensions},
		{name: "display and extensions prefer CDP", state: chromiumConfigureState{displayJSON: stringPtr(`{"width":1280}`), extItems: []extensionZipItem{{name: "test"}}}, strategy: oapi.PreferCdp, want: chromiumConfigureModePreferCDPExtensions},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, chromiumConfigureModeFor(&tt.state, tt.strategy))
		})
	}
}

func TestChromiumConfigureExtensionLoadStrategy(t *testing.T) {
	strategy, msg := chromiumConfigureExtensionLoadStrategy(oapi.ChromiumConfigureParams{})
	require.Empty(t, msg)
	require.Equal(t, oapi.Restart, strategy)

	preferCDP := oapi.PreferCdp
	strategy, msg = chromiumConfigureExtensionLoadStrategy(oapi.ChromiumConfigureParams{ExtensionLoadStrategy: &preferCDP})
	require.Empty(t, msg)
	require.Equal(t, oapi.PreferCdp, strategy)

	invalid := oapi.ChromiumConfigureParamsExtensionLoadStrategy("invalid")
	_, msg = chromiumConfigureExtensionLoadStrategy(oapi.ChromiumConfigureParams{ExtensionLoadStrategy: &invalid})
	require.Equal(t, "extension_load_strategy must be restart or prefer_cdp", msg)
}

func TestChromiumConfigureGeneratedClientQuery(t *testing.T) {
	preferCDP := oapi.PreferCdp
	req, err := oapi.NewChromiumConfigureRequestWithBody(
		"http://example.test",
		&oapi.ChromiumConfigureParams{ExtensionLoadStrategy: &preferCDP},
		"multipart/form-data; boundary=test",
		strings.NewReader("--test--"),
	)
	require.NoError(t, err)
	require.Equal(t, "prefer_cdp", req.URL.Query().Get("extension_load_strategy"))

	req, err = oapi.NewChromiumConfigureRequestWithBody(
		"http://example.test",
		nil,
		"multipart/form-data; boundary=test",
		strings.NewReader("--test--"),
	)
	require.NoError(t, err)
	require.Empty(t, req.URL.RawQuery)
}

func TestChromiumConfigureActionables(t *testing.T) {
	emptyFlags := `{"flags":[]}`
	realFlags := `{"flags":["--kiosk"]}`
	emptyPolicies := `{}`
	realPolicies := `{"QuicAllowed":false}`

	tests := []struct {
		name  string
		state chromiumConfigureState
		want  int
	}{
		{name: "empty flags", state: chromiumConfigureState{chromiumFlagsJSON: &emptyFlags}},
		{name: "nonempty flags", state: chromiumConfigureState{chromiumFlagsJSON: &realFlags}, want: 1},
		{name: "empty policies", state: chromiumConfigureState{chromePoliciesJSON: &emptyPolicies}},
		{name: "nonempty policies", state: chromiumConfigureState{chromePoliciesJSON: &realPolicies}, want: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, cfgActionables(&tt.state))
		})
	}
}

func TestChromiumStartURLSpec(t *testing.T) {
	bareHost := "roblox.com"
	out, errs := chromiumStartURLSpec(&bareHost)
	require.Empty(t, errs)
	require.True(t, out.needsNav)
	require.Equal(t, "https://roblox.com", out.url)

	plain := "https://example.com/"
	out, errs = chromiumStartURLSpec(&plain)
	require.Empty(t, errs)
	require.True(t, out.needsNav)
	require.Equal(t, plain, out.url)

	fileURL := "file:///etc/passwd"
	out, errs = chromiumStartURLSpec(&fileURL)
	require.Empty(t, errs)
	require.Equal(t, fileURL, out.url)

	longURL := strings.Repeat("a", maxStartURLLen+1)
	_, errs = chromiumStartURLSpec(&longURL)
	require.NotEmpty(t, errs)
}

func TestStripProfileSessionRestore(t *testing.T) {
	prepared := t.TempDir()
	sessions := filepath.Join(prepared, "Default", "Sessions")
	require.NoError(t, os.MkdirAll(sessions, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sessions, "Session_123"), []byte("tabs"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(prepared, "Default", "Preferences"), []byte("{}"), 0o644))

	require.NoError(t, stripProfileSessionRestore(prepared))

	_, err := os.Stat(sessions)
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(prepared, "Default", "Preferences"))
	require.NoError(t, err)

	// Absent Sessions directory is a no-op, not an error.
	require.NoError(t, stripProfileSessionRestore(prepared))
}

func TestChromiumValidateFlags(t *testing.T) {
	valid := `{"flags":["--kiosk"]}`
	plan, err := chromiumValidateFlags(&valid)
	require.NoError(t, err)
	require.Equal(t, []string{"--kiosk"}, plan.flags)

	empty := `{"flags":[]}`
	plan, err = chromiumValidateFlags(&empty)
	require.NoError(t, err)
	require.Nil(t, plan)

	cases := []string{
		`{bad-json`,
		`{"flags":[""]}`,
		`{"flags":["kiosk"]}`,
	}
	for _, tc := range cases {
		_, err := chromiumValidateFlags(&tc)
		require.Error(t, err, "case %s", tc)
		var bad cfgBadRequestError
		require.ErrorAs(t, err, &bad)
	}
}

func TestChromiumValidatePoliciesBadRequest(t *testing.T) {
	blocked := `{"ExtensionSettings":{}}`
	_, err := chromiumValidatePolicies(&blocked)
	require.Error(t, err)
	var bad cfgBadRequestError
	require.ErrorAs(t, err, &bad)
}

func TestChromiumParseDisplayPartsValidation(t *testing.T) {
	badJSON := `{bad-json`
	_, msg := chromiumParseDisplayParts(&badJSON)
	require.Equal(t, "invalid display JSON", msg)

	empty := `{}`
	_, msg = chromiumParseDisplayParts(&empty)
	require.Equal(t, "display payload empty", msg)
}

func TestChromiumCfgParseMultipart(t *testing.T) {
	buf := bytes.NewBuffer(nil)
	w := multipart.NewWriter(buf)

	require.NoError(t, w.WriteField("chrome_policies", `{"HttpsUpgradesEnabled":false}`))
	require.NoError(t, w.WriteField("strip_components", "2"))
	require.NoError(t, w.WriteField("start_url", "https://kernel.example/route"))

	require.NoError(t, w.Close())

	br := multipart.NewReader(buf, w.Boundary())
	st := &chromiumConfigureState{}
	err := chromiumCfgParseMultipart(br, st)
	defer st.cleanup()
	require.NoError(t, err)

	require.True(t, policiesContentNonEmpty(st.chromePoliciesJSON))
	require.Equal(t, 2, st.stripComponents)
	require.NotNil(t, st.startURLRaw)
	require.Equal(t, "https://kernel.example/route", strings.TrimSpace(*st.startURLRaw))
}

func TestChromiumCfgParseMultipartValidation(t *testing.T) {
	cases := []struct {
		name  string
		build func(*testing.T, *multipart.Writer)
		want  string
	}{
		{
			name: "invalid strip_components",
			build: func(t *testing.T, w *multipart.Writer) {
				t.Helper()
				require.NoError(t, w.WriteField("strip_components", "-1"))
			},
			want: "strip_components must be a non-negative integer",
		},
		{
			name: "duplicate scalar",
			build: func(t *testing.T, w *multipart.Writer) {
				t.Helper()
				require.NoError(t, w.WriteField("start_url", "https://a.example"))
				require.NoError(t, w.WriteField("start_url", "https://b.example"))
			},
			want: "duplicate start_url field",
		},
		{
			name: "incomplete extension pair",
			build: func(t *testing.T, w *multipart.Writer) {
				t.Helper()
				require.NoError(t, w.WriteField("extensions.name", "missingzip"))
			},
			want: "each extension pair needs extensions.zip_file plus extensions.name",
		},
		{
			name: "duplicate extension zip",
			build: func(t *testing.T, w *multipart.Writer) {
				t.Helper()
				part, err := w.CreateFormFile("extensions.zip_file", "one.zip")
				require.NoError(t, err)
				_, err = io.WriteString(part, "first")
				require.NoError(t, err)
				part, err = w.CreateFormFile("extensions.zip_file", "two.zip")
				require.NoError(t, err)
				_, err = io.WriteString(part, "second")
				require.NoError(t, err)
			},
			want: "duplicate extensions.zip_file pair",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := bytes.NewBuffer(nil)
			w := multipart.NewWriter(buf)
			tc.build(t, w)
			require.NoError(t, w.Close())

			st := &chromiumConfigureState{}
			err := chromiumCfgParseMultipart(multipart.NewReader(buf, w.Boundary()), st)
			defer st.cleanup()
			require.EqualError(t, err, tc.want)
			var parseErr chromiumCfgParseError
			require.True(t, errors.As(err, &parseErr))
			require.False(t, parseErr.internal)
		})
	}
}

func TestChromiumCfgParseMultipartMultipleExtensionPairs(t *testing.T) {
	buf := bytes.NewBuffer(nil)
	w := multipart.NewWriter(buf)

	part, err := w.CreateFormFile("extensions.zip_file", "one.zip")
	require.NoError(t, err)
	_, err = io.WriteString(part, "not validated by parser")
	require.NoError(t, err)
	require.NoError(t, w.WriteField("extensions.name", "one"))

	require.NoError(t, w.WriteField("extensions.name", "two"))
	part, err = w.CreateFormFile("extensions.zip_file", "two.zip")
	require.NoError(t, err)
	_, err = io.WriteString(part, "not validated by parser")
	require.NoError(t, err)
	require.NoError(t, w.Close())

	st := &chromiumConfigureState{}
	err = chromiumCfgParseMultipart(multipart.NewReader(buf, w.Boundary()), st)
	defer st.cleanup()
	require.NoError(t, err)
	require.Len(t, st.extItems, 2)
	require.Equal(t, "one", st.extItems[0].name)
	require.Equal(t, "two", st.extItems[1].name)
}

func TestChromiumCfgParseMultipartStreamingProfileArchive(t *testing.T) {
	prevUserData := userDataProfileDir
	userDataProfileDir = filepath.Join(t.TempDir(), "user-data")
	t.Cleanup(func() { userDataProfileDir = prevUserData })

	makeArchive := func(t *testing.T, prefix string) []byte {
		t.Helper()
		src := t.TempDir()
		root := filepath.Join(src, prefix)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "Default", "Sessions"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "Local State"), []byte(`{"ok":true}`), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "Default", "Sessions", "Tabs_1"), []byte("tabs"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "Default", "Preferences"), []byte(`{}`), 0o644))
		blob, err := zstdutil.TarZstdDirToBytes(src, zstdutil.LevelFastest)
		require.NoError(t, err)
		return blob
	}

	t.Run("streams directly into staging dir and skips sessions when start_url precedes archive", func(t *testing.T) {
		archive := makeArchive(t, "")
		buf := bytes.NewBuffer(nil)
		w := multipart.NewWriter(buf)
		require.NoError(t, w.WriteField("start_url", "https://example.com"))
		part, err := w.CreateFormFile("profile_archive", "profile.tar.zst")
		require.NoError(t, err)
		_, err = part.Write(archive)
		require.NoError(t, err)
		require.NoError(t, w.Close())

		st := &chromiumConfigureState{}
		require.NoError(t, chromiumCfgParseMultipart(multipart.NewReader(buf, w.Boundary()), st))
		defer st.cleanup()

		require.True(t, st.hasProfile)
		require.NotEmpty(t, st.preparedProfileDir)
		require.True(t, st.skippedSessions)

		require.FileExists(t, filepath.Join(st.preparedProfileDir, "Local State"))
		require.FileExists(t, filepath.Join(st.preparedProfileDir, "Default", "Preferences"))
		_, err = os.Stat(filepath.Join(st.preparedProfileDir, "Default", "Sessions"))
		require.True(t, os.IsNotExist(err))
	})

	t.Run("handles late strip_components arriving after profile_archive", func(t *testing.T) {
		archive := makeArchive(t, filepath.Join("a", "b"))
		buf := bytes.NewBuffer(nil)
		w := multipart.NewWriter(buf)
		part, err := w.CreateFormFile("profile_archive", "profile.tar.zst")
		require.NoError(t, err)
		_, err = part.Write(archive)
		require.NoError(t, err)
		require.NoError(t, w.WriteField("strip_components", "2"))
		require.NoError(t, w.Close())

		st := &chromiumConfigureState{}
		require.NoError(t, chromiumCfgParseMultipart(multipart.NewReader(buf, w.Boundary()), st))
		defer st.cleanup()

		require.Equal(t, 2, st.stripComponents)
		require.Equal(t, 2, st.extractedStripComponents)
		require.False(t, st.skippedSessions, "post-promotion session strip must still run when start_url is set")
		require.FileExists(t, filepath.Join(st.preparedProfileDir, "Local State"))
		require.FileExists(t, filepath.Join(st.preparedProfileDir, "Default", "Preferences"))
	})

	t.Run("corrupt profile_archive returns profile step error and cleans staging dir", func(t *testing.T) {
		buf := bytes.NewBuffer(nil)
		w := multipart.NewWriter(buf)
		part, err := w.CreateFormFile("profile_archive", "bad.tar.zst")
		require.NoError(t, err)
		_, err = part.Write([]byte("not a valid zstd stream"))
		require.NoError(t, err)
		require.NoError(t, w.Close())

		st := &chromiumConfigureState{}
		err = chromiumCfgParseMultipart(multipart.NewReader(buf, w.Boundary()), st)
		defer st.cleanup()
		require.Error(t, err)
		var parseErr chromiumCfgParseError
		require.ErrorAs(t, err, &parseErr)
		require.True(t, parseErr.internal)
		require.Equal(t, chromiumConfigureStepProfile, parseErr.step)
		require.Empty(t, st.preparedProfileDir)
	})
}

func TestProfileStripOrder(t *testing.T) {
	old := userDataProfileDir
	userDataProfileDir = filepath.Join(t.TempDir(), "user-data")
	t.Cleanup(func() { userDataProfileDir = old })

	var archive bytes.Buffer
	zw, err := zstd.NewWriter(&archive)
	require.NoError(t, err)
	tw := tar.NewWriter(zw)
	for _, name := range []string{"./wrapper/Local State", "./wrapper/Default/Preferences"} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: 2}))
		_, err = tw.Write([]byte(`{}`))
		require.NoError(t, err)
	}
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "./wrapper/Default/readonly", Typeflag: tar.TypeDir, Mode: 0o500}))
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "./wrapper/Default/readonly/keep.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 4}))
	_, err = tw.Write([]byte("kept"))
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "./wrapper/Default/link", Typeflag: tar.TypeSymlink, Linkname: "Preferences", Mode: 0o777}))
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())

	for _, order := range []string{"before", "after"} {
		t.Run(order, func(t *testing.T) {
			var body bytes.Buffer
			w := multipart.NewWriter(&body)
			if order == "before" {
				require.NoError(t, w.WriteField("strip_components", "2"))
			}
			part, err := w.CreateFormFile("profile_archive", "profile.tar.zst")
			require.NoError(t, err)
			_, err = part.Write(archive.Bytes())
			require.NoError(t, err)
			if order == "after" {
				require.NoError(t, w.WriteField("strip_components", "2"))
			}
			require.NoError(t, w.Close())

			st := &chromiumConfigureState{}
			defer func() {
				if st.preparedProfileDir != "" {
					_ = os.Chmod(filepath.Join(st.preparedProfileDir, "Default", "readonly"), 0o700)
				}
				st.cleanup()
			}()
			require.NoError(t, chromiumCfgParseMultipart(multipart.NewReader(&body, w.Boundary()), st))
			require.FileExists(t, filepath.Join(st.preparedProfileDir, "Local State"))
			require.FileExists(t, filepath.Join(st.preparedProfileDir, "Default", "Preferences"))
			require.NoFileExists(t, filepath.Join(st.preparedProfileDir, "Preferences"))

			got, err := os.ReadFile(filepath.Join(st.preparedProfileDir, "Default", "readonly", "keep.txt"))
			require.NoError(t, err)
			require.Equal(t, "kept", string(got))
			roInfo, err := os.Lstat(filepath.Join(st.preparedProfileDir, "Default", "readonly"))
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o500), roInfo.Mode().Perm())

			target, err := os.Readlink(filepath.Join(st.preparedProfileDir, "Default", "link"))
			require.NoError(t, err)
			require.Equal(t, "Preferences", target)
		})
	}
}

func TestProfileStripOrderHardLinks(t *testing.T) {
	old := userDataProfileDir
	userDataProfileDir = filepath.Join(t.TempDir(), "user-data")
	t.Cleanup(func() { userDataProfileDir = old })

	var archive bytes.Buffer
	zw, err := zstd.NewWriter(&archive)
	require.NoError(t, err)
	tw := tar.NewWriter(zw)

	writeReg := func(name, body string) {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body)),
		}))
		_, err := tw.Write([]byte(body))
		require.NoError(t, err)
	}

	// 1. Plain hard link (shared inode preserved).
	writeReg("./wrapper/plain-a", "shared")
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "./wrapper/plain-b", Typeflag: tar.TypeLink, Linkname: "./wrapper/plain-a",
	}))

	// 2. Hard link whose original target is later replaced by a symlink.
	writeReg("./wrapper/sym-a", "v1-sym")
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "./wrapper/sym-b", Typeflag: tar.TypeLink, Linkname: "./wrapper/sym-a",
	}))
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "./wrapper/sym-a", Typeflag: tar.TypeSymlink, Linkname: "plain-a", Mode: 0o777,
	}))

	// 3. Hard link whose original target is later replaced by another hard link.
	writeReg("./wrapper/relink-a", "v1-relink")
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "./wrapper/relink-b", Typeflag: tar.TypeLink, Linkname: "./wrapper/relink-a",
	}))
	writeReg("./wrapper/relink-c", "v3-relink")
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "./wrapper/relink-a", Typeflag: tar.TypeLink, Linkname: "./wrapper/relink-c",
	}))

	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())

	for _, order := range []string{"before", "after"} {
		t.Run(order, func(t *testing.T) {
			var body bytes.Buffer
			w := multipart.NewWriter(&body)
			if order == "before" {
				require.NoError(t, w.WriteField("strip_components", "2"))
			}
			part, err := w.CreateFormFile("profile_archive", "profile.tar.zst")
			require.NoError(t, err)
			_, err = part.Write(archive.Bytes())
			require.NoError(t, err)
			if order == "after" {
				require.NoError(t, w.WriteField("strip_components", "2"))
			}
			require.NoError(t, w.Close())

			st := &chromiumConfigureState{}
			defer st.cleanup()
			require.NoError(t, chromiumCfgParseMultipart(multipart.NewReader(&body, w.Boundary()), st))

			// 1. plain-a and plain-b share the same underlying file.
			plainAInfo, err := os.Stat(filepath.Join(st.preparedProfileDir, "plain-a"))
			require.NoError(t, err)
			plainBInfo, err := os.Stat(filepath.Join(st.preparedProfileDir, "plain-b"))
			require.NoError(t, err)
			require.True(t, os.SameFile(plainAInfo, plainBInfo))

			// 2. sym-b keeps "v1-sym" even though sym-a became a symlink.
			gotSymB, err := os.ReadFile(filepath.Join(st.preparedProfileDir, "sym-b"))
			require.NoError(t, err)
			require.Equal(t, "v1-sym", string(gotSymB))
			symATarget, err := os.Readlink(filepath.Join(st.preparedProfileDir, "sym-a"))
			require.NoError(t, err)
			require.Equal(t, "plain-a", symATarget)

			// 3. relink-b keeps "v1-relink", while relink-a and relink-c share "v3-relink".
			gotRelinkB, err := os.ReadFile(filepath.Join(st.preparedProfileDir, "relink-b"))
			require.NoError(t, err)
			require.Equal(t, "v1-relink", string(gotRelinkB))
			gotRelinkA, err := os.ReadFile(filepath.Join(st.preparedProfileDir, "relink-a"))
			require.NoError(t, err)
			require.Equal(t, "v3-relink", string(gotRelinkA))
			relinkAInfo, err := os.Stat(filepath.Join(st.preparedProfileDir, "relink-a"))
			require.NoError(t, err)
			relinkCInfo, err := os.Stat(filepath.Join(st.preparedProfileDir, "relink-c"))
			require.NoError(t, err)
			require.True(t, os.SameFile(relinkAInfo, relinkCInfo))
		})
	}
}

func TestChromiumInstallPreparedProfile_ReturnsBackupDir(t *testing.T) {
	parent := t.TempDir()
	prevUserData := userDataProfileDir
	userDataProfileDir = filepath.Join(parent, "user-data")
	t.Cleanup(func() { userDataProfileDir = prevUserData })

	require.NoError(t, os.MkdirAll(userDataProfileDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(userDataProfileDir, "old.txt"), []byte("old"), 0o644))

	prepared := filepath.Join(parent, ".user-data-new-test")
	require.NoError(t, os.MkdirAll(prepared, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(prepared, "new.txt"), []byte("new"), 0o644))

	backupDir, err := chromiumInstallPreparedProfile(prepared)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(userDataProfileDir, "new.txt"))
	_, err = os.Stat(filepath.Join(userDataProfileDir, "old.txt"))
	require.True(t, os.IsNotExist(err))
	require.Contains(t, filepath.Base(backupDir), ".user-data-old-")
	require.FileExists(t, filepath.Join(backupDir, "old.txt"), "backup removal is deferred until after Chromium boot")
}

func TestChromiumConfigureRestart_DefersBackupRemovalPastChromiumReady(t *testing.T) {
	for _, failPostRestart := range []bool{false, true} {
		name := "success"
		if failPostRestart {
			name = "error_after_restart"
		}
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			prevUserData := userDataProfileDir
			userDataProfileDir = filepath.Join(parent, "user-data")
			t.Cleanup(func() { userDataProfileDir = prevUserData })
			require.NoError(t, os.MkdirAll(userDataProfileDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(userDataProfileDir, "old.txt"), []byte("old"), 0o644))

			binDir := t.TempDir()
			script := "#!/bin/sh\ncase \"$*\" in *status*) echo \"chromium STOPPED\" ;; esac\nexit 0\n"
			require.NoError(t, os.WriteFile(filepath.Join(binDir, "supervisorctl"), []byte(script), 0o755))
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			var versionProbed atomic.Bool
			mux := http.NewServeMux()
			mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/new"}`, r.Host)
			})
			mux.HandleFunc("/devtools/browser/new", func(w http.ResponseWriter, r *http.Request) {
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer c.CloseNow()
				var req struct {
					ID     int
					Method string
				}
				if wsjson.Read(r.Context(), c, &req) != nil {
					return
				}
				if req.Method == "Browser.getVersion" {
					versionProbed.Store(true)
					_ = wsjson.Write(r.Context(), c, map[string]any{"id": req.ID, "result": map[string]string{"product": "Chrome/test"}})
				}
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()

			base := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/browser/"
			svc := newPromotionService(t, base+"old")

			src := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(src, "Local State"), []byte(`{"restored":true}`), 0o600))
			archive, err := zstdutil.TarZstdDirToBytes(src, zstdutil.LevelFastest)
			require.NoError(t, err)

			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			part, err := mw.CreateFormFile("profile_archive", "profile.tar.zst")
			require.NoError(t, err)
			_, err = part.Write(archive)
			require.NoError(t, err)
			require.NoError(t, mw.Close())

			st := &chromiumConfigureState{}
			defer st.cleanup()
			require.NoError(t, chromiumCfgParseMultipart(multipart.NewReader(&body, mw.Boundary()), st))
			require.True(t, st.hasProfile)
			require.NotEmpty(t, st.preparedProfileDir)

			var removedMu sync.Mutex
			var removedDir string
			var removedAfterReady bool
			prevRemove := removeBackupProfileDir
			removeBackupProfileDir = func(dir string) error {
				removedMu.Lock()
				removedDir = dir
				removedAfterReady = versionProbed.Load()
				removedMu.Unlock()
				return os.RemoveAll(dir)
			}
			t.Cleanup(func() { removeBackupProfileDir = prevRemove })

			var postCheck chromiumConfigurePostRestartCheck
			if failPostRestart {
				postCheck = func() oapi.ChromiumConfigureResponseObject {
					removedMu.Lock()
					got := removedDir
					removedMu.Unlock()
					require.Empty(t, got)
					return cfg500ConfigureStep(chromiumConfigureStepExtensions, "forced post-restart error")
				}
			}

			svc.chromiumConfigMu.Lock()
			resp := svc.chromiumConfigureRestart(context.Background(), st, startURLParsed{}, nil, postCheck)
			svc.chromiumConfigMu.Unlock()
			svc.waitProfileCleanups(context.Background())

			if failPostRestart {
				require.NotNil(t, resp)
			} else {
				require.Nil(t, resp)
			}
			require.Empty(t, st.preparedProfileDir, "preparedProfileDir must be cleared after swap")
			installedState, err := os.ReadFile(filepath.Join(userDataProfileDir, "Local State"))
			require.NoError(t, err)
			require.Equal(t, `{"restored":true}`, string(installedState))
			require.NotEmpty(t, removedDir, "backup directory must be cleaned up on both success and error paths")
			require.True(t, removedAfterReady, "backup removal must happen only after Chromium is ready")
			_, err = os.Stat(removedDir)
			require.True(t, os.IsNotExist(err))
		})
	}
}

func TestChromiumConfigure_SerializesProfileStagingAndRejectsBadStartURLBeforeStaging(t *testing.T) {
	parent := t.TempDir()
	prevUserData := userDataProfileDir
	userDataProfileDir = filepath.Join(parent, "user-data")
	t.Cleanup(func() { userDataProfileDir = prevUserData })

	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "Local State"), []byte(`{"ok":true}`), 0o644))
	archive, err := zstdutil.TarZstdDirToBytes(src, zstdutil.LevelFastest)
	require.NoError(t, err)

	makeBody := func(t *testing.T, startURL string) *multipart.Reader {
		t.Helper()
		buf := bytes.NewBuffer(nil)
		w := multipart.NewWriter(buf)
		if startURL != "" {
			require.NoError(t, w.WriteField("start_url", startURL))
		}
		part, err := w.CreateFormFile("profile_archive", "profile.tar.zst")
		require.NoError(t, err)
		_, err = part.Write(archive)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		return multipart.NewReader(buf, w.Boundary())
	}

	t.Run("blocks on staging semaphore and aborts immediately when waiter context is canceled", func(t *testing.T) {
		svc := &ApiService{}
		releaseHolder, err := svc.acquireProfileStage(context.Background())
		require.NoError(t, err)
		defer releaseHolder()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan oapi.ChromiumConfigureResponseObject, 1)
		go func() {
			resp, callErr := svc.ChromiumConfigure(ctx, oapi.ChromiumConfigureRequestObject{
				Body: makeBody(t, ""),
			})
			require.NoError(t, callErr)
			done <- resp
		}()

		select {
		case resp := <-done:
			t.Fatalf("ChromiumConfigure returned while staging slot was held: %#v", resp)
		case <-time.After(30 * time.Millisecond):
		}

		// Canceling the waiter's context must unblock it even while the holder
		// still owns the staging slot.
		cancel()

		select {
		case resp := <-done:
			failResp, ok := resp.(oapi.ChromiumConfigure500JSONResponse)
			require.True(t, ok, "expected 500 profile error for canceled waiter, got %T", resp)
			require.NotNil(t, failResp.Step)
			require.Equal(t, oapi.ChromiumConfigureErrorStep(chromiumConfigureStepProfile), *failResp.Step)
		case <-time.After(time.Second):
			t.Fatal("canceled waiter remained blocked while staging slot was held")
		}

		entries, err := os.ReadDir(parent)
		require.NoError(t, err)
		require.Empty(t, entries, "canceled waiter must not leave staging directories behind")
	})

	t.Run("oversized start_url before profile_archive returns 400 before extracting", func(t *testing.T) {
		svc := &ApiService{}
		resp, err := svc.ChromiumConfigure(context.Background(), oapi.ChromiumConfigureRequestObject{
			Body: makeBody(t, strings.Repeat("a", maxStartURLLen+1)),
		})
		require.NoError(t, err)
		badResp, ok := resp.(oapi.ChromiumConfigure400JSONResponse)
		require.True(t, ok, "expected 400 response, got %T", resp)
		require.Contains(t, badResp.Message, "start_url exceeds max length")

		entries, err := os.ReadDir(parent)
		require.NoError(t, err)
		require.Empty(t, entries, "oversized start_url must fail before creating staging directories")
	})
}

func TestReapOrphanedProfileDirs_AndWaitProfileCleanups(t *testing.T) {
	parent := t.TempDir()
	prevUserData := userDataProfileDir
	userDataProfileDir = filepath.Join(parent, "user-data")
	t.Cleanup(func() { userDataProfileDir = prevUserData })

	liveDir := userDataProfileDir
	oldOrphan := filepath.Join(parent, ".user-data-old-12345")
	newOrphan := filepath.Join(parent, ".user-data-new-67890")
	for _, d := range []string{liveDir, oldOrphan, newOrphan} {
		require.NoError(t, os.MkdirAll(d, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(d, "file"), []byte("x"), 0o644))
	}

	svc := &ApiService{}
	svc.reapOrphanedProfileDirs()
	svc.waitProfileCleanups(context.Background())

	require.DirExists(t, liveDir)
	_, err := os.Stat(oldOrphan)
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(newOrphan)
	require.True(t, os.IsNotExist(err))

	// Verify waitProfileCleanups blocks for in-flight scheduleBackupProfileRemoval.
	started := make(chan struct{})
	release := make(chan struct{})
	prevRemove := removeBackupProfileDir
	removeBackupProfileDir = func(dir string) error {
		close(started)
		<-release
		return os.RemoveAll(dir)
	}
	t.Cleanup(func() { removeBackupProfileDir = prevRemove })

	pendingDir := filepath.Join(parent, ".user-data-old-pending")
	require.NoError(t, os.MkdirAll(pendingDir, 0o755))
	svc.scheduleBackupProfileRemoval(context.Background(), pendingDir)
	<-started

	waitDone := make(chan struct{})
	go func() {
		svc.waitProfileCleanups(context.Background())
		close(waitDone)
	}()

	select {
	case <-waitDone:
		t.Fatal("waitProfileCleanups returned before in-flight removal finished")
	case <-time.After(30 * time.Millisecond):
	}

	close(release)
	<-waitDone
	_, err = os.Stat(pendingDir)
	require.True(t, os.IsNotExist(err))

	// When userDataProfileDir is missing (crash between swap renames), the
	// newest .user-data-old-* backup is restored to userDataProfileDir while
	// older backups and .user-data-new-* staging dirs are reaped.
	require.NoError(t, os.RemoveAll(liveDir))
	olderBackup := filepath.Join(parent, ".user-data-old-100")
	newestBackup := filepath.Join(parent, ".user-data-old-200")
	staleNew := filepath.Join(parent, ".user-data-new-incomplete")
	for _, d := range []string{olderBackup, newestBackup, staleNew} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(olderBackup, "version"), []byte("old"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(newestBackup, "version"), []byte("newest"), 0o644))
	removeBackupProfileDir = os.RemoveAll

	svc2 := &ApiService{}
	svc2.reapOrphanedProfileDirs()
	svc2.waitProfileCleanups(context.Background())

	restored, err := os.ReadFile(filepath.Join(liveDir, "version"))
	require.NoError(t, err, "newest .user-data-old-* backup must be restored to userDataProfileDir")
	require.Equal(t, "newest", string(restored))
	_, err = os.Stat(newestBackup)
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(olderBackup)
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(staleNew)
	require.True(t, os.IsNotExist(err))

	// Concurrent closeProfileCleanups + scheduleBackupProfileRemoval must not
	// race or panic on WaitGroup reuse, and post-close removals still run.
	svc3 := &ApiService{}
	var wg sync.WaitGroup
	dirs := make([]string, 16)
	for i := range dirs {
		d := filepath.Join(parent, fmt.Sprintf(".user-data-old-race-%d", i))
		require.NoError(t, os.MkdirAll(d, 0o755))
		dirs[i] = d
	}
	wg.Add(len(dirs) + 1)
	go func() {
		defer wg.Done()
		svc3.closeProfileCleanups(context.Background())
	}()
	for _, d := range dirs {
		go func(dir string) {
			defer wg.Done()
			svc3.scheduleBackupProfileRemoval(context.Background(), dir)
		}(d)
	}
	wg.Wait()
	svc3.waitProfileCleanups(context.Background())

	for _, d := range dirs {
		_, err = os.Stat(d)
		require.True(t, os.IsNotExist(err), "dir %s should be removed", d)
	}

	postCloseDir := filepath.Join(parent, ".user-data-old-post-close")
	require.NoError(t, os.MkdirAll(postCloseDir, 0o755))
	svc3.scheduleBackupProfileRemoval(context.Background(), postCloseDir)
	_, err = os.Stat(postCloseDir)
	require.True(t, os.IsNotExist(err), "post-close removal must execute synchronously before returning")

	// Simulate wrapper startup ordering after a crash between fallback renames:
	// wrapper restores the missing user-data before prepareUserDirs / Chromium
	// run, and then api.New's reapOrphanedProfileDirs cleans up the remaining
	// staging/older backup directories without losing the restored profile.
	startupParent := t.TempDir()
	startupLive := filepath.Join(startupParent, "user-data")
	userDataProfileDir = startupLive
	crashBackup := filepath.Join(startupParent, ".user-data-old-123456789")
	crashStaging := filepath.Join(startupParent, ".user-data-new-123456789")
	require.NoError(t, os.MkdirAll(crashBackup, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(crashBackup, "Local State"), []byte("previous"), 0o644))
	require.NoError(t, os.MkdirAll(crashStaging, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(crashStaging, "Local State"), []byte("incoming"), 0o644))

	restoredFrom, err := profilerecover.RestoreMissingProfile(startupLive)
	require.NoError(t, err)
	require.Equal(t, crashBackup, restoredFrom)
	// prepareUserDirs runs MkdirAll after restore; Chromium starts against the restored dir.
	require.NoError(t, os.MkdirAll(startupLive, 0o755))

	svc4 := &ApiService{}
	svc4.reapOrphanedProfileDirs()
	svc4.waitProfileCleanups(context.Background())

	gotState, err := os.ReadFile(filepath.Join(startupLive, "Local State"))
	require.NoError(t, err)
	require.Equal(t, "previous", string(gotState))
	_, err = os.Stat(crashStaging)
	require.True(t, os.IsNotExist(err))
}

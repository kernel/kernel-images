package api

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kernel/kernel-images/server/lib/cdpclient"
	"github.com/kernel/kernel-images/server/lib/extensionfetch"
	"github.com/kernel/kernel-images/server/lib/logger"
	"github.com/kernel/kernel-images/server/lib/nekoclient"
	oapi "github.com/kernel/kernel-images/server/lib/oapi"
	"github.com/kernel/kernel-images/server/lib/policy"
	"github.com/kernel/kernel-images/server/lib/profilerecover"
	"github.com/kernel/kernel-images/server/lib/zstdutil"
)

// userDataProfileDir is the browser profile directory. It is a variable so
// tests can point it elsewhere.
var userDataProfileDir = profilerecover.DefaultUserDataDir

const chromiumProfileOwner = "kernel:kernel"
const maxStartURLLen = 2048
const startURLDispatchTimeout = 3 * time.Second

// maxExtensionRefBytes bounds one extensions.ref part. Its grant carries a
// presigned URL, which with temporary credentials runs to a few KiB.
const maxExtensionRefBytes = 16 << 10

type chromiumConfigureState struct {
	displayJSON        *string
	chromiumFlagsJSON  *string
	chromePoliciesJSON *string

	stripComponents int

	preparedProfileDir       string // pre-staged extracted profile dir (owned by st until installed)
	stagedEntries            []zstdutil.ExtractedEntry
	extractedStripComponents int
	skippedSessions          bool
	hasProfile               bool

	startURLRaw *string

	extItems []extensionZipItem // zipTemp paths; merged with chromiumCfgParseExtensions
	extRefs  []extensionfetch.Ref

	allTemps []string
}

func (st *chromiumConfigureState) cleanup() {
	for _, p := range st.allTemps {
		_ = os.Remove(p)
	}
	if st.preparedProfileDir != "" {
		_ = os.RemoveAll(st.preparedProfileDir)
		st.preparedProfileDir = ""
	}
}

// ChromiumConfigure batched Chromium/session configuration plus optional navigation.
func (s *ApiService) ChromiumConfigure(ctx context.Context, request oapi.ChromiumConfigureRequestObject) (oapi.ChromiumConfigureResponseObject, error) {
	start := time.Now()

	extensionLoadStrategy, strategyErr := chromiumConfigureExtensionLoadStrategy(request.Params)
	if strategyErr != "" {
		return cfg400(strategyErr), nil
	}

	if request.Body == nil {
		return cfg400("request body required"), nil
	}

	var releaseProfileStage func()
	defer func() {
		if releaseProfileStage != nil {
			releaseProfileStage()
		}
	}()

	st := &chromiumConfigureState{}
	defer st.cleanup()

	acquireProfileStage := func() error {
		release, err := s.acquireProfileStage(ctx)
		if err != nil {
			return cfgParseStepInternal(chromiumConfigureStepProfile, err.Error())
		}
		releaseProfileStage = release
		return nil
	}

	if parseErr := chromiumCfgParseMultipartWithHook(request.Body, st, acquireProfileStage); parseErr != nil {
		var cfgErr chromiumCfgParseError
		if errors.As(parseErr, &cfgErr) && cfgErr.internal {
			if cfgErr.step != "" {
				return cfg500ConfigureStep(cfgErr.step, parseErr.Error()), nil
			}
			return cfg500Configure(parseErr.Error()), nil
		}
		return cfg400(parseErr.Error()), nil
	}

	if err := s.fetchExtensionRefs(ctx, st); err != nil {
		return cfg500ConfigureStep(chromiumConfigureStepExtensionFetch, err.Error()), nil
	}

	spec, msgs := chromiumStartURLSpec(st.startURLRaw)
	if msgs != "" {
		return cfg400(msgs), nil
	}

	if cfgActionables(st)+cfgHasStartURLSpec(spec) == 0 {
		return cfg400("no configuration fields provided"), nil
	}

	mode := chromiumConfigureModeFor(st, extensionLoadStrategy)
	var preparedExtensions *preparedExtensionBatch
	if mode == chromiumConfigureModePreferCDPExtensions {
		var reqMsg string
		var err error
		preparedExtensions, reqMsg, err = s.prepareExtensionZipItems(ctx, st.extItems)
		if preparedExtensions != nil {
			defer preparedExtensions.cleanup()
		}
		if reqMsg != "" {
			return cfg400(fmt.Sprintf("%s: %s", chromiumConfigureStepExtensions, reqMsg)), nil
		}
		if err != nil {
			return cfg500ConfigureStep(chromiumConfigureStepExtensions, err.Error()), nil
		}
	}

	s.chromiumConfigMu.Lock()
	defer s.chromiumConfigMu.Unlock()

	var configureResp oapi.ChromiumConfigureResponseObject
	switch mode {
	case chromiumConfigureModeLive:
		configureResp = s.chromiumConfigureLive(ctx, st, spec)
	case chromiumConfigureModeRestart:
		configureResp = s.chromiumConfigureRestart(ctx, st, spec, func() (string, error) {
			return s.installExtensionZipItems(ctx, st.extItems)
		}, nil)
	case chromiumConfigureModePreferCDPExtensions:
		configureResp = s.chromiumConfigurePreferCDPExtensions(ctx, st, spec, preparedExtensions)
	default:
		return cfg500Configure("unhandled configure mode"), nil
	}
	if configureResp != nil {
		return configureResp, nil
	}

	logger.FromContext(ctx).Info("chromium configure finished", "elapsed", time.Since(start).String())
	return oapi.ChromiumConfigure200JSONResponse{Ok: true}, nil
}

type chromiumConfigureMode uint8

const (
	chromiumConfigureModeLive chromiumConfigureMode = iota
	chromiumConfigureModeRestart
	chromiumConfigureModePreferCDPExtensions
)

func chromiumConfigureExtensionLoadStrategy(params oapi.ChromiumConfigureParams) (oapi.ChromiumConfigureParamsExtensionLoadStrategy, string) {
	if params.ExtensionLoadStrategy == nil {
		return oapi.Restart, ""
	}
	if !params.ExtensionLoadStrategy.Valid() {
		return "", "extension_load_strategy must be restart or prefer_cdp"
	}
	return *params.ExtensionLoadStrategy, ""
}

func chromiumConfigureModeFor(st *chromiumConfigureState, strategy oapi.ChromiumConfigureParamsExtensionLoadStrategy) chromiumConfigureMode {
	if st.hasProfile ||
		policiesContentNonEmpty(st.chromePoliciesJSON) ||
		flagsContentNonEmpty(st.chromiumFlagsJSON) {
		return chromiumConfigureModeRestart
	}
	if len(st.extItems) > 0 {
		if strategy == oapi.PreferCdp {
			return chromiumConfigureModePreferCDPExtensions
		}
		return chromiumConfigureModeRestart
	}
	return chromiumConfigureModeLive
}

func (s *ApiService) chromiumConfigureLive(ctx context.Context, st *chromiumConfigureState, spec startURLParsed) oapi.ChromiumConfigureResponseObject {
	if st.displayJSON != nil && strings.TrimSpace(*st.displayJSON) != "" {
		displayPlan, displayResp := chromiumPrepareDisplay(ctx, s, st.displayJSON)
		if displayResp != nil {
			return displayResp
		}
		if displayPlan != nil {
			if resp := chromiumRunPatchDisplay(ctx, s, displayPlan.body); resp != nil {
				return resp
			}
		} else if err := s.restoreHeadlessViewport(ctx); err != nil {
			return cfg500ConfigureStep(chromiumConfigureStepDisplay, fmt.Sprintf("failed to restore viewport: %s", err))
		}
	}

	chromiumConfigureNavigate(ctx, s, spec)
	return nil
}

func chromiumConfigureNavigate(ctx context.Context, s *ApiService, spec startURLParsed) {
	if !spec.needsNav {
		return
	}
	if err := chromiumDoNavigate(ctx, s, spec); err != nil {
		logger.FromContext(ctx).Warn("start_url dispatch failed", "error", err)
	}
}

func (s *ApiService) chromiumConfigurePreferCDPExtensions(ctx context.Context, st *chromiumConfigureState, spec startURLParsed, prepared *preparedExtensionBatch) oapi.ChromiumConfigureResponseObject {
	commitExtensions := func() (string, error) {
		_, reqMsg, err := s.commitPreparedExtensions(ctx, prepared)
		return reqMsg, err
	}
	if prepared.requiresRestart {
		return s.chromiumConfigureRestart(ctx, st, spec, commitExtensions, func() oapi.ChromiumConfigureResponseObject {
			if err := s.verifyUnpackedExtensions(ctx, prepared.extensions); err != nil {
				return cfg500ConfigureStep(chromiumConfigureStepExtensions, err.Error())
			}
			return nil
		})
	}

	// Configure keeps the default restart path's non-transactional install semantics.
	// Rolling back after fallback verification would require a second restart.
	reqMsg, err := commitExtensions()
	if reqMsg != "" {
		return cfg400(fmt.Sprintf("%s: %s", chromiumConfigureStepExtensions, reqMsg))
	}
	if err != nil {
		return cfg500ConfigureStep(chromiumConfigureStepExtensions, err.Error())
	}

	loadErr := s.loadUnpackedExtensions(ctx, prepared.extensions)
	if loadErr == nil {
		return s.chromiumConfigureLive(ctx, st, spec)
	}
	logger.FromContext(ctx).Warn("CDP extension load failed during configure, restarting Chromium", "error", loadErr)

	// Extensions are already persisted. The fallback re-launches Chromium with
	// the merged flags and still applies any pending display change.
	return s.chromiumConfigureRestart(ctx, st, spec, nil, func() oapi.ChromiumConfigureResponseObject {
		if err := s.verifyUnpackedExtensions(ctx, prepared.extensions); err != nil {
			return cfg500ConfigureStep(chromiumConfigureStepExtensions, errors.Join(loadErr, err).Error())
		}
		return nil
	})
}

type chromiumConfigureExtensionInstaller func() (string, error)
type chromiumConfigurePostRestartCheck func() oapi.ChromiumConfigureResponseObject

func (s *ApiService) chromiumConfigureRestart(ctx context.Context, st *chromiumConfigureState, spec startURLParsed, installExtensions chromiumConfigureExtensionInstaller, postRestartCheck chromiumConfigurePostRestartCheck) (resp oapi.ChromiumConfigureResponseObject) {
	s.pauseLocationForChromiumRestart()
	defer s.resumeLocationAfterChromiumRestart()

	var stoppedRecordings []stoppedRecordingInfo
	chromiumStopped := false
	var backupProfileDir string
	restartAfterStop := func() error {
		if !chromiumStopped {
			return nil
		}
		err := s.startChromiumAndWait(ctx, "batched chromium configure")
		if err != nil && !errors.Is(err, errBrowserLocationNotRestored) {
			return err
		}
		// Running without its location is still running: recovery must not
		// start it again, and the request fails before navigating.
		chromiumStopped = false
		s.resumeLocationAfterChromiumRestart()
		return err
	}
	defer func() {
		// Error paths restart recordings before Chromium recovery. chromiumStopped
		// also covers a panic before the explicit restart below.
		if (resp != nil || chromiumStopped) && len(stoppedRecordings) > 0 {
			go s.startNewRecordingSegments(context.WithoutCancel(ctx), stoppedRecordings)
			stoppedRecordings = nil
		}
		if restartErr := restartAfterStop(); restartErr != nil {
			if resp != nil {
				logger.FromContext(ctx).Error("failed to restart chromium after configure error", "error", restartErr)
			} else {
				resp = cfg500ConfigureStep(chromiumConfigureStepStart, restartErr.Error())
			}
		}
		// Remove the displaced profile backup only after Chromium is up (or
		// recovery finished) so recursive unlink I/O does not contend with
		// Chromium's cold-start reads on fuse-overlayfs.
		if backupProfileDir != "" {
			s.scheduleBackupProfileRemoval(ctx, backupProfileDir)
			backupProfileDir = ""
		}
	}()

	logger.FromContext(ctx).Info("chromium configure (stop/start path)")
	if err := s.stopChromium(ctx); err != nil {
		return cfg500ConfigureStep(chromiumConfigureStepStop, err.Error())
	}
	chromiumStopped = true

	policyOverrides, err := chromiumValidatePolicies(st.chromePoliciesJSON)
	if err != nil {
		return cfgResponseFromStepError(chromiumConfigureStepPolicies, err)
	}
	if err := chromiumApplyPolicies(ctx, s, policyOverrides); err != nil {
		return cfgResponseFromStepError(chromiumConfigureStepPolicies, err)
	}

	if installExtensions != nil {
		extensionReqMsg, extensionErr := installExtensions()
		if extensionReqMsg != "" {
			return cfg400(fmt.Sprintf("%s: %s", chromiumConfigureStepExtensions, extensionReqMsg))
		}
		if extensionErr != nil {
			return cfg500ConfigureStep(chromiumConfigureStepExtensions, extensionErr.Error())
		}
	}

	if st.displayJSON != nil && strings.TrimSpace(*st.displayJSON) != "" {
		displayPlan, displayResp := chromiumPrepareDisplay(ctx, s, st.displayJSON)
		if displayResp != nil {
			return displayResp
		}
		if displayPlan != nil {
			stopped, stopErr := s.stopActiveRecordings(ctx)
			if stopErr != nil {
				return cfg500ConfigureStep(chromiumConfigureStepDisplay, fmt.Sprintf("failed to stop recordings: %v", stopErr))
			}
			stoppedRecordings = stopped
			if rr := chromiumDisplayApplyWhileStopped(ctx, s, displayPlan); rr != nil {
				return rr
			}
		}
	}

	flagsPlan, err := chromiumValidateFlags(st.chromiumFlagsJSON)
	if err != nil {
		return cfgResponseFromStepError(chromiumConfigureStepFlags, err)
	}
	if err := chromiumMergeFlags(ctx, s, flagsPlan); err != nil {
		return cfgResponseFromStepError(chromiumConfigureStepFlags, err)
	}

	if st.hasProfile {
		preparedProfile := st.preparedProfileDir
		if preparedProfile == "" {
			return cfg500ConfigureStep(chromiumConfigureStepProfile, "prepared profile directory missing")
		}
		if spec.needsNav && !st.skippedSessions {
			if err := stripProfileSessionRestore(preparedProfile); err != nil {
				return cfg500ConfigureStep(chromiumConfigureStepProfile, err.Error())
			}
		}
		backupDir, err := chromiumInstallPreparedProfile(preparedProfile)
		if err != nil {
			return cfg500ConfigureStep(chromiumConfigureStepProfile, err.Error())
		}
		backupProfileDir = backupDir
		st.preparedProfileDir = ""
	}

	if err := restartAfterStop(); err != nil {
		return cfg500ConfigureStep(chromiumConfigureStepStart, err.Error())
	}
	if postRestartCheck != nil {
		if resp := postRestartCheck(); resp != nil {
			return resp
		}
	}
	chromiumConfigureNavigate(ctx, s, spec)
	if len(stoppedRecordings) > 0 {
		go s.startNewRecordingSegments(context.WithoutCancel(ctx), stoppedRecordings)
		stoppedRecordings = nil
	}
	return nil
}

type startURLParsed struct {
	needsNav bool
	url      string
}

type chromiumConfigureStep string

const (
	chromiumConfigureStepStop       chromiumConfigureStep = "stop_chromium"
	chromiumConfigureStepStart      chromiumConfigureStep = "start_chromium"
	chromiumConfigureStepPolicies   chromiumConfigureStep = "chrome_policies"
	chromiumConfigureStepExtensions chromiumConfigureStep = "extensions"
	chromiumConfigureStepDisplay    chromiumConfigureStep = "display"
	chromiumConfigureStepFlags      chromiumConfigureStep = "chromium_flags"
	chromiumConfigureStepProfile    chromiumConfigureStep = "profile"
	// chromiumConfigureStepExtensionFetch fails before anything is applied,
	// so the caller can resend the request with the archives uploaded.
	chromiumConfigureStepExtensionFetch chromiumConfigureStep = "extension_fetch"
)

func chromiumStartURLSpec(raw *string) (startURLParsed, string) {
	var out startURLParsed
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return out, ""
	}
	if len(*raw) > maxStartURLLen {
		return out, fmt.Sprintf("start_url exceeds max length of %d bytes", maxStartURLLen)
	}
	out.url = normalizeStartURL(*raw)
	out.needsNav = true
	return out, ""
}

func normalizeStartURL(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return rawURL
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" ||
		strings.Contains(parsed.Scheme, ".") ||
		strings.EqualFold(parsed.Scheme, "localhost") {
		return "https://" + rawURL
	}
	return rawURL
}

func chromiumDoNavigate(ctx context.Context, s *ApiService, spec startURLParsed) error {
	upstream := s.upstreamMgr.Current()
	if upstream == "" {
		return fmt.Errorf("devtools upstream not available")
	}
	navCtx, cancel := context.WithTimeout(ctx, startURLDispatchTimeout)
	defer cancel()
	return cdpclient.DispatchStartURL(navCtx, upstream, spec.url)
}

type cfgBadRequestError struct {
	message string
}

func (e cfgBadRequestError) Error() string {
	return e.message
}

func cfgBadRequest(msg string) error {
	return cfgBadRequestError{message: msg}
}

type chromiumCfgParseError struct {
	message  string
	internal bool
	step     chromiumConfigureStep
}

func (e chromiumCfgParseError) Error() string {
	return e.message
}

func cfgParseBadRequest(msg string) error {
	return chromiumCfgParseError{message: msg}
}

func cfgParseInternal(msg string) error {
	return chromiumCfgParseError{message: msg, internal: true}
}

func cfgParseStepInternal(step chromiumConfigureStep, msg string) error {
	return chromiumCfgParseError{message: msg, internal: true, step: step}
}

func cfgResponseFromStepError(step chromiumConfigureStep, err error) oapi.ChromiumConfigureResponseObject {
	var bad cfgBadRequestError
	if errors.As(err, &bad) {
		return cfg400(fmt.Sprintf("%s: %s", step, bad.message))
	}
	return cfg500ConfigureStep(step, err.Error())
}

type chromiumFlagsPlan struct {
	flags []string
}

type chromiumDisplayPlan struct {
	body        *oapi.PatchDisplayJSONRequestBody
	width       int
	height      int
	refreshRate int
}

func policiesContentNonEmpty(s *string) bool {
	if !policiesNonEmpty(s) {
		return false
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(*s)), &m); err != nil {
		return true
	}
	return len(m) > 0
}

func flagsContentNonEmpty(s *string) bool {
	if !flagsNonEmpty(s) {
		return false
	}
	var raw struct {
		Flags []string `json:"flags"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(*s)), &raw); err != nil {
		return true
	}
	return len(raw.Flags) > 0
}

func policiesNonEmpty(s *string) bool {
	return s != nil && strings.TrimSpace(*s) != ""
}

func flagsNonEmpty(s *string) bool {
	return s != nil && strings.TrimSpace(*s) != ""
}

func cfg400(msg string) oapi.ChromiumConfigure400JSONResponse {
	return oapi.ChromiumConfigure400JSONResponse{
		BadRequestErrorJSONResponse: oapi.BadRequestErrorJSONResponse{Message: msg},
	}
}

func cfg500Configure(msg string) oapi.ChromiumConfigure500JSONResponse {
	return oapi.ChromiumConfigure500JSONResponse(oapi.ChromiumConfigureError{
		Phase:   oapi.ConfigurePhase,
		Message: msg,
	})
}

func cfg500ConfigureStep(step chromiumConfigureStep, msg string) oapi.ChromiumConfigure500JSONResponse {
	stepValue := oapi.ChromiumConfigureErrorStep(step)
	return oapi.ChromiumConfigure500JSONResponse(oapi.ChromiumConfigureError{
		Phase:   oapi.ConfigurePhase,
		Step:    &stepValue,
		Message: msg,
	})
}

func cfgActionables(st *chromiumConfigureState) int {
	n := 0
	if policiesContentNonEmpty(st.chromePoliciesJSON) {
		n++
	}
	if flagsContentNonEmpty(st.chromiumFlagsJSON) {
		n++
	}
	if len(st.extItems) > 0 {
		n++
	}
	if st.hasProfile {
		n++
	}
	if st.displayJSON != nil && strings.TrimSpace(*st.displayJSON) != "" {
		n++
	}
	return n
}

func cfgHasStartURLSpec(spec startURLParsed) int {
	if !spec.needsNav {
		return 0
	}
	return 1
}

func chromiumCfgParseMultipart(body interface{}, st *chromiumConfigureState) error {
	return chromiumCfgParseMultipartWithHook(body, st, nil)
}

func chromiumCfgParseMultipartWithHook(body interface{}, st *chromiumConfigureState, beforeProfileStage func() error) error {
	mr, ok := any(body).(interface {
		NextPart() (*multipart.Part, error)
	})
	if !ok {
		return cfgParseInternal("multipart reader not available")
	}

	type pend struct {
		zipTmp string
		name   string
		gotZip bool
	}
	var cur *pend
	var gotDisplay, gotChromiumFlags, gotChromePolicies, gotStripComponents, gotProfileArchive, gotStartURL bool

	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return cfgParseBadRequest("failed reading multipart")
		}
		switch name := part.FormName(); name {
		case "display":
			if gotDisplay {
				return cfgParseBadRequest("duplicate display field")
			}
			gotDisplay = true
			b, err := io.ReadAll(part)
			if err != nil {
				return cfgParseInternal("read display field")
			}
			v := strings.TrimSpace(string(b))
			st.displayJSON = &v
		case "chromium_flags":
			if gotChromiumFlags {
				return cfgParseBadRequest("duplicate chromium_flags field")
			}
			gotChromiumFlags = true
			b, err := io.ReadAll(part)
			if err != nil {
				return cfgParseInternal("read chromium_flags field")
			}
			v := string(b)
			st.chromiumFlagsJSON = &v
		case "chrome_policies":
			if gotChromePolicies {
				return cfgParseBadRequest("duplicate chrome_policies field")
			}
			gotChromePolicies = true
			b, err := io.ReadAll(part)
			if err != nil {
				return cfgParseInternal("read chrome_policies field")
			}
			v := string(b)
			st.chromePoliciesJSON = &v
		case "strip_components":
			if gotStripComponents {
				return cfgParseBadRequest("duplicate strip_components field")
			}
			gotStripComponents = true
			b, err := io.ReadAll(part)
			if err != nil {
				return cfgParseInternal("read strip_components")
			}
			n, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil || n < 0 {
				return cfgParseBadRequest("strip_components must be a non-negative integer")
			}
			st.stripComponents = n
		case "profile_archive":
			if gotProfileArchive {
				return cfgParseBadRequest("duplicate profile_archive field")
			}
			gotProfileArchive = true
			if beforeProfileStage != nil {
				if err := beforeProfileStage(); err != nil {
					return err
				}
			}
			skipSessions := gotStartURL && st.startURLRaw != nil && strings.TrimSpace(*st.startURLRaw) != ""
			recordEntries := !gotStripComponents
			preparedDir, stagedEntries, err := chromiumStageProfileReader(part, st.stripComponents, skipSessions, recordEntries)
			if err != nil {
				return cfgParseStepInternal(chromiumConfigureStepProfile, err.Error())
			}
			st.preparedProfileDir = preparedDir
			st.stagedEntries = stagedEntries
			st.extractedStripComponents = st.stripComponents
			st.skippedSessions = skipSessions
			st.hasProfile = true
		case "start_url":
			if gotStartURL {
				return cfgParseBadRequest("duplicate start_url field")
			}
			gotStartURL = true
			b, err := io.ReadAll(part)
			if err != nil {
				return cfgParseInternal("read start_url")
			}
			v := string(b)
			if len(v) > maxStartURLLen {
				return cfgParseBadRequest(fmt.Sprintf("start_url exceeds max length of %d bytes", maxStartURLLen))
			}
			st.startURLRaw = &v
		case "extensions.zip_file":
			if cur == nil {
				cur = &pend{}
			}
			if cur.gotZip {
				return cfgParseBadRequest("duplicate extensions.zip_file pair")
			}
			tmp, err := os.CreateTemp("", "bcc-ext-*.zip")
			if err != nil {
				return cfgParseInternal("temp extensions.zip_file")
			}
			st.allTemps = append(st.allTemps, tmp.Name())
			if _, err := io.Copy(tmp, part); err != nil {
				tmp.Close()
				return cfgParseInternal("read extensions.zip_file")
			}
			if err := tmp.Close(); err != nil {
				return cfgParseInternal("close extensions.zip_file")
			}
			cur.zipTmp = tmp.Name()
			cur.gotZip = true
		case "extensions.ref":
			b, err := io.ReadAll(io.LimitReader(part, maxExtensionRefBytes+1))
			if err != nil {
				return cfgParseInternal("read extensions.ref")
			}
			var ref extensionfetch.Ref
			if len(b) > maxExtensionRefBytes || json.Unmarshal(b, &ref) != nil {
				return cfgParseBadRequest("invalid extensions.ref")
			}
			if err := ref.Validate(); err != nil {
				return cfgParseBadRequest(fmt.Sprintf("invalid extensions.ref: %v", err))
			}
			st.extRefs = append(st.extRefs, ref)
		case "extensions.name":
			if cur == nil {
				cur = &pend{}
			}
			b, err := io.ReadAll(part)
			if err != nil {
				return cfgParseInternal("read extensions.name")
			}
			nm := strings.TrimSpace(string(b))
			if nm == "" || !nameRegex.MatchString(nm) {
				return cfgParseBadRequest("invalid extensions.name")
			}
			if cur.name != "" {
				return cfgParseBadRequest("duplicate extensions.name in pair")
			}
			cur.name = nm
		default:
			return cfgParseBadRequest(fmt.Sprintf("unknown form field %q", name))
		}
		if cur != nil && cur.gotZip && cur.name != "" {
			st.extItems = append(st.extItems, extensionZipItem{zipTemp: cur.zipTmp, name: cur.name})
			cur = nil
		}
	}
	if cur != nil && (!cur.gotZip || cur.name == "") {
		return cfgParseBadRequest("each extension pair needs extensions.zip_file plus extensions.name")
	}
	if len(st.extItems)+len(st.extRefs) > maxExtensionUploadCount {
		return cfgParseBadRequest(fmt.Sprintf("too many extensions; maximum is %d", maxExtensionUploadCount))
	}
	if st.preparedProfileDir != "" && st.stripComponents > st.extractedStripComponents {
		promoted, err := promoteStrippedEntries(st.preparedProfileDir, st.stagedEntries, st.stripComponents)
		if err != nil {
			return cfgParseStepInternal(chromiumConfigureStepProfile, err.Error())
		}
		st.preparedProfileDir = promoted
		st.extractedStripComponents = st.stripComponents
		st.skippedSessions = false
	}
	st.stagedEntries = nil
	return nil
}

// fetchExtensionRefs downloads the extensions the request names from the
// metro API, in parallel, and adds them to the request's extensions as if
// they had been uploaded. It runs before anything is applied.
func (s *ApiService) fetchExtensionRefs(ctx context.Context, st *chromiumConfigureState) error {
	if len(st.extRefs) == 0 {
		return nil
	}
	if s.extensionFetcher == nil {
		return errors.New("extension fetch is not configured")
	}
	items := make([]extensionZipItem, len(st.extRefs))
	for i, ref := range st.extRefs {
		tmp, err := os.CreateTemp("", "bcc-ext-*.zip")
		if err != nil {
			return fmt.Errorf("temp file for %s: %w", ref.Name, err)
		}
		_ = tmp.Close()
		st.allTemps = append(st.allTemps, tmp.Name())
		items[i] = extensionZipItem{zipTemp: tmp.Name(), name: ref.Name}
	}
	errs := make([]error, len(st.extRefs))
	var wg sync.WaitGroup
	for i, ref := range st.extRefs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.extensionFetcher.Fetch(ctx, ref, items[i].zipTemp); err != nil {
				errs[i] = fmt.Errorf("fetch %s: %w", ref.Name, err)
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	st.extItems = append(st.extItems, items...)
	return nil
}

var (
	profileOwnerMu    sync.Mutex
	profileOwnerKey   string
	profileOwnerUID   int
	profileOwnerGID   int
	profileOwnerValid bool
)

func resolveProfileOwner() (uid, gid int, inlineChown bool) {
	if os.Geteuid() != 0 {
		return 0, 0, false
	}
	profileOwnerMu.Lock()
	defer profileOwnerMu.Unlock()
	if profileOwnerValid && profileOwnerKey == chromiumProfileOwner {
		return profileOwnerUID, profileOwnerGID, true
	}

	userName, groupName, hasGroup := strings.Cut(chromiumProfileOwner, ":")
	u, err := user.Lookup(userName)
	if err != nil {
		return 0, 0, false
	}
	parsedUID, err := strconv.Atoi(u.Uid)
	if err != nil {
		return 0, 0, false
	}
	parsedGID, err := strconv.Atoi(u.Gid)
	if hasGroup && groupName != "" {
		g, gErr := user.LookupGroup(groupName)
		if gErr != nil {
			return 0, 0, false
		}
		parsedGID, err = strconv.Atoi(g.Gid)
	}
	if err != nil {
		return 0, 0, false
	}
	profileOwnerKey = chromiumProfileOwner
	profileOwnerUID = parsedUID
	profileOwnerGID = parsedGID
	profileOwnerValid = true
	return parsedUID, parsedGID, true
}

func profileExtractSkipPrefixes(skipSessions bool) []string {
	if !skipSessions {
		return nil
	}
	return []string{"Default/Sessions"}
}

func chromiumStageProfileReader(r io.Reader, strip int, skipSessions bool, recordEntries bool) (string, []zstdutil.ExtractedEntry, error) {
	parent := filepath.Dir(userDataProfileDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", nil, fmt.Errorf("mkdir user-data parent: %w", err)
	}
	preparedDir, err := os.MkdirTemp(parent, profilerecover.NewStagingPrefix+"*")
	if err != nil {
		return "", nil, fmt.Errorf("create temp user-data dir: %w", err)
	}

	var entries []zstdutil.ExtractedEntry
	uid, gid, inlineChown := resolveProfileOwner()
	opts := zstdutil.UntarOptions{
		StripComponents:        strip,
		HasChown:               inlineChown,
		ChownUID:               uid,
		ChownGID:               gid,
		SkipPrefixes:           profileExtractSkipPrefixes(skipSessions),
		RejectExistingSymlinks: true,
	}
	if recordEntries {
		opts.OnEntry = func(e zstdutil.ExtractedEntry) {
			entries = append(entries, e)
		}
	}
	if err := zstdutil.UntarZstdWithOptions(r, preparedDir, opts); err != nil {
		_ = os.RemoveAll(preparedDir)
		return "", nil, fmt.Errorf("extract profile archive: %w", err)
	}
	if !inlineChown && os.Geteuid() == 0 {
		out, err := exec.Command("chown", "-R", chromiumProfileOwner, preparedDir).CombinedOutput()
		if err != nil {
			_ = os.RemoveAll(preparedDir)
			return "", nil, fmt.Errorf("chown user-data: %w (%s)", err, string(out))
		}
	}
	return preparedDir, entries, nil
}

// makeDirsWritable ensures read-only directories inside root can be traversed
// and modified before relocating files out of root or removing it.
func makeDirsWritable(root string) {
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || !d.IsDir() {
			return nil
		}
		if info, statErr := d.Info(); statErr == nil && info.Mode().Perm()&0o700 != 0o700 {
			_ = os.Chmod(path, info.Mode().Perm()|0o700)
		}
		return nil
	})
}

// promoteStrippedEntries handles the rare case where strip_components > 0
// appears after profile_archive in a multipart body. Replaying the recorded raw
// archive headers preserves UntarZstd's exact component-splitting semantics
// (including leading "./" components that path normalization discards).
func promoteStrippedEntries(srcDir string, entries []zstdutil.ExtractedEntry, strip int) (string, error) {
	makeDirsWritable(srcDir)

	parent := filepath.Dir(srcDir)
	dstDir, err := os.MkdirTemp(parent, profilerecover.NewStagingPrefix+"*")
	if err != nil {
		return "", fmt.Errorf("create promoted user-data dir: %w", err)
	}

	cleanSrc := filepath.Clean(srcDir)
	cleanDst := filepath.Clean(dstDir)
	dstPrefix := cleanDst + string(os.PathSeparator)

	uid, gid, inlineChown := resolveProfileOwner()
	verifiedDirs := map[string]struct{}{cleanDst: {}}
	newlyCreatedDirs := make(map[string]struct{})

	ensureDir := func(dir string) error {
		dir = filepath.Clean(dir)
		if _, ok := verifiedDirs[dir]; ok {
			return nil
		}
		var missing []string
		for cur := dir; ; cur = filepath.Dir(cur) {
			if _, ok := verifiedDirs[cur]; ok {
				break
			}
			missing = append(missing, cur)
			parent := filepath.Dir(cur)
			if parent == cur || !strings.HasPrefix(cur, dstPrefix) {
				break
			}
		}
		for i := len(missing) - 1; i >= 0; i-- {
			d := missing[i]
			existed := false
			if err := os.Mkdir(d, 0o755); err != nil {
				if !os.IsExist(err) {
					return err
				}
				existed = true
				fi, lerr := os.Lstat(d)
				if lerr != nil {
					return lerr
				}
				if !fi.IsDir() {
					return fmt.Errorf("illegal path component (not a directory): %s", d)
				}
			}
			if !existed {
				if inlineChown {
					if err := os.Lchown(d, uid, gid); err != nil {
						return err
					}
				}
				newlyCreatedDirs[d] = struct{}{}
			}
			verifiedDirs[d] = struct{}{}
		}
		return nil
	}

	verifyNoSymlinkAncestors := func(target string) error {
		cur := filepath.Clean(filepath.Dir(target))
		for cur != cleanDst && strings.HasPrefix(cur, dstPrefix) {
			if _, ok := verifiedDirs[cur]; ok {
				return nil
			}
			fi, err := os.Lstat(cur)
			if err != nil {
				if os.IsNotExist(err) {
					cur = filepath.Dir(cur)
					continue
				}
				return err
			}
			if !fi.IsDir() {
				return fmt.Errorf("illegal path component (not a directory): %s", cur)
			}
			cur = filepath.Dir(cur)
		}
		return nil
	}

	type deferredDirMode struct {
		path string
		mode os.FileMode
	}
	var deferredModes []deferredDirMode
	movedSrc := make(map[string]string)

	// Record the last kept entry index per srcPath so earlier entries do not
	// prematurely relocate a path that a later entry overwrote (for example,
	// when a hard-link target is later replaced by a symlink or another link).
	lastIdxBySrc := make(map[string]int, len(entries))
	for i, e := range entries {
		if _, ok := zstdutil.StripPath(e.RawName, strip); !ok {
			continue
		}
		if e.Typeflag == tar.TypeLink {
			if _, ok := zstdutil.StripPath(e.RawLinkname, strip); !ok {
				continue
			}
		}
		srcRel, ok := zstdutil.StripPath(e.RawName, 0)
		if !ok {
			continue
		}
		srcPath := filepath.Clean(filepath.Join(cleanSrc, srcRel))
		lastIdxBySrc[srcPath] = i
	}

	fail := func(err error) (string, error) {
		makeDirsWritable(dstDir)
		_ = os.RemoveAll(dstDir)
		return "", fmt.Errorf("apply strip_components: %w", err)
	}

	moveStagedFile := func(srcPath, destPath string, mode os.FileMode) error {
		if prevDst, alreadyMoved := movedSrc[srcPath]; alreadyMoved {
			if prevDst == destPath {
				return nil
			}
			return copyFileForPromote(prevDst, destPath, mode, inlineChown, uid, gid)
		}
		fi, err := os.Lstat(srcPath)
		if err != nil {
			return fmt.Errorf("stat staged file %s: %w", srcPath, err)
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		if err := os.Rename(srcPath, destPath); err != nil {
			return fmt.Errorf("move file %s: %w", destPath, err)
		}
		movedSrc[srcPath] = destPath
		return nil
	}

	for i, e := range entries {
		rel, ok := zstdutil.StripPath(e.RawName, strip)
		if !ok {
			continue
		}
		destPath := filepath.Clean(filepath.Join(cleanDst, rel))
		if !strings.HasPrefix(destPath, dstPrefix) {
			return fail(fmt.Errorf("illegal file path: %s", e.RawName))
		}

		srcRel, ok := zstdutil.StripPath(e.RawName, 0)
		if !ok {
			continue
		}
		srcPath := filepath.Clean(filepath.Join(cleanSrc, srcRel))

		switch e.Typeflag {
		case tar.TypeDir:
			if err := ensureDir(destPath); err != nil {
				return fail(fmt.Errorf("create directory %s: %w", destPath, err))
			}
			if _, isNew := newlyCreatedDirs[destPath]; isNew {
				mode := e.Mode & os.ModePerm
				if mode&0o300 != 0o300 {
					deferredModes = append(deferredModes, deferredDirMode{path: destPath, mode: mode})
				} else if mode != 0o755 {
					if err := os.Chmod(destPath, mode); err != nil {
						return fail(fmt.Errorf("chmod directory %s: %w", destPath, err))
					}
				}
			}

		case tar.TypeReg, tar.TypeRegA:
			if lastIdxBySrc[srcPath] != i {
				continue
			}
			if err := ensureDir(filepath.Dir(destPath)); err != nil {
				return fail(fmt.Errorf("create parent dir for %s: %w", destPath, err))
			}
			if fi, err := os.Lstat(destPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				return fail(fmt.Errorf("illegal file target (symlink): %s", e.RawName))
			}
			if err := moveStagedFile(srcPath, destPath, e.Mode); err != nil {
				return fail(err)
			}

		case tar.TypeSymlink:
			if !filepath.IsAbs(e.RawLinkname) {
				resolved := filepath.Clean(filepath.Join(filepath.Dir(destPath), e.RawLinkname))
				if !strings.HasPrefix(resolved, dstPrefix) && resolved != cleanDst {
					return fail(fmt.Errorf("illegal symlink target (escapes destination): %s -> %s", e.RawName, e.RawLinkname))
				}
			}
			if err := ensureDir(filepath.Dir(destPath)); err != nil {
				return fail(fmt.Errorf("create parent dir for symlink %s: %w", destPath, err))
			}
			delete(verifiedDirs, destPath)
			delete(newlyCreatedDirs, destPath)
			_ = os.Remove(destPath)
			if err := os.Symlink(e.RawLinkname, destPath); err != nil {
				return fail(fmt.Errorf("create symlink %s: %w", destPath, err))
			}
			if inlineChown {
				if err := os.Lchown(destPath, uid, gid); err != nil {
					return fail(fmt.Errorf("lchown symlink %s: %w", destPath, err))
				}
			}

		case tar.TypeLink:
			linkRel, ok := zstdutil.StripPath(e.RawLinkname, strip)
			if !ok {
				continue
			}
			linkPath := filepath.Clean(filepath.Join(cleanDst, linkRel))
			if !strings.HasPrefix(linkPath, dstPrefix) {
				return fail(fmt.Errorf("illegal hard link target: %s -> %s", e.RawName, e.RawLinkname))
			}
			if err := verifyNoSymlinkAncestors(linkPath); err != nil {
				return fail(fmt.Errorf("illegal hard link target: %s -> %s: %w", e.RawName, e.RawLinkname, err))
			}
			if fi, err := os.Lstat(linkPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				return fail(fmt.Errorf("illegal hard link target (symlink): %s -> %s", e.RawName, e.RawLinkname))
			}
			if lastIdxBySrc[srcPath] != i {
				continue
			}
			if err := ensureDir(filepath.Dir(destPath)); err != nil {
				return fail(fmt.Errorf("create parent dir for link %s: %w", destPath, err))
			}
			delete(verifiedDirs, destPath)
			delete(newlyCreatedDirs, destPath)
			_ = os.Remove(destPath)
			if err := moveStagedFile(srcPath, destPath, e.Mode); err != nil {
				return fail(err)
			}
		}
	}

	for i := len(deferredModes) - 1; i >= 0; i-- {
		d := deferredModes[i]
		if _, ok := newlyCreatedDirs[d.path]; !ok {
			continue
		}
		fi, err := os.Lstat(d.path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fail(fmt.Errorf("stat directory %s: %w", d.path, err))
		}
		if !fi.IsDir() {
			continue
		}
		if err := os.Chmod(d.path, d.mode); err != nil {
			return fail(fmt.Errorf("chmod directory %s: %w", d.path, err))
		}
	}

	// Chown dstDir last so the 0700 root-owned staging dir stays private to
	// root until promotion and symlink validation complete.
	if inlineChown {
		if err := os.Lchown(dstDir, uid, gid); err != nil {
			makeDirsWritable(dstDir)
			_ = os.RemoveAll(dstDir)
			return "", fmt.Errorf("chown promoted user-data dir: %w", err)
		}
	} else if os.Geteuid() == 0 {
		out, err := exec.Command("chown", "-R", chromiumProfileOwner, dstDir).CombinedOutput()
		if err != nil {
			makeDirsWritable(dstDir)
			_ = os.RemoveAll(dstDir)
			return "", fmt.Errorf("chown promoted user-data dir: %w (%s)", err, string(out))
		}
	}
	_ = os.RemoveAll(srcDir)
	return dstDir, nil
}

func copyFileForPromote(src, dst string, mode os.FileMode, inlineChown bool, uid, gid int) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if inlineChown {
		if err := out.Chown(uid, gid); err != nil {
			out.Close()
			return err
		}
	}
	return out.Close()
}

// stripProfileSessionRestore deletes the prepared profile's Default/Sessions so
// Chrome cannot restore its saved tabs after the restart and race the start_url
// navigation. Only the live copy is touched; the stored archive is unchanged.
func stripProfileSessionRestore(preparedDir string) error {
	if err := os.RemoveAll(filepath.Join(preparedDir, "Default", "Sessions")); err != nil {
		return fmt.Errorf("strip profile session restore: %w", err)
	}
	return nil
}

func (s *ApiService) acquireProfileStage(ctx context.Context) (func(), error) {
	s.profileStageSemOnce.Do(func() {
		s.profileStageSem = make(chan struct{}, 1)
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case s.profileStageSem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-s.profileStageSem
			return nil, err
		}
		var releaseOnce sync.Once
		return func() {
			releaseOnce.Do(func() {
				<-s.profileStageSem
			})
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// removeBackupProfileDir removes a displaced or orphaned profile directory.
// It is a variable so tests can observe or synchronize cleanup.
var removeBackupProfileDir = func(dir string) error {
	return os.RemoveAll(dir)
}

func (s *ApiService) scheduleBackupProfileRemoval(ctx context.Context, dir string) {
	if dir == "" {
		return
	}
	log := logger.FromContext(ctx)
	s.profileCleanupMu.Lock()
	if s.profileCleanupClosed {
		s.profileCleanupMu.Unlock()
		if err := removeBackupProfileDir(dir); err != nil {
			log.Warn("failed to remove displaced profile backup", "dir", dir, "error", err)
		}
		return
	}
	s.profileCleanupWg.Add(1)
	s.profileCleanupMu.Unlock()
	go func() {
		defer s.profileCleanupWg.Done()
		if err := removeBackupProfileDir(dir); err != nil {
			log.Warn("failed to remove displaced profile backup", "dir", dir, "error", err)
		}
	}()
}

// reapOrphanedProfileDirs sweeps leftover staging/backup profile directories
// from an earlier process crash or abrupt VM shutdown. If userDataProfileDir
// is missing (e.g. a crash between fallback swap renames while Chromium is
// stopped), the newest .user-data-old-* backup is restored before reaping.
func (s *ApiService) reapOrphanedProfileDirs() {
	restoredFrom, err := profilerecover.RestoreMissingProfile(userDataProfileDir)
	if err != nil {
		slog.Default().Warn("failed to restore orphaned profile backup", "to", userDataProfileDir, "error", err)
	} else if restoredFrom != "" {
		slog.Default().Warn("restored orphaned profile backup after missing user-data", "from", restoredFrom, "to", userDataProfileDir)
	}

	parent := filepath.Dir(userDataProfileDir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	_, liveErr := os.Stat(userDataProfileDir)
	hasLiveProfile := liveErr == nil

	var orphans []string
	for _, entry := range entries {
		name := entry.Name()
		fullPath := filepath.Join(parent, name)
		switch {
		case strings.HasPrefix(name, profilerecover.NewStagingPrefix):
			orphans = append(orphans, fullPath)
		case strings.HasPrefix(name, profilerecover.OldBackupPrefix):
			if hasLiveProfile {
				orphans = append(orphans, fullPath)
			}
		}
	}

	if len(orphans) == 0 {
		return
	}
	s.profileCleanupMu.Lock()
	if s.profileCleanupClosed {
		s.profileCleanupMu.Unlock()
		return
	}
	s.profileCleanupWg.Add(1)
	s.profileCleanupMu.Unlock()
	go func() {
		defer s.profileCleanupWg.Done()
		for _, dir := range orphans {
			if err := removeBackupProfileDir(dir); err != nil {
				slog.Default().Warn("failed to reap orphaned profile dir", "dir", dir, "error", err)
			}
		}
	}()
}

func (s *ApiService) closeProfileCleanups(ctx context.Context) {
	s.profileCleanupMu.Lock()
	s.profileCleanupClosed = true
	s.profileCleanupMu.Unlock()
	s.waitProfileCleanups(ctx)
}

func (s *ApiService) waitProfileCleanups(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		s.profileCleanupWg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// chromiumInstallPreparedProfile swaps preparedDir into userDataProfileDir and
// returns the displaced backup directory (if any) for the caller to remove once
// Chromium has finished starting.
func chromiumInstallPreparedProfile(preparedDir string) (string, error) {
	return profilerecover.SwapDir(preparedDir, userDataProfileDir)
}

func chromiumParseDisplayParts(displayJSON *string) (*oapi.PatchDisplayJSONRequestBody, string) {
	if displayJSON == nil {
		return nil, ""
	}
	var raw map[string]interface{}
	if err := json.Unmarshal([]byte(*displayJSON), &raw); err != nil {
		return nil, "invalid display JSON"
	}
	if len(raw) == 0 {
		return nil, "display payload empty"
	}
	blob, err := json.Marshal(raw)
	if err != nil {
		return nil, "invalid display marshal"
	}
	var body oapi.PatchDisplayJSONRequestBody
	if err := json.Unmarshal(blob, &body); err != nil {
		return nil, fmt.Sprintf("invalid display payload: %v", err)
	}
	return &body, ""
}

func chromiumPrepareDisplay(ctx context.Context, s *ApiService, displayJSON *string) (*chromiumDisplayPlan, oapi.ChromiumConfigureResponseObject) {
	if displayJSON == nil {
		return nil, nil
	}
	body, msgs := chromiumParseDisplayParts(displayJSON)
	if msgs != "" {
		return nil, cfg400(msgs)
	}
	if body.Width == nil && body.Height == nil {
		return nil, cfg400("no display parameters to update")
	}

	currentWidth, currentHeight, currentRefreshRate, err := s.getCurrentResolution(ctx)
	if err != nil {
		logger.FromContext(ctx).Error("failed to get current resolution", "error", err)
		return nil, cfg500ConfigureStep(chromiumConfigureStepDisplay, "failed to get current display resolution")
	}
	width, height, refreshRate, changed := resolveDisplayParams(body, currentWidth, currentHeight, currentRefreshRate)

	if width <= 0 || height <= 0 {
		return nil, cfg400("invalid width/height")
	}

	// Display already matches — return a nil plan so the caller skips the apply step.
	if !changed {
		logger.FromContext(ctx).Info("display already at requested resolution, skipping resize", "width", width, "height", height, "refreshRate", refreshRate)
		return nil, nil
	}

	requireIdle := true
	if body.RequireIdle != nil {
		requireIdle = *body.RequireIdle
	}
	if requireIdle {
		live := s.getActiveNekoSessions(ctx)
		isRecording := s.anyRecordingActive(ctx)
		if live != 0 || isRecording {
			return nil, oapi.ChromiumConfigure409JSONResponse{
				ConflictErrorJSONResponse: oapi.ConflictErrorJSONResponse{
					Message: "resize refused: live view or recording/replay active",
				},
			}
		}
	}

	return &chromiumDisplayPlan{
		body:        body,
		width:       width,
		height:      height,
		refreshRate: refreshRate,
	}, nil
}

func chromiumDisplayApplyWhileStopped(ctx context.Context, s *ApiService, plan *chromiumDisplayPlan) oapi.ChromiumConfigureResponseObject {
	w, h := plan.width, plan.height
	if w <= 0 || h <= 0 {
		return cfg400("display width and height must be positive")
	}
	mode := s.detectDisplayMode(ctx)
	rr := plan.refreshRate
	if mode == "xvfb" {
		s.xvfbResizeMu.Lock()
		err := s.resizeXvfb(ctx, w, h)
		if err == nil {
			s.clearViewportOverride()
			s.recordHeadlessRefreshRate(rr)
		}
		s.xvfbResizeMu.Unlock()
		if err != nil {
			return cfg500ConfigureStep(chromiumConfigureStepDisplay, err.Error())
		}
		return nil
	}
	realizedW, realizedH, err := s.applyResolutionAndConverge(ctx, w, h, rr, s.isNekoEnabled())
	if errors.Is(err, nekoclient.ErrScreenConfigurationRejected) {
		return cfg400(unsupportedDisplayMessage(w, h, rr))
	}
	if err != nil {
		return cfg500ConfigureStep(chromiumConfigureStepDisplay, err.Error())
	}
	if _, _, _, _, _, err := s.syncDesktopMargins(ctx, realizedW, realizedH, true); err != nil {
		return cfg500ConfigureStep(chromiumConfigureStepDisplay, err.Error())
	}
	return nil
}

func chromiumRunPatchDisplay(ctx context.Context, s *ApiService, body *oapi.PatchDisplayJSONRequestBody) oapi.ChromiumConfigureResponseObject {
	resp, err := s.patchDisplayLocked(ctx, oapi.PatchDisplayRequestObject{Body: body})
	if err != nil {
		return cfg500ConfigureStep(chromiumConfigureStepDisplay, err.Error())
	}
	switch r := resp.(type) {
	case oapi.PatchDisplay200JSONResponse:
		return nil
	case oapi.PatchDisplay400JSONResponse:
		return cfg400(r.Message)
	case oapi.PatchDisplay409JSONResponse:
		return oapi.ChromiumConfigure409JSONResponse{ConflictErrorJSONResponse: r.ConflictErrorJSONResponse}
	case oapi.PatchDisplay500JSONResponse:
		return cfg500ConfigureStep(chromiumConfigureStepDisplay, r.Message)
	default:
		return cfg500ConfigureStep(chromiumConfigureStepDisplay, "unexpected PatchDisplay response")
	}
}

func chromiumValidatePolicies(raw *string) (policy.ChromiumPolicyOverrides, error) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, nil
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(*raw), &m); err != nil {
		return nil, cfgBadRequest("invalid chrome_policies JSON")
	}
	if len(m) == 0 {
		return nil, nil
	}
	overrides, err := policy.NewChromiumPolicyOverrides(m)
	if err != nil {
		return nil, cfgBadRequest(err.Error())
	}
	if err := overrides.Validate(); err != nil {
		return nil, cfgBadRequest(err.Error())
	}
	return overrides, nil
}

func chromiumApplyPolicies(ctx context.Context, s *ApiService, overrides policy.ChromiumPolicyOverrides) error {
	if len(overrides) == 0 {
		return nil
	}
	if err := s.policy.ApplyOverrides(overrides); err != nil {
		if strings.Contains(err.Error(), "cannot be overridden") || strings.Contains(err.Error(), "invalid chromium policy overrides") {
			return cfgBadRequest(err.Error())
		}
		return err
	}
	return nil
}

func chromiumValidateFlags(raw *string) (*chromiumFlagsPlan, error) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, nil
	}
	var body struct {
		Flags []string `json:"flags"`
	}
	if err := json.Unmarshal([]byte(*raw), &body); err != nil {
		return nil, cfgBadRequest("invalid chromium_flags JSON")
	}
	if len(body.Flags) == 0 {
		return nil, nil
	}
	for _, flag := range body.Flags {
		t := strings.TrimSpace(flag)
		if t == "" {
			return nil, cfgBadRequest("empty flag in chromium_flags")
		}
		if !strings.HasPrefix(t, "--") {
			return nil, cfgBadRequest(fmt.Sprintf("invalid flag format: %s (must start with --)", flag))
		}
	}
	return &chromiumFlagsPlan{flags: body.Flags}, nil
}

func chromiumMergeFlags(ctx context.Context, s *ApiService, plan *chromiumFlagsPlan) error {
	if plan == nil {
		return nil
	}
	_, err := s.mergeAndWriteChromiumFlags(ctx, plan.flags)
	return err
}

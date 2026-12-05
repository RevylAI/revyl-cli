package devicesession

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
)

// ParseDeviceKey validates a key name or Ctrl/Alt/Meta/Shift chord in the
// Web key vocabulary, which phones share. On a phone, a bare Enter, Backspace,
// or Delete keeps the ENTER/BACKSPACE wire form every device worker accepts,
// including the documented Delete-as-Backspace alias.
func ParseDeviceKey(raw string, platform string) (*api.DeviceKeyRequest, error) {
	if len(raw) > 64 {
		return nil, fmt.Errorf("invalid key; use a named key or a Ctrl/Alt/Meta/Shift chord")
	}
	for _, character := range raw {
		if character > 127 {
			return nil, fmt.Errorf("invalid key; use ASCII key and modifier names")
		}
	}
	parts := strings.Split(strings.TrimSpace(raw), "+")
	if len(parts) > 5 {
		return nil, fmt.Errorf("invalid key chord; use at most four unique Ctrl/Alt/Meta/Shift modifiers")
	}
	request := &api.DeviceKeyRequest{}
	seen := make(map[string]bool, 4)
	for _, part := range parts[:len(parts)-1] {
		modifier := strings.ToLower(strings.TrimSpace(part))
		switch modifier {
		case "ctrl", "alt", "meta", "shift":
		default:
			return nil, fmt.Errorf("invalid key modifier; use Ctrl, Alt, Meta, or Shift")
		}
		if seen[modifier] {
			return nil, fmt.Errorf("invalid key chord; modifiers must be unique")
		}
		seen[modifier] = true
		request.Modifiers = append(request.Modifiers, modifier)
	}
	rawKey := strings.TrimSpace(parts[len(parts)-1])
	key := strings.ToUpper(rawKey)
	canonical := map[string]string{
		"ENTER": "Enter", "RETURN": "Enter", "BACKSPACE": "Backspace",
		"TAB": "Tab", "ESCAPE": "Escape", "ESC": "Escape", "DELETE": "Delete",
		"SPACE": "Space", "ARROWUP": "ArrowUp", "ARROWDOWN": "ArrowDown",
		"ARROWLEFT": "ArrowLeft", "ARROWRIGHT": "ArrowRight", "HOME": "Home",
		"END": "End", "PAGEUP": "PageUp", "PAGEDOWN": "PageDown",
	}[key]
	if canonical == "" && len(request.Modifiers) > 0 && len(rawKey) == 1 && (key[0] >= 'A' && key[0] <= 'Z' || key[0] >= '0' && key[0] <= '9') {
		canonical = strings.ToLower(key)
	}
	if canonical == "" {
		return nil, fmt.Errorf("invalid key; use a named key or a modified ASCII letter or digit")
	}
	request.Key = canonical
	if platform != "web" && len(request.Modifiers) == 0 {
		switch canonical {
		case "Enter":
			request.Key = "ENTER"
		case "Backspace", "Delete":
			request.Key = "BACKSPACE"
		}
	}
	return request, nil
}

func (m *DeviceSessionManager) PressKeyOnSession(ctx context.Context, session *DeviceSession, raw string) ([]byte, error) {
	if session == nil {
		return nil, fmt.Errorf("no session resolved for key")
	}
	request, err := ParseDeviceKey(raw, session.Platform)
	if err != nil {
		return nil, err
	}
	if session.Platform != "web" {
		if request.Key == "ENTER" || request.Key == "BACKSPACE" {
			return m.WorkerRequestOnSession(ctx, session, "/key", map[string]string{"key": request.Key})
		}
		healthBody, err := m.WorkerRequestOnSession(ctx, session, "/health", nil)
		if err != nil {
			return nil, fmt.Errorf("could not check whether this device accepts named keys and chords: %w", err)
		}
		health, err := parseWorkerHealth(healthBody)
		if err != nil {
			return nil, err
		}
		if !health.SupportsHardwareKeys {
			return nil, fmt.Errorf("this device accepts only ENTER and BACKSPACE; named keys and chords need an iOS simulator or Android emulator on a current device worker")
		}
		return m.WorkerRequestOnSession(ctx, session, "/key", request)
	}
	return m.performWebAction(ctx, session, "key", request)
}

func (m *DeviceSessionManager) ScrollOnSession(ctx context.Context, session *DeviceSession, direction string, amount int, target string, x, y *int, screenToken string) ([]byte, error) {
	if session == nil {
		return nil, fmt.Errorf("no session resolved for scroll")
	}
	if err := CheckDeviceActionPlatform(session, "scroll"); err != nil {
		return nil, err
	}
	if amount < 1 || amount > 16384 {
		return nil, fmt.Errorf("scroll amount must be between 1 and 16384 pixels")
	}
	request := &api.DeviceScrollRequest{}
	switch strings.ToLower(strings.TrimSpace(direction)) {
	case "down":
		request.DY = amount
	case "up":
		request.DY = -amount
	case "right":
		request.DX = amount
	case "left":
		request.DX = -amount
	default:
		return nil, fmt.Errorf("scroll direction must be up, down, left, or right")
	}
	var err error
	request.X, request.Y, request.ScreenToken, err = m.resolveWebActionTarget(ctx, session, target, x, y, screenToken, false)
	if err != nil {
		return nil, err
	}
	return m.performWebAction(ctx, session, "scroll", request)
}

func (m *DeviceSessionManager) SelectOnSession(ctx context.Context, session *DeviceSession, optionLabel string, target string, x, y *int, screenToken string) ([]byte, error) {
	if session == nil {
		return nil, fmt.Errorf("no session resolved for select")
	}
	if err := CheckDeviceActionPlatform(session, "select"); err != nil {
		return nil, err
	}
	if !utf8.ValidString(optionLabel) || utf8.RuneCountInString(optionLabel) < 1 || utf8.RuneCountInString(optionLabel) > 256 {
		return nil, fmt.Errorf("select option_label must contain 1 to 256 valid Unicode characters")
	}
	request := &api.DeviceSelectRequest{OptionLabel: optionLabel}
	var err error
	request.X, request.Y, request.ScreenToken, err = m.resolveWebActionTarget(ctx, session, target, x, y, screenToken, true)
	if err != nil {
		return nil, err
	}
	return m.performWebAction(ctx, session, "select", request)
}

var (
	// ErrUploadFileTooLarge marks a local file over api.DeviceUploadFileMaxBytes.
	ErrUploadFileTooLarge = errors.New("upload file is larger than 10 MiB")
	// ErrUploadFileRejected marks a local path that is not a readable regular file.
	ErrUploadFileRejected  = errors.New("upload file rejected")
	uploadMediaTypePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_.+-]*/[a-z0-9][a-z0-9!#$&^_.+-]*$`)
)

// ReadWebUploadFile reads one local regular file for a Web page's file input.
// It refuses symbolic links, non-regular files, a file replaced while it is
// opened, and anything over api.DeviceUploadFileMaxBytes. Errors never carry
// the path or name into analytics diagnostics.
func ReadWebUploadFile(path string) (*api.DeviceUploadFile, int, error) {
	rejected := func(reason string) error {
		return analytics.WithSafeDiagnostic(fmt.Errorf("%w: %s %s", ErrUploadFileRejected, path, reason), "upload file rejected: "+reason)
	}
	tooLarge := analytics.WithSafeDiagnostic(fmt.Errorf("%w: %s; upload a file of at most 10 MiB", ErrUploadFileTooLarge, path), ErrUploadFileTooLarge.Error())
	if strings.TrimSpace(path) == "" {
		return nil, 0, analytics.WithSafeDiagnostic(fmt.Errorf("%w: provide --file with the local file to upload", ErrUploadFileRejected), "upload file rejected: missing path")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, 0, rejected("cannot be read")
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, 0, rejected("is a symbolic link; pass the file it points to")
	}
	if !info.Mode().IsRegular() {
		return nil, 0, rejected("is not a regular file")
	}
	if info.Size() > api.DeviceUploadFileMaxBytes {
		return nil, 0, tooLarge
	}
	// #nosec G304 -- the caller explicitly selects this local file as the upload source.
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, rejected("cannot be read")
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, 0, rejected("changed while it was being opened")
	}
	content, err := io.ReadAll(io.LimitReader(file, api.DeviceUploadFileMaxBytes+1))
	if err != nil {
		return nil, 0, rejected("cannot be read")
	}
	if len(content) > api.DeviceUploadFileMaxBytes {
		return nil, 0, tooLarge
	}
	name := filepath.Base(path)
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) > 255 || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return nil, 0, rejected("has a name a browser cannot receive; rename it to at most 255 printable characters")
	}
	mediaType := "application/octet-stream"
	if detected, _, parseErr := mime.ParseMediaType(mime.TypeByExtension(filepath.Ext(name))); parseErr == nil && uploadMediaTypePattern.MatchString(strings.ToLower(detected)) && len(detected) <= 127 {
		mediaType = strings.ToLower(detected)
	}
	return &api.DeviceUploadFile{Name: name, MediaType: mediaType, ContentBase64: base64.StdEncoding.EncodeToString(content)}, len(content), nil
}

// UploadFileOnSession clicks the target on a Web page, waits for the file
// chooser it opens, and hands that file input one local file. It returns the
// worker response and the uploaded byte count.
func (m *DeviceSessionManager) UploadFileOnSession(ctx context.Context, session *DeviceSession, path string, target string, x, y *int, screenToken string) ([]byte, int, error) {
	if session == nil {
		return nil, 0, fmt.Errorf("no session resolved for upload_file")
	}
	if err := CheckDeviceActionPlatform(session, "upload_file"); err != nil {
		return nil, 0, err
	}
	if target == "" && x == nil && y == nil {
		return nil, 0, fmt.Errorf("provide target or x+y for the control that opens the file chooser")
	}
	file, size, err := ReadWebUploadFile(path)
	if err != nil {
		return nil, 0, err
	}
	request := &api.DeviceUploadFileRequest{File: *file}
	request.X, request.Y, request.ScreenToken, err = m.resolveWebActionTarget(ctx, session, target, x, y, screenToken, true)
	if err != nil {
		return nil, 0, err
	}
	response, err := m.performWebAction(ctx, session, "upload_file", request)
	var workerErr *WorkerHTTPError
	if errors.As(err, &workerErr) {
		switch {
		case workerErr.StatusCode == http.StatusNotFound && workerErr.notFoundDetail == "Unsupported Web action":
			return nil, 0, &api.APIError{StatusCode: http.StatusNotFound, Code: "not_available_on_platform", Message: "this Revyl backend does not offer Web file upload yet, so nothing reached the page; retry after the backend update"}
		case workerErr.StatusCode == http.StatusNotFound && strings.HasPrefix(workerErr.notFoundDetail, "Session not found"):
			return nil, 0, &api.APIError{StatusCode: http.StatusNotFound, Message: "this Web session was not found or is no longer accessible, so nothing reached the page; start a new Web session with 'revyl device start --platform web' or pick an active one from 'revyl device list'"}
		case workerErr.Code == "target_not_found":
			return nil, 0, fmt.Errorf("%w. Clicking that point opened no file chooser; target the page's upload button, its label, or the file input itself", err)
		case workerErr.Code == "not_available_on_platform":
			return nil, 0, fmt.Errorf("%w. This Web session's browser or worker does not support file upload: Safari sessions never do, and a Chrome session started before this release may not; start a new Chrome Web session and retry", err)
		}
	}
	if err != nil {
		return nil, 0, err
	}
	return response, size, nil
}

func (m *DeviceSessionManager) resolveWebActionTarget(ctx context.Context, session *DeviceSession, target string, x, y *int, screenToken string, required bool) (*int, *int, string, error) {
	if (x == nil) != (y == nil) {
		return nil, nil, "", fmt.Errorf("both x and y are required when using coordinates")
	}
	if target != "" && x != nil {
		return nil, nil, "", fmt.Errorf("provide either target OR x+y, not both")
	}
	if target == "" && x == nil && required {
		return nil, nil, "", fmt.Errorf("provide target or x+y for select")
	}
	if x != nil && (*x < 0 || *x > 11520 || *y < 0 || *y > 6480) {
		return nil, nil, "", fmt.Errorf("coordinates must be within x=0..11520 and y=0..6480")
	}
	if target != "" && (!utf8.ValidString(target) || strings.TrimSpace(target) == "" || utf8.RuneCountInString(target) > 1000) {
		return nil, nil, "", fmt.Errorf("target must contain 1 to 1000 valid Unicode characters")
	}
	runtimeToken, err := m.RuntimeScreenTokenForAnchor(session, screenToken)
	if err != nil {
		return nil, nil, "", err
	}
	if target == "" {
		return x, y, runtimeToken, nil
	}
	var resolved *ResolvedTarget
	if screenToken == "" {
		resolved, err = m.ResolveTargetOnSession(ctx, session, target)
	} else {
		resolved, err = m.ResolveTargetViaWorkerWithToken(ctx, session, target, runtimeToken)
	}
	if err != nil {
		return nil, nil, "", err
	}
	return &resolved.X, &resolved.Y, resolved.ScreenToken, nil
}

func (m *DeviceSessionManager) performWebAction(ctx context.Context, session *DeviceSession, action string, request any) ([]byte, error) {
	response, err := m.WorkerRequestOnSession(ctx, session, "/"+action, request)
	if err != nil {
		return nil, err
	}
	var result workerActionResultEnvelope
	if json.Unmarshal(response, &result) != nil || result.SuccessLower == nil || result.Action != "" && result.Action != action {
		return nil, &WorkerHTTPError{Path: "/" + action, Code: "protocol_error", ExecutionUncertain: true}
	}
	if !*result.SuccessLower {
		return nil, fmt.Errorf("device %s failed; inspect the session report before repeating the action", action)
	}
	return response, nil
}

// WebTabLimit is the most tabs a Web session holds; the browser closes a
// page-opened tab past it.
const WebTabLimit = 5

// TabsOnSession lists a Web session's tabs, the active one marked.
func (m *DeviceSessionManager) TabsOnSession(ctx context.Context, session *DeviceSession) ([]api.RuntimeTab, error) {
	if session == nil {
		return nil, fmt.Errorf("no session resolved for tab list")
	}
	if err := CheckDeviceActionPlatform(session, "tabs"); err != nil {
		return nil, err
	}
	response, err := m.WorkerRequestOnSession(ctx, session, "/tabs", nil)
	if err != nil {
		return nil, err
	}
	tabs := []api.RuntimeTab{}
	if err := json.Unmarshal(response, &tabs); err != nil || tabs == nil {
		return nil, &WorkerHTTPError{Path: "/tabs", Code: "protocol_error"}
	}
	return tabs, nil
}

// ResolveTabID returns the one tab whose ID is ref or starts with it.
func ResolveTabID(tabs []api.RuntimeTab, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("tab ID is required; list tabs with: revyl device tab list")
	}
	match := ""
	for _, tab := range tabs {
		if strings.EqualFold(tab.TabID, ref) {
			return tab.TabID, nil
		}
		if len(ref) >= 4 && strings.HasPrefix(strings.ToUpper(tab.TabID), strings.ToUpper(ref)) {
			if match != "" {
				return "", fmt.Errorf("tab ID %q matches more than one tab; give more of it (revyl device tab list)", ref)
			}
			match = tab.TabID
		}
	}
	if match == "" {
		return "", fmt.Errorf("no tab %q in this session; list tabs with: revyl device tab list", ref)
	}
	return match, nil
}

// OpenTabOnSession opens a tab in the session's browser context, so it shares
// the session's cookies and storage, makes it active and loads url when given.
func (m *DeviceSessionManager) OpenTabOnSession(ctx context.Context, session *DeviceSession, url string) ([]byte, error) {
	if session == nil {
		return nil, fmt.Errorf("no session resolved for tab open")
	}
	if err := CheckDeviceActionPlatform(session, "tab_open"); err != nil {
		return nil, err
	}
	url = strings.TrimSpace(url)
	if url == "" {
		url = "about:blank"
	}
	if len(url) > 8192 {
		return nil, fmt.Errorf("tab URL must be at most 8192 characters")
	}
	return m.performWebAction(ctx, session, "tab_open", map[string]string{"url": url})
}

// SwitchTabOnSession makes tabID the session's active tab.
func (m *DeviceSessionManager) SwitchTabOnSession(ctx context.Context, session *DeviceSession, tabID string) ([]byte, error) {
	return m.tabAction(ctx, session, "tab_switch", tabID)
}

// CloseTabOnSession closes tabID; closing the active tab activates another.
func (m *DeviceSessionManager) CloseTabOnSession(ctx context.Context, session *DeviceSession, tabID string) ([]byte, error) {
	return m.tabAction(ctx, session, "tab_close", tabID)
}

func (m *DeviceSessionManager) tabAction(ctx context.Context, session *DeviceSession, action string, tabID string) ([]byte, error) {
	if session == nil {
		return nil, fmt.Errorf("no session resolved for %s", action)
	}
	if err := CheckDeviceActionPlatform(session, action); err != nil {
		return nil, err
	}
	if tabID == "" || len(tabID) > 256 {
		return nil, fmt.Errorf("tab ID is required; list tabs with: revyl device tab list")
	}
	return m.performWebAction(ctx, session, action, map[string]string{"tab_id": tabID})
}

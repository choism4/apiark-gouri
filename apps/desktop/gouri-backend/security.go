package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/ipc"
	"github.com/choism4/gouri/pkg/migrate"
	"github.com/choism4/gouri/pkg/plugin"
)

// buildApiArkIPCPolicy builds a fail-closed v0.4.0 IPCPolicy matching
// apps/desktop/src-tauri/capabilities/main-window.json.
func buildApiArkIPCPolicy(includeHarnessCmds bool) *ipc.IPCPolicy {
	aliases := migrate.CommandAliases(MigratedCommands)
	allowedCmds := make([]string, 0, len(MigratedCommands)*2+24)
	for _, c := range MigratedCommands {
		allowedCmds = append(allowedCmds, c.Name)
		if camel, ok := aliases[c.Name]; ok && camel != "" {
			allowedCmds = append(allowedCmds, camel)
		}
	}
	allowedCmds = append(allowedCmds,
		"plugin:window|*",
		"plugin:app|*",
		"plugin:path|*",
		"plugin:webview|*",
		"plugin:event|*",
		"plugin:menu|*",
		"plugin:tray|*",
		"plugin:dialog|*",
		"plugin:fs|*",
		"plugin:shell|open",
		"plugin:opener|open_url",
		"plugin:opener|open_path",
		"plugin:opener|reveal_item_in_dir",
		"plugin:notification|*",
		"plugin:updater|*",
		"plugin:deep-link|*",
		"plugin:window-state|*",
	)
	if includeHarnessCmds {
		allowedCmds = append(allowedCmds,
			"__gouri_smoke_done",
			"__gouri_verify_url",
			"__gouri_verify_report",
		)
	}

	return &ipc.IPCPolicy{
		DefaultDeny: true,
		Rules: []ipc.CapabilityRule{
			{
				ID:      "main-window",
				Windows: []string{"main", "window-*"},
				AllowedOrigins: []string{
					"gouri://localhost",
					"gouri://*",
					"http://localhost:*",
					"http://127.0.0.1:*",
				},
				AllowedCommands:   allowedCmds,
				DeniedCommands:    []string{"plugin:process|*", "plugin:clipboard|*", "plugin:shell|execute"},
				AllowGlobalBridge: true,
			},
		},
	}
}

func apiarkAllowedDirs(apiarkDir, identifier string) []string {
	var dirs []string
	if apiarkDir != "" {
		dirs = append(dirs, apiarkDir)
	}
	if tmp := strings.TrimSpace(os.TempDir()); tmp != "" {
		dirs = append(dirs, tmp)
	}
	if cacheDir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(cacheDir) != "" {
		if identifier != "" {
			dirs = append(dirs, filepath.Join(cacheDir, identifier))
		}
	}
	if homeDir, err := os.UserHomeDir(); err == nil && strings.TrimSpace(homeDir) != "" {
		dirs = append(dirs, filepath.Join(homeDir, "Downloads"))
	}
	return dirs
}

// validateHTTPExternalURL enforces capabilities/main-window.json's shell:allow-open
// restriction: strictly https:// or http:// URLs with a non-empty host.
func validateHTTPExternalURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return fmt.Errorf("%s: URL must not be empty", plugin.ErrCodePermissionDenied)
	}
	if strings.ContainsAny(trimmed, "\x00\r\n") || strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("%s: invalid characters in URL", plugin.ErrCodePermissionDenied)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%s: shell/opener only allows valid http:// or https:// URLs (got %q)", plugin.ErrCodePermissionDenied, rawURL)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%s: scheme %q is blocked by capability policy (only http:// and https:// are permitted)", plugin.ErrCodePermissionDenied, u.Scheme)
	}
	return nil
}

// wrapRestrictedOpenHandlers wraps plugin:shell|open and plugin:opener|open_url
// so only http:// and https:// URLs are allowed (rejecting file://, mailto:, bare paths, etc.).
func wrapRestrictedOpenHandlers(router *ipc.Router, allowedDirs []string, shellOpts ...plugin.ShellOption) error {
	shellRouter := ipc.NewRouter()
	sOpts := append([]plugin.ShellOption{plugin.WithShellPluginAllowFileScheme(false)}, shellOpts...)
	if err := plugin.NewShellPlugin(sOpts...).RegisterOnRouter(shellRouter); err != nil {
		return err
	}

	openerRouter := ipc.NewRouter()
	oOpts := []plugin.OpenerOption{
		plugin.WithOpenerPluginAllowFileScheme(false),
		plugin.WithOpenerPluginAllowedDirs(allowedDirs...),
	}
	if err := plugin.NewOpenerPlugin(oOpts...).RegisterOnRouter(openerRouter); err != nil {
		return err
	}

	router.Bind(plugin.CmdShellOpen, func(ctx context.Context, raw json.RawMessage) (any, error) {
		target, openWith, err := parseShellOpenTarget(raw)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(openWith) != "" {
			return nil, fmt.Errorf("%s: custom openWith is not permitted by capability policy", plugin.ErrCodePermissionDenied)
		}
		if err := validateHTTPExternalURL(target); err != nil {
			return nil, err
		}
		resp := shellRouter.Handle(ctx, core.InvokeRequest{Cmd: plugin.CmdShellOpen, Args: raw})
		if !resp.OK {
			return nil, fmt.Errorf("%s", resp.Error)
		}
		return resp.Data, nil
	})

	router.Bind(plugin.CmdOpenerOpenURL, func(ctx context.Context, raw json.RawMessage) (any, error) {
		target, openWith, err := parseOpenerURLTarget(raw)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(openWith) != "" {
			return nil, fmt.Errorf("%s: custom openWith is not permitted by capability policy", plugin.ErrCodePermissionDenied)
		}
		if err := validateHTTPExternalURL(target); err != nil {
			return nil, err
		}
		resp := openerRouter.Handle(ctx, core.InvokeRequest{Cmd: plugin.CmdOpenerOpenURL, Args: raw})
		if !resp.OK {
			return nil, fmt.Errorf("%s", resp.Error)
		}
		return resp.Data, nil
	})

	return nil
}

func parseShellOpenTarget(raw json.RawMessage) (string, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", "", fmt.Errorf("%s: shell open requires path", plugin.ErrCodeInvalidArgs)
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", "", fmt.Errorf("%s: %w", plugin.ErrCodeInvalidArgs, err)
		}
		return s, "", nil
	}
	var obj struct {
		Path     string `json:"path"`
		OpenWith string `json:"openWith"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return "", "", fmt.Errorf("%s: %w", plugin.ErrCodeInvalidArgs, err)
	}
	return obj.Path, obj.OpenWith, nil
}

func parseOpenerURLTarget(raw json.RawMessage) (string, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", "", fmt.Errorf("%s: opener open_url requires url", plugin.ErrCodeInvalidArgs)
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", "", fmt.Errorf("%s: %w", plugin.ErrCodeInvalidArgs, err)
		}
		return s, "", nil
	}
	var obj struct {
		URL      string `json:"url"`
		With     string `json:"with"`
		OpenWith string `json:"openWith"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return "", "", fmt.Errorf("%s: %w", plugin.ErrCodeInvalidArgs, err)
	}
	ow := obj.OpenWith
	if ow == "" {
		ow = obj.With
	}
	return obj.URL, ow, nil
}

// ── Rotating File Logger & Crash Reports ──

type rotatingLogWriter struct {
	mu      sync.Mutex
	dir     string
	base    string
	curDate string
	file    *os.File
	written int64
	maxSize int64
	mirror  io.Writer
}

func newRotatingLogWriter(logDir string, mirror io.Writer) (*rotatingLogWriter, error) {
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return nil, err
	}
	w := &rotatingLogWriter{
		dir:     logDir,
		base:    "apiark.log",
		maxSize: 10 * 1024 * 1024,
		mirror:  mirror,
	}
	if err := w.rotateIfNeeded(0); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *rotatingLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.rotateIfNeeded(len(p)); err == nil && w.file != nil {
		n, err := w.file.Write(p)
		w.written += int64(n)
		if w.mirror != nil {
			_, _ = w.mirror.Write(p)
		}
		return n, err
	}
	if w.mirror != nil {
		return w.mirror.Write(p)
	}
	return len(p), nil
}

func (w *rotatingLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file != nil {
		err := w.file.Close()
		w.file = nil
		return err
	}
	return nil
}

func (w *rotatingLogWriter) rotateIfNeeded(incoming int) error {
	today := time.Now().UTC().Format("2006-01-02")
	activePath := filepath.Join(w.dir, w.base)
	if w.file != nil && w.curDate == today && w.written+int64(incoming) <= w.maxSize {
		return nil
	}
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
		archived := filepath.Join(w.dir, fmt.Sprintf("apiark.%s_%s.log", w.curDate, time.Now().UTC().Format("150405")))
		_ = os.Rename(activePath, archived)
		w.pruneOldLogs(7)
	} else if info, err := os.Stat(activePath); err == nil {
		if info.Size()+int64(incoming) > w.maxSize {
			archived := filepath.Join(w.dir, fmt.Sprintf("apiark.%s.log", time.Now().UTC().Format("2006-01-02_150405")))
			_ = os.Rename(activePath, archived)
			w.pruneOldLogs(7)
		} else {
			w.written = info.Size()
		}
	}
	f, err := os.OpenFile(activePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	if st, sErr := f.Stat(); sErr == nil {
		w.written = st.Size()
	} else {
		w.written = 0
	}
	w.curDate = today
	w.file = f
	return nil
}

func (w *rotatingLogWriter) pruneOldLogs(keep int) {
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		return
	}
	var rotated []string
	for _, e := range entries {
		name := e.Name()
		if name != w.base && strings.HasPrefix(name, "apiark.") && strings.HasSuffix(name, ".log") {
			rotated = append(rotated, name)
		}
	}
	if len(rotated) <= keep {
		return
	}
	// Lexical sort orders oldest timestamps first
	for i := 0; i < len(rotated)-keep; i++ {
		_ = os.Remove(filepath.Join(w.dir, rotated[i]))
	}
}

func writePanicCrashReport(apiarkDir string, rec any) {
	crashDir := filepath.Join(apiarkDir, "crash-reports")
	_ = os.MkdirAll(crashDir, 0o755)
	ts := time.Now().UTC().Format("20060102_150405")
	report := map[string]any{
		"timestamp":  time.Now().UTC().Format(time.RFC3339),
		"appVersion": apiarkVersion,
		"os":         runtime.GOOS,
		"arch":       runtime.GOARCH,
		"message":    fmt.Sprintf("%v", rec),
		"stack":      string(debug.Stack()),
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(crashDir, fmt.Sprintf("crash_%s.json", ts)), data, 0o644)
}

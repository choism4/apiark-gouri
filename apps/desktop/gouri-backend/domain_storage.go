package main

import (
	"archive/zip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ── Greet & Window ──

type GreetArgs struct {
	Name string `json:"name"`
}

func (b *MigratedBackend) Greet(_ context.Context, args GreetArgs) (string, error) {
	return fmt.Sprintf("Hello, %s! Welcome to ApiArk.", args.Name), nil
}

func (b *MigratedBackend) OpenNewWindow(_ context.Context) (string, error) {
	label := "window-" + newUUID()
	if b.newWindowFn != nil {
		if err := b.newWindowFn(label); err != nil {
			return "", fmt.Errorf("failed to create window: %w", err)
		}
	}
	return label, nil
}

// ── Settings ──

func loadSettingsFile(path string) AppSettings {
	def := defaultAppSettings()
	data, err := os.ReadFile(path)
	if err != nil {
		return def
	}
	if err := json.Unmarshal(data, &def); err != nil {
		return defaultAppSettings()
	}
	if def.Theme == "" {
		def.Theme = "dark"
	}
	if def.AccentColor == "" {
		def.AccentColor = "indigo"
	}
	if def.TimeoutMs == 0 {
		def.TimeoutMs = 30000
	}
	if def.SidebarWidth == 0 {
		def.SidebarWidth = 256
	}
	if def.UpdateChannel == "" {
		def.UpdateChannel = "stable"
	}
	if def.PanelRatio == 0 {
		def.PanelRatio = 0.5
	}
	if def.Layout == "" {
		def.Layout = "horizontal"
	}
	return def
}

func (b *MigratedBackend) GetSettings(_ context.Context) (AppSettings, error) {
	b.settingsMu.Lock()
	defer b.settingsMu.Unlock()
	return b.settings, nil
}

type UpdateSettingsArgs struct {
	Patch map[string]any `json:"patch"`
}

func (b *MigratedBackend) UpdateSettings(_ context.Context, args UpdateSettingsArgs) (AppSettings, error) {
	b.settingsMu.Lock()
	defer b.settingsMu.Unlock()

	curBytes, err := json.Marshal(b.settings)
	if err != nil {
		return AppSettings{}, err
	}
	var merged map[string]any
	if err := json.Unmarshal(curBytes, &merged); err != nil {
		return AppSettings{}, err
	}
	for k, v := range args.Patch {
		merged[k] = v
	}
	outBytes, err := jsonMarshalPretty(merged)
	if err != nil {
		return AppSettings{}, err
	}
	var next AppSettings
	if err := json.Unmarshal(outBytes, &next); err != nil {
		return AppSettings{}, err
	}
	if err := atomicWriteFile(filepath.Join(b.apiarkDir, "settings.json"), outBytes, 0o644); err != nil {
		return AppSettings{}, err
	}
	b.settings = next
	return next, nil
}

// ── Persisted State ──

func (b *MigratedBackend) LoadPersistedState(_ context.Context) (PersistedState, error) {
	state := PersistedState{
		Tabs:        make([]PersistedTab, 0),
		Collections: make([]string, 0),
	}
	data, err := os.ReadFile(filepath.Join(b.apiarkDir, "state.json"))
	if err != nil {
		return state, nil
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return PersistedState{Tabs: make([]PersistedTab, 0), Collections: make([]string, 0)}, nil
	}
	if state.Tabs == nil {
		state.Tabs = make([]PersistedTab, 0)
	}
	return state, nil
}

type SavePersistedStateArgs struct {
	State PersistedState `json:"state"`
}

func (b *MigratedBackend) SavePersistedState(_ context.Context, args SavePersistedStateArgs) error {
	if args.State.Tabs == nil {
		args.State.Tabs = make([]PersistedTab, 0)
	}
	data, err := jsonMarshalPretty(args.State)
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(b.apiarkDir, "state.json"), data, 0o644)
}

// ── Environments & .env ──

type LoadEnvironmentsArgs struct {
	CollectionPath string `json:"collectionPath"`
}

type SaveEnvironmentArgs struct {
	CollectionPath string          `json:"collectionPath"`
	Env            EnvironmentData `json:"env"`
	Scope          *string         `json:"scope"`
}

type GetResolvedVariablesArgs struct {
	CollectionPath  string `json:"collectionPath"`
	EnvironmentName string `json:"environmentName"`
}

type LoadRootDotenvArgs struct {
	CollectionPath string `json:"collectionPath"`
}

func (b *MigratedBackend) LoadEnvironments(_ context.Context, args LoadEnvironmentsArgs) ([]EnvironmentData, error) {
	envs := make([]EnvironmentData, 0)
	readDir := func(dir string, scope string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
				continue
			}
			data, rErr := os.ReadFile(filepath.Join(dir, name))
			if rErr != nil {
				continue
			}
			var env EnvironmentData
			if yaml.Unmarshal(data, &env) != nil {
				continue
			}
			if env.Name == "" {
				env.Name = strings.TrimSuffix(name, filepath.Ext(name))
			}
			if env.Variables == nil {
				env.Variables = make(map[string]string)
			}
			if env.Secrets == nil {
				env.Secrets = make([]string, 0)
			}
			sc := scope
			env.Scope = &sc
			envs = append(envs, env)
		}
	}

	readDir(filepath.Join(args.CollectionPath, ".apiark", "environments"), "shared")
	readDir(filepath.Join(b.apiarkDir, "environments", sanitizeSlug(args.CollectionPath)), "personal")

	sort.Slice(envs, func(i, j int) bool {
		return strings.ToLower(envs[i].Name) < strings.ToLower(envs[j].Name)
	})
	return envs, nil
}

func (b *MigratedBackend) SaveEnvironment(_ context.Context, args SaveEnvironmentArgs) error {
	scope := "shared"
	if args.Scope != nil && *args.Scope != "" {
		scope = *args.Scope
	} else if args.Env.Scope != nil && *args.Env.Scope != "" {
		scope = *args.Env.Scope
	}
	var dir string
	if scope == "personal" {
		dir = filepath.Join(b.apiarkDir, "environments", sanitizeSlug(args.CollectionPath))
	} else {
		dir = filepath.Join(args.CollectionPath, ".apiark", "environments")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	slug := sanitizeSlug(args.Env.Name)
	if slug == "" {
		slug = "default"
	}
	envCopy := args.Env
	envCopy.Scope = nil
	if envCopy.Variables == nil {
		envCopy.Variables = make(map[string]string)
	}
	data, err := yaml.Marshal(envCopy)
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(dir, slug+".yaml"), data, 0o644)
}

func parseDotenvFile(path string) map[string]string {
	out := make(map[string]string)
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:idx])
		v := strings.TrimSpace(line[idx+1:])
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out
}

func (b *MigratedBackend) LoadRootDotenv(_ context.Context, args LoadRootDotenvArgs) (map[string]string, error) {
	out := parseDotenvFile(filepath.Join(args.CollectionPath, ".env"))
	for k, v := range parseDotenvFile(filepath.Join(args.CollectionPath, ".env.local")) {
		out[k] = v
	}
	return out, nil
}

func (b *MigratedBackend) GetResolvedVariables(ctx context.Context, args GetResolvedVariablesArgs) (map[string]string, error) {
	resolved := make(map[string]string)
	// 1. Root .env
	rootEnv, _ := b.LoadRootDotenv(ctx, LoadRootDotenvArgs{CollectionPath: args.CollectionPath})
	for k, v := range rootEnv {
		resolved[k] = v
	}
	// 2. .apiark/.env
	for k, v := range parseDotenvFile(filepath.Join(args.CollectionPath, ".apiark", ".env")) {
		resolved[k] = v
	}
	// 3. Selected environment variables
	envs, _ := b.LoadEnvironments(ctx, LoadEnvironmentsArgs{CollectionPath: args.CollectionPath})
	for _, e := range envs {
		if strings.EqualFold(e.Name, args.EnvironmentName) {
			for k, v := range e.Variables {
				resolved[k] = v
			}
			break
		}
	}
	return resolved, nil
}

// ── History ──

func (b *MigratedBackend) historyFilePath() string {
	return filepath.Join(b.apiarkDir, "history.json")
}

func (b *MigratedBackend) loadHistoryFromDisk() {
	b.historyMu.Lock()
	defer b.historyMu.Unlock()
	b.history = make([]HistoryEntry, 0)
	data, err := os.ReadFile(b.historyFilePath())
	if err != nil {
		return
	}
	var entries []HistoryEntry
	if json.Unmarshal(data, &entries) == nil {
		b.history = entries
		for _, e := range entries {
			if e.ID >= b.nextHist {
				b.nextHist = e.ID
			}
		}
	}
}

func (b *MigratedBackend) saveHistoryLocked() {
	if len(b.history) > 1000 {
		b.history = b.history[:1000]
	}
	if data, err := json.Marshal(b.history); err == nil {
		_ = atomicWriteFile(b.historyFilePath(), data, 0o644)
	}
}

func (b *MigratedBackend) recordHistory(entry HistoryEntry) {
	b.historyMu.Lock()
	defer b.historyMu.Unlock()
	b.nextHist++
	entry.ID = b.nextHist
	b.history = append([]HistoryEntry{entry}, b.history...)
	b.saveHistoryLocked()
}

type GetHistoryArgs struct {
	Limit  *int `json:"limit"`
	Offset *int `json:"offset"`
}

func (b *MigratedBackend) GetHistory(_ context.Context, args GetHistoryArgs) ([]HistoryEntry, error) {
	b.historyMu.Lock()
	defer b.historyMu.Unlock()
	limit := 100
	if args.Limit != nil && *args.Limit > 0 {
		limit = *args.Limit
	}
	offset := 0
	if args.Offset != nil && *args.Offset > 0 {
		offset = *args.Offset
	}
	if offset >= len(b.history) {
		return make([]HistoryEntry, 0), nil
	}
	end := offset + limit
	if end > len(b.history) {
		end = len(b.history)
	}
	out := make([]HistoryEntry, end-offset)
	copy(out, b.history[offset:end])
	return out, nil
}

type SearchHistoryArgs struct {
	Query string `json:"query"`
}

func (b *MigratedBackend) SearchHistory(_ context.Context, args SearchHistoryArgs) ([]HistoryEntry, error) {
	b.historyMu.Lock()
	defer b.historyMu.Unlock()
	q := strings.ToLower(strings.TrimSpace(args.Query))
	out := make([]HistoryEntry, 0)
	for _, e := range b.history {
		if q == "" || strings.Contains(strings.ToLower(e.URL), q) ||
			strings.Contains(strings.ToLower(e.Method), q) ||
			(e.RequestName != nil && strings.Contains(strings.ToLower(*e.RequestName), q)) {
			out = append(out, e)
		}
	}
	return out, nil
}

func (b *MigratedBackend) ClearHistory(_ context.Context) error {
	b.historyMu.Lock()
	defer b.historyMu.Unlock()
	b.history = make([]HistoryEntry, 0)
	b.saveHistoryLocked()
	return nil
}

type DeleteHistoryEntryArgs struct {
	ID int64 `json:"id"`
}

func (b *MigratedBackend) DeleteHistoryEntry(_ context.Context, args DeleteHistoryEntryArgs) error {
	b.historyMu.Lock()
	defer b.historyMu.Unlock()
	filtered := make([]HistoryEntry, 0, len(b.history))
	for _, e := range b.history {
		if e.ID != args.ID {
			filtered = append(filtered, e)
		}
	}
	b.history = filtered
	b.saveHistoryLocked()
	return nil
}

// ── Audit Log ──

func (b *MigratedBackend) auditFilePath() string {
	return filepath.Join(b.apiarkDir, "audit.json")
}

func (b *MigratedBackend) loadAuditFromDisk() {
	b.auditMu.Lock()
	defer b.auditMu.Unlock()
	b.auditLogs = make([]AuditEntry, 0)
	data, err := os.ReadFile(b.auditFilePath())
	if err != nil {
		return
	}
	var entries []AuditEntry
	if json.Unmarshal(data, &entries) == nil {
		b.auditLogs = entries
		for _, e := range entries {
			if e.ID >= b.nextAudit {
				b.nextAudit = e.ID
			}
		}
	}
}

func (b *MigratedBackend) saveAuditLocked() {
	if len(b.auditLogs) > 2000 {
		b.auditLogs = b.auditLogs[:2000]
	}
	if data, err := json.Marshal(b.auditLogs); err == nil {
		_ = atomicWriteFile(b.auditFilePath(), data, 0o644)
	}
}

type AuditGetLogsArgs struct {
	Limit  *int `json:"limit"`
	Offset *int `json:"offset"`
}

func (b *MigratedBackend) AuditGetLogs(_ context.Context, args AuditGetLogsArgs) ([]AuditEntry, error) {
	b.auditMu.Lock()
	defer b.auditMu.Unlock()
	limit := 100
	if args.Limit != nil && *args.Limit > 0 {
		limit = *args.Limit
	}
	offset := 0
	if args.Offset != nil && *args.Offset > 0 {
		offset = *args.Offset
	}
	if offset >= len(b.auditLogs) {
		return make([]AuditEntry, 0), nil
	}
	end := offset + limit
	if end > len(b.auditLogs) {
		end = len(b.auditLogs)
	}
	out := make([]AuditEntry, end-offset)
	copy(out, b.auditLogs[offset:end])
	return out, nil
}

func (b *MigratedBackend) AuditClear(_ context.Context) error {
	b.auditMu.Lock()
	defer b.auditMu.Unlock()
	b.auditLogs = make([]AuditEntry, 0)
	b.saveAuditLocked()
	return nil
}

type AuditLogActionArgs struct {
	Action string  `json:"action"`
	Target string  `json:"target"`
	Detail *string `json:"detail"`
}

func (b *MigratedBackend) AuditLogAction(_ context.Context, args AuditLogActionArgs) error {
	b.auditMu.Lock()
	defer b.auditMu.Unlock()
	b.nextAudit++
	det := ""
	if args.Detail != nil {
		det = *args.Detail
	}
	b.auditLogs = append([]AuditEntry{{
		ID:        b.nextAudit,
		Action:    args.Action,
		Target:    args.Target,
		Detail:    det,
		Timestamp: utcNowRFC3339(),
	}}, b.auditLogs...)
	b.saveAuditLocked()
	return nil
}

// ── Cookie Jar ──

func (b *MigratedBackend) storeCookie(collectionPath string, entry CookieJarEntry) {
	b.cookieMu.Lock()
	defer b.cookieMu.Unlock()
	list := b.cookies[collectionPath]
	for i := range list {
		if list[i].Name == entry.Name && list[i].Domain == entry.Domain && list[i].Path == entry.Path {
			list[i] = entry
			b.cookies[collectionPath] = list
			return
		}
	}
	b.cookies[collectionPath] = append(list, entry)
}

func (b *MigratedBackend) matchingCookies(collectionPath string, u *url.URL) []CookieJarEntry {
	b.cookieMu.Lock()
	defer b.cookieMu.Unlock()
	host := strings.ToLower(u.Hostname())
	out := make([]CookieJarEntry, 0)
	for _, c := range b.cookies[collectionPath] {
		dom := strings.TrimPrefix(strings.ToLower(c.Domain), ".")
		if host == dom || strings.HasSuffix(host, "."+dom) {
			if c.Path == "" || strings.HasPrefix(u.Path, c.Path) {
				out = append(out, c)
			}
		}
	}
	return out
}

type GetCookieJarArgs struct {
	CollectionPath string `json:"collectionPath"`
}

func (b *MigratedBackend) GetCookieJar(_ context.Context, args GetCookieJarArgs) ([]CookieJarEntry, error) {
	b.cookieMu.Lock()
	defer b.cookieMu.Unlock()
	list := b.cookies[args.CollectionPath]
	out := make([]CookieJarEntry, len(list))
	copy(out, list)
	return out, nil
}

type DeleteCookieArgs struct {
	CollectionPath string `json:"collectionPath"`
	Name           string `json:"name"`
	Domain         string `json:"domain"`
}

func (b *MigratedBackend) DeleteCookie(_ context.Context, args DeleteCookieArgs) error {
	b.cookieMu.Lock()
	defer b.cookieMu.Unlock()
	list := b.cookies[args.CollectionPath]
	out := make([]CookieJarEntry, 0, len(list))
	for _, c := range list {
		if !(c.Name == args.Name && c.Domain == args.Domain) {
			out = append(out, c)
		}
	}
	b.cookies[args.CollectionPath] = out
	return nil
}

type ClearCookieJarArgs struct {
	CollectionPath string `json:"collectionPath"`
}

func (b *MigratedBackend) ClearCookieJar(_ context.Context, args ClearCookieJarArgs) error {
	b.cookieMu.Lock()
	defer b.cookieMu.Unlock()
	delete(b.cookies, args.CollectionPath)
	return nil
}

// ── License ──

func freeLicenseStatus() LicenseStatus {
	return LicenseStatus{
		Tier:        "free",
		Email:       nil,
		ExpiresAt:   nil,
		Seats:       nil,
		GracePeriod: false,
		Valid:       true,
	}
}

func loadLicenseStatusFile(path string) LicenseStatus {
	raw, err := os.ReadFile(path)
	if err != nil {
		return freeLicenseStatus()
	}
	tok := strings.TrimSpace(string(raw))
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return freeLicenseStatus()
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return freeLicenseStatus()
	}
	var claims struct {
		Tier  string  `json:"tier"`
		Email string  `json:"email"`
		Seats *uint32 `json:"seats"`
		Exp   int64   `json:"exp"`
	}
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return freeLicenseStatus()
	}
	now := time.Now().Unix()
	expired := now > claims.Exp
	inGrace := expired && now < claims.Exp+14*86400
	valid := !expired || inGrace
	tier := "free"
	if valid && claims.Tier != "" {
		tier = claims.Tier
	}
	expStr := time.Unix(claims.Exp, 0).UTC().Format(time.RFC3339)
	return LicenseStatus{
		Tier:        tier,
		Email:       &claims.Email,
		ExpiresAt:   &expStr,
		Seats:       claims.Seats,
		GracePeriod: inGrace,
		Valid:       valid,
	}
}

func (b *MigratedBackend) GetLicenseStatus(_ context.Context) (LicenseStatus, error) {
	b.licenseMu.Lock()
	defer b.licenseMu.Unlock()
	return b.license, nil
}

type ActivateLicenseArgs struct {
	Key string `json:"key"`
}

func (b *MigratedBackend) ActivateLicense(_ context.Context, args ActivateLicenseArgs) (LicenseStatus, error) {
	licPath := filepath.Join(b.apiarkDir, "license.key")
	if err := atomicWriteFile(licPath, []byte(strings.TrimSpace(args.Key)), 0o600); err != nil {
		return LicenseStatus{}, err
	}
	status := loadLicenseStatusFile(licPath)
	if !status.Valid && status.Email == nil {
		_ = os.Remove(licPath)
		return LicenseStatus{}, fmt.Errorf("invalid license key")
	}
	b.licenseMu.Lock()
	b.license = status
	b.licenseMu.Unlock()
	return status, nil
}

func (b *MigratedBackend) DeactivateLicense(_ context.Context) (LicenseStatus, error) {
	_ = os.Remove(filepath.Join(b.apiarkDir, "license.key"))
	free := freeLicenseStatus()
	b.licenseMu.Lock()
	b.license = free
	b.licenseMu.Unlock()
	return free, nil
}

// ── Backup Export/Import ──

type ExportAppStateArgs struct {
	OutputPath     string `json:"outputPath"`
	IncludeHistory bool   `json:"includeHistory"`
}

func (b *MigratedBackend) ExportAppState(_ context.Context, args ExportAppStateArgs) (ExportSummary, error) {
	if err := os.MkdirAll(filepath.Dir(args.OutputPath), 0o755); err != nil {
		return ExportSummary{}, err
	}
	f, err := os.Create(args.OutputPath)
	if err != nil {
		return ExportSummary{}, err
	}
	defer f.Close()

	zw := zip.NewWriter(f)
	defer zw.Close()

	included := make([]string, 0)
	addIfExists := func(name string) {
		p := filepath.Join(b.apiarkDir, name)
		data, rErr := os.ReadFile(p)
		if rErr != nil {
			return
		}
		if w, wErr := zw.Create(name); wErr == nil {
			_, _ = w.Write(data)
			included = append(included, name)
		}
	}
	addIfExists("settings.json")
	addIfExists("state.json")
	if args.IncludeHistory {
		addIfExists("history.json")
		addIfExists("data.db")
	}
	return ExportSummary{Path: args.OutputPath, FilesIncluded: included}, nil
}

type ImportAppStateArgs struct {
	ZipPath string `json:"zipPath"`
}

func (b *MigratedBackend) ImportAppState(_ context.Context, args ImportAppStateArgs) (ImportSummary, error) {
	zr, err := zip.OpenReader(args.ZipPath)
	if err != nil {
		return ImportSummary{}, fmt.Errorf("invalid backup zip: %w", err)
	}
	defer zr.Close()

	restored := make([]string, 0)
	var histSummary *string
	for _, zf := range zr.File {
		rc, oErr := zf.Open()
		if oErr != nil {
			continue
		}
		data, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil {
			continue
		}
		switch zf.Name {
		case "settings.json", "state.json", "data.db":
			_ = atomicWriteFile(filepath.Join(b.apiarkDir, zf.Name), data, 0o644)
			restored = append(restored, zf.Name)
			if zf.Name == "settings.json" {
				b.settingsMu.Lock()
				b.settings = loadSettingsFile(filepath.Join(b.apiarkDir, "settings.json"))
				b.settingsMu.Unlock()
			}
		case "history.json":
			_ = atomicWriteFile(b.historyFilePath(), data, 0o644)
			b.loadHistoryFromDisk()
			b.historyMu.Lock()
			s := fmt.Sprintf("%d entries", len(b.history))
			b.historyMu.Unlock()
			histSummary = &s
			restored = append(restored, zf.Name)
		}
	}
	return ImportSummary{FilesRestored: restored, HistoryEntries: histSummary}, nil
}

// ── Updater / Rollback ──

func (b *MigratedBackend) backupsDir() string {
	return filepath.Join(b.apiarkDir, "backups")
}

func (b *MigratedBackend) ListRollbackVersions(_ context.Context) ([]string, error) {
	out := make([]string, 0)
	entries, err := os.ReadDir(b.backupsDir())
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "apiark-") {
			out = append(out, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(out)))
	if len(out) > 3 {
		out = out[:3]
	}
	return out, nil
}

func (b *MigratedBackend) BackupCurrentBinary(_ context.Context) (string, error) {
	if err := os.MkdirAll(b.backupsDir(), 0o755); err != nil {
		return "", err
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("apiark-%s-%s", apiarkVersion, time.Now().UTC().Format("20060102_150405"))
	dest := filepath.Join(b.backupsDir(), name)
	if err := os.WriteFile(dest, data, 0o755); err != nil {
		return "", err
	}
	// Prune older than 3
	entries, _ := os.ReadDir(b.backupsDir())
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "apiark-") {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for i := 3; i < len(names); i++ {
		_ = os.Remove(filepath.Join(b.backupsDir(), names[i]))
	}
	return dest, nil
}

func (b *MigratedBackend) ClearBackups(_ context.Context) error {
	if err := os.RemoveAll(b.backupsDir()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (b *MigratedBackend) GetInstallType(_ context.Context) (string, error) {
	switch runtime.GOOS {
	case "darwin":
		return "app", nil
	case "windows":
		return "windows", nil
	default:
		if os.Getenv("APPIMAGE") != "" {
			return "appimage", nil
		}
		return "unknown", nil
	}
}

package main

import (
	"archive/zip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/fnv"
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

// ── History (SQLite data.db) ──

func (b *MigratedBackend) recordHistory(entry HistoryEntry) {
	if b.historyDB == nil {
		return
	}
	_, _ = b.historyDB.Insert(entry)
}

type GetHistoryArgs struct {
	Limit  *int `json:"limit"`
	Offset *int `json:"offset"`
}

func (b *MigratedBackend) GetHistory(_ context.Context, args GetHistoryArgs) ([]HistoryEntry, error) {
	limit := 100
	if args.Limit != nil && *args.Limit > 0 {
		limit = *args.Limit
	}
	offset := 0
	if args.Offset != nil && *args.Offset > 0 {
		offset = *args.Offset
	}
	if b.historyDB == nil {
		return make([]HistoryEntry, 0), nil
	}
	return b.historyDB.List(limit, offset)
}

type SearchHistoryArgs struct {
	Query string `json:"query"`
}

func (b *MigratedBackend) SearchHistory(_ context.Context, args SearchHistoryArgs) ([]HistoryEntry, error) {
	if b.historyDB == nil {
		return make([]HistoryEntry, 0), nil
	}
	return b.historyDB.Search(strings.TrimSpace(args.Query), 100)
}

func (b *MigratedBackend) ClearHistory(_ context.Context) error {
	if b.historyDB == nil {
		return nil
	}
	return b.historyDB.Clear()
}

type DeleteHistoryEntryArgs struct {
	ID int64 `json:"id"`
}

func (b *MigratedBackend) DeleteHistoryEntry(_ context.Context, args DeleteHistoryEntryArgs) error {
	if b.historyDB == nil {
		return nil
	}
	return b.historyDB.Delete(args.ID)
}

// ── Audit Log (SQLite audit.db) ──

type AuditGetLogsArgs struct {
	Limit  *int `json:"limit"`
	Offset *int `json:"offset"`
}

func (b *MigratedBackend) AuditGetLogs(_ context.Context, args AuditGetLogsArgs) ([]AuditEntry, error) {
	limit := 100
	if args.Limit != nil && *args.Limit > 0 {
		limit = *args.Limit
	}
	offset := 0
	if args.Offset != nil && *args.Offset > 0 {
		offset = *args.Offset
	}
	if b.auditDB == nil {
		return make([]AuditEntry, 0), nil
	}
	return b.auditDB.List(limit, offset)
}

func (b *MigratedBackend) AuditClear(_ context.Context) error {
	if b.auditDB == nil {
		return nil
	}
	return b.auditDB.Clear()
}

type AuditLogActionArgs struct {
	Action string  `json:"action"`
	Target string  `json:"target"`
	Detail *string `json:"detail"`
}

func (b *MigratedBackend) AuditLogAction(_ context.Context, args AuditLogActionArgs) error {
	if b.auditDB == nil {
		return nil
	}
	det := ""
	if args.Detail != nil {
		det = *args.Detail
	}
	_, err := b.auditDB.Insert(args.Action, args.Target, det, utcNowRFC3339())
	return err
}

// ── Cookie Jar (with optional disk persistence) ──

func (b *MigratedBackend) cookieFilePath(collectionPath string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(collectionPath))
	return filepath.Join(b.apiarkDir, "cookies", fmt.Sprintf("%016x.json", h.Sum64()))
}

func (b *MigratedBackend) loadCookiesFromDiskIfUnloaded(collectionPath string) {
	if collectionPath == "" {
		return
	}
	b.cookieMu.Lock()
	_, exists := b.cookies[collectionPath]
	b.cookieMu.Unlock()
	if exists {
		return
	}
	data, err := os.ReadFile(b.cookieFilePath(collectionPath))
	if err != nil {
		return
	}
	var loaded []CookieJarEntry
	if json.Unmarshal(data, &loaded) == nil {
		b.cookieMu.Lock()
		if _, stillMissing := b.cookies[collectionPath]; !stillMissing {
			b.cookies[collectionPath] = loaded
		}
		b.cookieMu.Unlock()
	}
}

func (b *MigratedBackend) saveCookiesToDisk(collectionPath string) error {
	if collectionPath == "" {
		return nil
	}
	b.cookieMu.Lock()
	list := append([]CookieJarEntry(nil), b.cookies[collectionPath]...)
	b.cookieMu.Unlock()
	data, err := jsonMarshalPretty(list)
	if err != nil {
		return err
	}
	return atomicWriteFile(b.cookieFilePath(collectionPath), data, 0o600)
}

func (b *MigratedBackend) storeCookie(collectionPath string, entry CookieJarEntry, persist bool) {
	b.loadCookiesFromDiskIfUnloaded(collectionPath)
	b.cookieMu.Lock()
	list := b.cookies[collectionPath]
	replaced := false
	for i := range list {
		if list[i].Name == entry.Name && list[i].Domain == entry.Domain && list[i].Path == entry.Path {
			list[i] = entry
			b.cookies[collectionPath] = list
			replaced = true
			break
		}
	}
	if !replaced {
		b.cookies[collectionPath] = append(list, entry)
	}
	b.cookieMu.Unlock()
	if persist {
		_ = b.saveCookiesToDisk(collectionPath)
	}
}

func (b *MigratedBackend) matchingCookies(collectionPath string, u *url.URL) []CookieJarEntry {
	b.loadCookiesFromDiskIfUnloaded(collectionPath)
	b.cookieMu.Lock()
	defer b.cookieMu.Unlock()
	host := strings.ToLower(u.Hostname())
	reqPath := u.Path
	if reqPath == "" {
		reqPath = "/"
	}
	out := make([]CookieJarEntry, 0)
	for _, c := range b.cookies[collectionPath] {
		dom := strings.TrimPrefix(strings.ToLower(c.Domain), ".")
		if host == dom || strings.HasSuffix(host, "."+dom) {
			if c.Path == "" || strings.HasPrefix(reqPath, c.Path) {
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
	b.loadCookiesFromDiskIfUnloaded(args.CollectionPath)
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
	b.loadCookiesFromDiskIfUnloaded(args.CollectionPath)
	b.cookieMu.Lock()
	list := b.cookies[args.CollectionPath]
	out := make([]CookieJarEntry, 0, len(list))
	for _, c := range list {
		if !(c.Name == args.Name && c.Domain == args.Domain) {
			out = append(out, c)
		}
	}
	b.cookies[args.CollectionPath] = out
	b.cookieMu.Unlock()
	if _, err := os.Stat(b.cookieFilePath(args.CollectionPath)); err == nil {
		_ = b.saveCookiesToDisk(args.CollectionPath)
	}
	return nil
}

type ClearCookieJarArgs struct {
	CollectionPath string `json:"collectionPath"`
}

func (b *MigratedBackend) ClearCookieJar(_ context.Context, args ClearCookieJarArgs) error {
	b.cookieMu.Lock()
	delete(b.cookies, args.CollectionPath)
	b.cookieMu.Unlock()
	_ = os.Remove(b.cookieFilePath(args.CollectionPath))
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
		if b.historyDB != nil {
			_ = b.historyDB.Checkpoint()
		}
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
		case "settings.json", "state.json":
			_ = atomicWriteFile(filepath.Join(b.apiarkDir, zf.Name), data, 0o644)
			restored = append(restored, zf.Name)
			if zf.Name == "settings.json" {
				b.settingsMu.Lock()
				b.settings = loadSettingsFile(filepath.Join(b.apiarkDir, "settings.json"))
				b.settingsMu.Unlock()
			}
		case "data.db":
			dbPath := filepath.Join(b.apiarkDir, "data.db")
			if b.historyDB != nil {
				_ = b.historyDB.Close()
			}
			_ = os.Remove(dbPath + "-wal")
			_ = os.Remove(dbPath + "-shm")
			if err := atomicWriteFile(dbPath, data, 0o644); err == nil {
				if hdb, oErr := openHistoryDB(dbPath); oErr == nil {
					b.historyDB = hdb
					if entries, lErr := hdb.List(10000, 0); lErr == nil {
						s := fmt.Sprintf("%d entries", len(entries))
						histSummary = &s
					}
				}
				restored = append(restored, "data.db")
			}
		case "history.json":
			var entries []HistoryEntry
			if json.Unmarshal(data, &entries) == nil && b.historyDB != nil {
				for _, e := range entries {
					e.RequestJSON = redactSecrets(e.RequestJSON)
					_, _ = b.historyDB.Insert(e)
				}
				s := fmt.Sprintf("%d entries", len(entries))
				histSummary = &s
			}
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

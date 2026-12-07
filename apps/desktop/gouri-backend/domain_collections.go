package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const currentCollectionVersion uint32 = 1

type OpenCollectionArgs struct {
	Path string `json:"path"`
}

type ReadRequestFileArgs struct {
	Path string `json:"path"`
}

type SaveRequestFileArgs struct {
	Path    string      `json:"path"`
	Request RequestFile `json:"request"`
}

type CreateRequestArgs struct {
	Dir      string `json:"dir"`
	Filename string `json:"filename"`
	Name     string `json:"name"`
	Method   string `json:"method"`
	URL      string `json:"url"`
}

type CreateFolderArgs struct {
	Parent string `json:"parent"`
	Name   string `json:"name"`
}

type DeleteItemArgs struct {
	Path           string `json:"path"`
	CollectionName string `json:"collectionName"`
}

type RenameItemArgs struct {
	Path    string `json:"path"`
	NewName string `json:"newName"`
}

type SaveFolderOrderArgs struct {
	Dir   string   `json:"dir"`
	Order []string `json:"order"`
}

type CreateCollectionArgs struct {
	ParentDir string `json:"parentDir"`
	Name      string `json:"name"`
}

type GetCollectionDefaultsArgs struct {
	CollectionPath string `json:"collectionPath"`
}

type UpdateCollectionDefaultsArgs struct {
	CollectionPath string             `json:"collectionPath"`
	Defaults       CollectionDefaults `json:"defaults"`
}

type CheckCollectionVersionArgs struct {
	CollectionPath string `json:"collectionPath"`
}

type MigrateCollectionArgs struct {
	CollectionPath string `json:"collectionPath"`
}

type RestoreFromTrashArgs struct {
	TrashPath string `json:"trashPath"`
	RestoreTo string `json:"restoreTo"`
}

type WatchCollectionArgs struct {
	CollectionPath string `json:"collectionPath"`
}

type UnwatchCollectionArgs struct {
	CollectionPath string `json:"collectionPath"`
}

func loadCollectionConfigFile(collectionPath string) (CollectionConfig, error) {
	cfgPath := filepath.Join(collectionPath, ".apiark", "apiark.yaml")
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		// Fall back gracefully to directory name if not initialized yet
		if os.IsNotExist(err) {
			return CollectionConfig{
				Name:    filepath.Base(collectionPath),
				Version: currentCollectionVersion,
				Defaults: CollectionDefaults{
					SendCookies:  true,
					StoreCookies: true,
				},
			}, nil
		}
		return CollectionConfig{}, fmt.Errorf("failed to read collection config: %w", err)
	}
	var cfg CollectionConfig
	cfg.Defaults.SendCookies = true
	cfg.Defaults.StoreCookies = true
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return CollectionConfig{}, fmt.Errorf("failed to parse apiark.yaml: %w", err)
	}
	if cfg.Name == "" {
		cfg.Name = filepath.Base(collectionPath)
	}
	if cfg.Version == 0 {
		cfg.Version = currentCollectionVersion
	}
	return cfg, nil
}

func saveCollectionConfigFile(collectionPath string, cfg CollectionConfig) error {
	cfgPath := filepath.Join(collectionPath, ".apiark", "apiark.yaml")
	out, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	return atomicWriteFile(cfgPath, out, 0o644)
}

func (b *MigratedBackend) GetCollectionDefaults(_ context.Context, args GetCollectionDefaultsArgs) (CollectionDefaults, error) {
	cfg, err := loadCollectionConfigFile(args.CollectionPath)
	if err != nil {
		return CollectionDefaults{}, err
	}
	return cfg.Defaults, nil
}

func (b *MigratedBackend) UpdateCollectionDefaults(_ context.Context, args UpdateCollectionDefaultsArgs) error {
	cfg, err := loadCollectionConfigFile(args.CollectionPath)
	if err != nil {
		return err
	}
	cfg.Defaults = args.Defaults
	return saveCollectionConfigFile(args.CollectionPath, cfg)
}

func (b *MigratedBackend) OpenCollection(_ context.Context, args OpenCollectionArgs) (CollectionNode, error) {
	info, err := os.Stat(args.Path)
	if err != nil || !info.IsDir() {
		return CollectionNode{}, fmt.Errorf("collection directory not found: %s", args.Path)
	}
	cfg, err := loadCollectionConfigFile(args.Path)
	if err != nil {
		return CollectionNode{}, err
	}
	children, err := scanCollectionDir(args.Path)
	if err != nil {
		return CollectionNode{}, err
	}
	return CollectionNode{
		Type:     "collection",
		Name:     cfg.Name,
		Path:     args.Path,
		Children: children,
	}, nil
}

func scanCollectionDir(dir string) ([]CollectionNode, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	orderMap := make(map[string]int)
	if fcBytes, rErr := os.ReadFile(filepath.Join(dir, "_folder.yaml")); rErr == nil {
		var fc FolderConfig
		if yaml.Unmarshal(fcBytes, &fc) == nil {
			for i, name := range fc.Order {
				orderMap[name] = i
			}
		}
	}

	type namedNode struct {
		fileName string
		node     CollectionNode
	}
	items := make([]namedNode, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || name == "_folder.yaml" || name == "node_modules" {
			continue
		}
		fullPath := filepath.Join(dir, name)
		if entry.IsDir() {
			folderName := name
			if fcBytes, rErr := os.ReadFile(filepath.Join(fullPath, "_folder.yaml")); rErr == nil {
				var fc FolderConfig
				if yaml.Unmarshal(fcBytes, &fc) == nil && fc.Name != nil && *fc.Name != "" {
					folderName = *fc.Name
				}
			}
			children, _ := scanCollectionDir(fullPath)
			items = append(items, namedNode{
				fileName: name,
				node: CollectionNode{
					Type:     "folder",
					Name:     folderName,
					Path:     fullPath,
					Children: children,
				},
			})
		} else if strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml") {
			req, rErr := readRequestFromDisk(fullPath)
			if rErr != nil {
				continue
			}
			proto, isGql := detectProtocol(req)
			items = append(items, namedNode{
				fileName: name,
				node: CollectionNode{
					Type:      "request",
					Name:      req.Name,
					Method:    req.Method,
					Path:      fullPath,
					IsGraphql: isGql,
					Protocol:  proto,
				},
			})
		}
	}

	sort.Slice(items, func(i, j int) bool {
		oi, okI := orderMap[items[i].fileName]
		oj, okJ := orderMap[items[j].fileName]
		if okI && okJ {
			return oi < oj
		}
		if okI {
			return true
		}
		if okJ {
			return false
		}
		// Folders before requests, then alphabetical
		if items[i].node.Type != items[j].node.Type {
			return items[i].node.Type == "folder"
		}
		return strings.ToLower(items[i].node.Name) < strings.ToLower(items[j].node.Name)
	})

	out := make([]CollectionNode, 0, len(items))
	for _, it := range items {
		out = append(out, it.node)
	}
	return out, nil
}

func detectProtocol(req RequestFile) (*string, bool) {
	if req.Protocol != nil && *req.Protocol != "" && *req.Protocol != "http" {
		p := *req.Protocol
		return &p, p == "graphql"
	}
	if strings.EqualFold(req.Method, "POST") && req.Body != nil && req.Body.Type == "json" {
		var m map[string]any
		if json.Unmarshal([]byte(req.Body.Content), &m) == nil {
			if _, hasQuery := m["query"]; hasQuery {
				g := "graphql"
				return &g, true
			}
		}
	}
	return nil, false
}

func readRequestFromDisk(path string) (RequestFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return RequestFile{}, fmt.Errorf("failed to read request file %s: %w", path, err)
	}
	var req RequestFile
	if err := yaml.Unmarshal(data, &req); err != nil {
		return RequestFile{}, fmt.Errorf("failed to parse YAML %s: %w", path, err)
	}
	if req.Name == "" {
		req.Name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	if req.Method == "" {
		req.Method = "GET"
	}
	if req.Headers == nil {
		req.Headers = make(map[string]string)
	}
	return req, nil
}

func writeRequestToDisk(path string, req RequestFile) error {
	data, err := yaml.Marshal(req)
	if err != nil {
		return fmt.Errorf("failed to serialize request YAML: %w", err)
	}
	return atomicWriteFile(path, data, 0o644)
}

func (b *MigratedBackend) ReadRequestFile(_ context.Context, args ReadRequestFileArgs) (RequestFile, error) {
	return readRequestFromDisk(args.Path)
}

func (b *MigratedBackend) SaveRequestFile(_ context.Context, args SaveRequestFileArgs) error {
	return writeRequestToDisk(args.Path, args.Request)
}

func (b *MigratedBackend) CreateRequest(_ context.Context, args CreateRequestArgs) (string, error) {
	fname := strings.TrimSpace(args.Filename)
	if fname == "" {
		fname = sanitizeSlug(args.Name)
	}
	if !strings.HasSuffix(fname, ".yaml") && !strings.HasSuffix(fname, ".yml") {
		fname += ".yaml"
	}
	method := strings.ToUpper(strings.TrimSpace(args.Method))
	if method == "" {
		method = "GET"
	}
	fullPath := filepath.Join(args.Dir, fname)
	req := RequestFile{
		Name:    args.Name,
		Method:  method,
		URL:     args.URL,
		Headers: make(map[string]string),
	}
	if err := writeRequestToDisk(fullPath, req); err != nil {
		return "", err
	}
	return fullPath, nil
}

func (b *MigratedBackend) CreateFolder(_ context.Context, args CreateFolderArgs) (string, error) {
	slug := sanitizeSlug(args.Name)
	if slug == "" {
		return "", fmt.Errorf("folder name cannot be empty")
	}
	fullPath := filepath.Join(args.Parent, slug)
	if err := os.MkdirAll(fullPath, 0o755); err != nil {
		return "", fmt.Errorf("failed to create folder: %w", err)
	}
	name := args.Name
	fc := FolderConfig{Name: &name}
	if data, err := yaml.Marshal(fc); err == nil {
		_ = atomicWriteFile(filepath.Join(fullPath, "_folder.yaml"), data, 0o644)
	}
	return fullPath, nil
}

func (b *MigratedBackend) SaveFolderOrder(_ context.Context, args SaveFolderOrderArgs) error {
	fcPath := filepath.Join(args.Dir, "_folder.yaml")
	var fc FolderConfig
	if data, err := os.ReadFile(fcPath); err == nil {
		_ = yaml.Unmarshal(data, &fc)
	}
	fc.Order = args.Order
	out, err := yaml.Marshal(fc)
	if err != nil {
		return err
	}
	return atomicWriteFile(fcPath, out, 0o644)
}

func (b *MigratedBackend) RenameItem(_ context.Context, args RenameItemArgs) (string, error) {
	info, err := os.Stat(args.Path)
	if err != nil {
		return "", fmt.Errorf("item not found: %w", err)
	}
	parent := filepath.Dir(args.Path)
	slug := sanitizeSlug(args.NewName)
	if slug == "" {
		return "", fmt.Errorf("new name cannot be empty")
	}
	if info.IsDir() {
		newPath := filepath.Join(parent, slug)
		if newPath != args.Path {
			if err := os.Rename(args.Path, newPath); err != nil {
				return "", err
			}
		}
		fcPath := filepath.Join(newPath, "_folder.yaml")
		var fc FolderConfig
		if data, rErr := os.ReadFile(fcPath); rErr == nil {
			_ = yaml.Unmarshal(data, &fc)
		}
		n := args.NewName
		fc.Name = &n
		if out, mErr := yaml.Marshal(fc); mErr == nil {
			_ = atomicWriteFile(fcPath, out, 0o644)
		}
		return newPath, nil
	}
	newPath := filepath.Join(parent, slug+".yaml")
	if req, rErr := readRequestFromDisk(args.Path); rErr == nil {
		req.Name = args.NewName
		if err := writeRequestToDisk(newPath, req); err != nil {
			return "", err
		}
		if newPath != args.Path {
			_ = os.Remove(args.Path)
		}
		return newPath, nil
	}
	if err := os.Rename(args.Path, newPath); err != nil {
		return "", err
	}
	return newPath, nil
}

func (b *MigratedBackend) trashDir() string {
	return filepath.Join(b.apiarkDir, "trash")
}

func (b *MigratedBackend) DeleteItem(_ context.Context, args DeleteItemArgs) (string, error) {
	info, err := os.Stat(args.Path)
	if err != nil {
		return "", fmt.Errorf("item not found: %w", err)
	}
	ts := time.Now().UTC().Format("20060102_150405")
	base := filepath.Base(args.Path)
	entryDir := filepath.Join(b.trashDir(), fmt.Sprintf("%s_%s_%s", ts, sanitizeSlug(args.CollectionName), base))
	if err := os.MkdirAll(entryDir, 0o755); err != nil {
		return "", err
	}
	dest := filepath.Join(entryDir, base)
	if err := os.Rename(args.Path, dest); err != nil {
		return "", fmt.Errorf("failed to move item to trash: %w", err)
	}
	meta := TrashItem{
		Name:           base,
		CollectionName: args.CollectionName,
		TrashPath:      dest,
		DeletedAt:      utcNowRFC3339(),
		IsFolder:       info.IsDir(),
	}
	if raw, mErr := jsonMarshalPretty(meta); mErr == nil {
		_ = os.WriteFile(filepath.Join(entryDir, ".meta.json"), raw, 0o644)
	}
	return dest, nil
}

func (b *MigratedBackend) ListTrash(_ context.Context) ([]TrashItem, error) {
	out := make([]TrashItem, 0)
	entries, err := os.ReadDir(b.trashDir())
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		metaPath := filepath.Join(b.trashDir(), entry.Name(), ".meta.json")
		if raw, rErr := os.ReadFile(metaPath); rErr == nil {
			var item TrashItem
			if json.Unmarshal(raw, &item) == nil {
				out = append(out, item)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeletedAt > out[j].DeletedAt })
	return out, nil
}

func (b *MigratedBackend) RestoreFromTrash(_ context.Context, args RestoreFromTrashArgs) error {
	if err := os.MkdirAll(filepath.Dir(args.RestoreTo), 0o755); err != nil {
		return err
	}
	if err := os.Rename(args.TrashPath, args.RestoreTo); err != nil {
		return fmt.Errorf("failed to restore from trash: %w", err)
	}
	_ = os.RemoveAll(filepath.Dir(args.TrashPath))
	return nil
}

func (b *MigratedBackend) EmptyTrash(_ context.Context) error {
	if err := os.RemoveAll(b.trashDir()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (b *MigratedBackend) CreateSampleCollection(_ context.Context) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("could not determine home directory: %w", err)
	}
	base := filepath.Join(home, "ApiArk", "getting-started")
	if _, err := os.Stat(filepath.Join(base, ".apiark", "apiark.yaml")); err == nil {
		return base, nil
	}
	apiarkDir := filepath.Join(base, ".apiark")
	envDir := filepath.Join(apiarkDir, "environments")
	basicsDir := filepath.Join(base, "basics")
	for _, d := range []string{apiarkDir, envDir, basicsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", err
		}
	}
	cfg := CollectionConfig{
		Name:    "Getting Started",
		Version: currentCollectionVersion,
		Defaults: CollectionDefaults{
			SendCookies:  true,
			StoreCookies: true,
		},
	}
	if err := saveCollectionConfigFile(base, cfg); err != nil {
		return "", err
	}
	_ = os.WriteFile(filepath.Join(envDir, "default.yaml"), []byte("name: Default\nvariables:\n  baseUrl: https://httpbin.org\n"), 0o644)
	_ = os.WriteFile(filepath.Join(apiarkDir, ".gitignore"), []byte(".env\n"), 0o644)
	_ = os.WriteFile(filepath.Join(base, ".gitignore"), []byte(".env\n.env.local\n"), 0o644)

	samples := map[string]string{
		"simple-get.yaml":   "name: Simple GET\nmethod: GET\nurl: \"{{baseUrl}}/get\"\ndescription: A basic GET request to httpbin.org\n",
		"post-json.yaml":    "name: POST JSON\nmethod: POST\nurl: \"{{baseUrl}}/post\"\ndescription: Send a JSON body to httpbin.org\nbody:\n  type: json\n  content: |\n    {\n      \"name\": \"ApiArk\",\n      \"version\": \"1.0\"\n    }\n",
		"with-auth.yaml":    "name: Bearer Auth\nmethod: GET\nurl: \"{{baseUrl}}/bearer\"\ndescription: GET request with Bearer token authentication\nauth:\n  type: bearer\n  token: my-secret-token\n",
		"query-params.yaml": "name: Query Parameters\nmethod: GET\nurl: \"{{baseUrl}}/get\"\ndescription: GET request with query parameters\nparams:\n  page: \"1\"\n  limit: \"10\"\n  search: hello\n",
	}
	for fname, content := range samples {
		if err := os.WriteFile(filepath.Join(basicsDir, fname), []byte(content), 0o644); err != nil {
			return "", err
		}
	}
	return base, nil
}

func (b *MigratedBackend) CreateCollection(_ context.Context, args CreateCollectionArgs) (string, error) {
	slug := sanitizeSlug(args.Name)
	if slug == "" {
		return "", fmt.Errorf("collection name cannot be empty")
	}
	base := filepath.Join(args.ParentDir, slug)
	if _, err := os.Stat(filepath.Join(base, ".apiark", "apiark.yaml")); err == nil {
		return "", fmt.Errorf("collection already exists at %s", base)
	}
	apiarkDir := filepath.Join(base, ".apiark")
	envDir := filepath.Join(apiarkDir, "environments")
	for _, d := range []string{apiarkDir, envDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", err
		}
	}
	cfg := CollectionConfig{
		Name:    strings.TrimSpace(args.Name),
		Version: currentCollectionVersion,
		Defaults: CollectionDefaults{
			SendCookies:  true,
			StoreCookies: true,
		},
	}
	if err := saveCollectionConfigFile(base, cfg); err != nil {
		return "", err
	}
	_ = os.WriteFile(filepath.Join(envDir, "default.yaml"), []byte("name: Default\nvariables:\n  baseUrl: http://localhost:3000\n"), 0o644)
	_ = os.WriteFile(filepath.Join(apiarkDir, ".gitignore"), []byte(".env\n"), 0o644)
	_ = os.WriteFile(filepath.Join(base, ".gitignore"), []byte(".env\n.env.local\n"), 0o644)
	return base, nil
}

func (b *MigratedBackend) CheckCollectionVersion(_ context.Context, args CheckCollectionVersionArgs) (VersionStatus, error) {
	cfg, err := loadCollectionConfigFile(args.CollectionPath)
	if err != nil {
		return VersionStatus{}, err
	}
	return VersionStatus{
		CollectionVersion: cfg.Version,
		CurrentVersion:    currentCollectionVersion,
		NeedsMigration:    cfg.Version < currentCollectionVersion,
		IsNewer:           cfg.Version > currentCollectionVersion,
	}, nil
}

func (b *MigratedBackend) MigrateCollection(_ context.Context, args MigrateCollectionArgs) (uint32, error) {
	cfg, err := loadCollectionConfigFile(args.CollectionPath)
	if err != nil {
		return 0, err
	}
	if cfg.Version >= currentCollectionVersion {
		return 0, nil
	}
	cfg.Version = currentCollectionVersion
	if err := saveCollectionConfigFile(args.CollectionPath, cfg); err != nil {
		return 0, err
	}
	return 1, nil
}

// ── Collection Watcher (pure Go polling mtime tracker) ──

func (b *MigratedBackend) WatchCollection(_ context.Context, args WatchCollectionArgs) error {
	b.watcherMu.Lock()
	defer b.watcherMu.Unlock()
	if _, exists := b.watchers[args.CollectionPath]; exists {
		return nil
	}
	stopCh := make(chan struct{})
	b.watchers[args.CollectionPath] = stopCh
	root := args.CollectionPath

	go func() {
		snapshot := snapshotDirTimes(root)
		ticker := time.NewTicker(1500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				next := snapshotDirTimes(root)
				for p, mod := range next {
					oldMod, existed := snapshot[p]
					if !existed {
						b.emit("watcher:file-changed", FileChangeEvent{Path: p, ChangeType: "created", CollectionPath: root})
					} else if !mod.Equal(oldMod) {
						b.emit("watcher:file-changed", FileChangeEvent{Path: p, ChangeType: "modified", CollectionPath: root})
					}
				}
				for p := range snapshot {
					if _, exists := next[p]; !exists {
						b.emit("watcher:file-changed", FileChangeEvent{Path: p, ChangeType: "deleted", CollectionPath: root})
					}
				}
				snapshot = next
			}
		}
	}()
	return nil
}

func (b *MigratedBackend) UnwatchCollection(_ context.Context, args UnwatchCollectionArgs) error {
	b.watcherMu.Lock()
	defer b.watcherMu.Unlock()
	if ch, ok := b.watchers[args.CollectionPath]; ok {
		close(ch)
		delete(b.watchers, args.CollectionPath)
	}
	return nil
}

func snapshotDirTimes(root string) map[string]time.Time {
	res := make(map[string]time.Time)
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && strings.HasPrefix(d.Name(), ".") && p != root {
			return filepath.SkipDir
		}
		if !d.IsDir() && (strings.HasSuffix(d.Name(), ".yaml") || strings.HasSuffix(d.Name(), ".yml")) {
			if info, iErr := d.Info(); iErr == nil {
				res[p] = info.ModTime()
			}
		}
		return nil
	})
	return res
}

func sanitizeSlug(name string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('-')
		}
	}
	return strings.Trim(sb.String(), "-")
}

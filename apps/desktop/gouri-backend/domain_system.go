package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// ── Git Commands ──

type GitCollectionArgs struct {
	CollectionPath string `json:"collectionPath"`
}

type GitPathsArgs struct {
	CollectionPath string   `json:"collectionPath"`
	Paths          []string `json:"paths"`
}

type GitCommitArgs struct {
	CollectionPath string `json:"collectionPath"`
	Message        string `json:"message"`
}

type GitDiffArgs struct {
	CollectionPath string  `json:"collectionPath"`
	FilePath       *string `json:"filePath"`
}

type GitLogArgs struct {
	CollectionPath string `json:"collectionPath"`
	Limit          *int   `json:"limit"`
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return strings.TrimSpace(string(out)), fmt.Errorf("git %s failed: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func (b *MigratedBackend) GitStatus(ctx context.Context, args GitCollectionArgs) (GitStatus, error) {
	if _, err := runGit(ctx, args.CollectionPath, "rev-parse", "--is-inside-work-tree"); err != nil {
		return GitStatus{IsRepo: false, Changes: make([]GitChange, 0)}, nil
	}
	branchOut, _ := runGit(ctx, args.CollectionPath, "rev-parse", "--abbrev-ref", "HEAD")
	branch := strings.TrimSpace(branchOut)

	ahead, behind := 0, 0
	if abOut, err := runGit(ctx, args.CollectionPath, "rev-list", "--left-right", "--count", "HEAD...@{upstream}"); err == nil {
		fields := strings.Fields(abOut)
		if len(fields) == 2 {
			ahead, _ = strconv.Atoi(fields[0])
			behind, _ = strconv.Atoi(fields[1])
		}
	}

	porcelain, _ := runGit(ctx, args.CollectionPath, "status", "--porcelain")
	changes := make([]GitChange, 0)
	for _, line := range strings.Split(porcelain, "\n") {
		if len(line) < 4 {
			continue
		}
		x, y := line[0], line[1]
		p := strings.TrimSpace(line[3:])
		if x != ' ' && x != '?' {
			changes = append(changes, GitChange{Path: p, Status: gitCodeToStatus(x), Staged: true})
		}
		if y != ' ' {
			st := gitCodeToStatus(y)
			if x == '?' && y == '?' {
				st = "untracked"
			}
			changes = append(changes, GitChange{Path: p, Status: st, Staged: false})
		}
	}
	return GitStatus{
		IsRepo:  true,
		Branch:  branch,
		IsClean: len(changes) == 0,
		Ahead:   ahead,
		Behind:  behind,
		Changes: changes,
	}, nil
}

func gitCodeToStatus(c byte) string {
	switch c {
	case 'M':
		return "modified"
	case 'A':
		return "added"
	case 'D':
		return "deleted"
	case 'R':
		return "renamed"
	case '?':
		return "untracked"
	default:
		return "modified"
	}
}

func (b *MigratedBackend) GitStage(ctx context.Context, args GitPathsArgs) error {
	if len(args.Paths) == 0 {
		_, err := runGit(ctx, args.CollectionPath, "add", "-A")
		return err
	}
	cmdArgs := append([]string{"add", "--"}, args.Paths...)
	_, err := runGit(ctx, args.CollectionPath, cmdArgs...)
	return err
}

func (b *MigratedBackend) GitUnstage(ctx context.Context, args GitPathsArgs) error {
	if len(args.Paths) == 0 {
		_, err := runGit(ctx, args.CollectionPath, "reset", "HEAD")
		return err
	}
	cmdArgs := append([]string{"reset", "HEAD", "--"}, args.Paths...)
	_, err := runGit(ctx, args.CollectionPath, cmdArgs...)
	return err
}

func (b *MigratedBackend) GitCommit(ctx context.Context, args GitCommitArgs) (string, error) {
	out, err := runGit(ctx, args.CollectionPath, "commit", "-m", args.Message)
	return strings.TrimSpace(out), err
}

func (b *MigratedBackend) GitPush(ctx context.Context, args GitCollectionArgs) (string, error) {
	out, err := runGit(ctx, args.CollectionPath, "push")
	return strings.TrimSpace(out), err
}

func (b *MigratedBackend) GitPull(ctx context.Context, args GitCollectionArgs) (string, error) {
	out, err := runGit(ctx, args.CollectionPath, "pull")
	return strings.TrimSpace(out), err
}

func (b *MigratedBackend) GitDiff(ctx context.Context, args GitDiffArgs) (string, error) {
	if args.FilePath != nil && *args.FilePath != "" {
		return runGit(ctx, args.CollectionPath, "diff", "--", *args.FilePath)
	}
	return runGit(ctx, args.CollectionPath, "diff")
}

func (b *MigratedBackend) GitLog(ctx context.Context, args GitLogArgs) ([]GitLogEntry, error) {
	limit := 50
	if args.Limit != nil && *args.Limit > 0 {
		limit = *args.Limit
	}
	out, err := runGit(ctx, args.CollectionPath, "log", fmt.Sprintf("-n%d", limit), "--pretty=format:%H%x1f%s%x1f%an%x1f%aI")
	if err != nil {
		return make([]GitLogEntry, 0), nil
	}
	entries := make([]GitLogEntry, 0)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\x1f")
		if len(parts) < 4 {
			continue
		}
		entries = append(entries, GitLogEntry{
			Hash:    parts[0],
			Message: parts[1],
			Author:  parts[2],
			Date:    parts[3],
		})
	}
	return entries, nil
}

func (b *MigratedBackend) GitInit(ctx context.Context, args GitCollectionArgs) (string, error) {
	out, err := runGit(ctx, args.CollectionPath, "init")
	return strings.TrimSpace(out), err
}

// ── Terminal PTY (Zero-Cgo macOS /dev/ptmx + ioctl) ──

type ptySession struct {
	master *os.File
	cmd    *exec.Cmd
}

type TerminalCreateArgs struct {
	ID   string  `json:"id"`
	Cols uint16  `json:"cols"`
	Rows uint16  `json:"rows"`
	Cwd  *string `json:"cwd"`
}

type TerminalWriteArgs struct {
	ID   string `json:"id"`
	Data string `json:"data"`
}

type TerminalResizeArgs struct {
	ID   string `json:"id"`
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

type TerminalCloseArgs struct {
	ID string `json:"id"`
}

// macOS Darwin PTY ioctl constants (from <sys/ttycom.h>)
const (
	darwinTIOCPTYGRANT = 0x20007454
	darwinTIOCPTYUNLK  = 0x20007452
	darwinTIOCPTYGNAME = 0x40807453
	darwinTIOCSWINSZ   = 0x80087467
)

type ptyWinsize struct {
	Rows   uint16
	Cols   uint16
	Xpixel uint16
	Ypixel uint16
}

func openNativePTY(cols, rows uint16) (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		return nil, nil, err
	}
	fd := master.Fd()
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, darwinTIOCPTYGRANT, 0); errno != 0 {
		_ = master.Close()
		return nil, nil, fmt.Errorf("TIOCPTYGRANT: %w", errno)
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, darwinTIOCPTYUNLK, 0); errno != 0 {
		_ = master.Close()
		return nil, nil, fmt.Errorf("TIOCPTYUNLK: %w", errno)
	}
	var nameBuf [128]byte
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, darwinTIOCPTYGNAME, uintptr(unsafe.Pointer(&nameBuf[0]))); errno != 0 {
		_ = master.Close()
		return nil, nil, fmt.Errorf("TIOCPTYGNAME: %w", errno)
	}
	slaveName := string(bytes.TrimRight(nameBuf[:], "\x00"))
	slave, err := os.OpenFile(slaveName, os.O_RDWR, 0)
	if err != nil {
		_ = master.Close()
		return nil, nil, err
	}
	ws := ptyWinsize{Rows: rows, Cols: cols}
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, fd, darwinTIOCSWINSZ, uintptr(unsafe.Pointer(&ws)))
	return master, slave, nil
}

func (b *MigratedBackend) TerminalCreate(_ context.Context, args TerminalCreateArgs) error {
	cols, rows := args.Cols, args.Rows
	if cols == 0 {
		cols = 80
	}
	if rows == 0 {
		rows = 24
	}
	master, slave, err := openNativePTY(cols, rows)
	if err != nil {
		return fmt.Errorf("failed to open PTY: %w", err)
	}
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/zsh"
	}
	cmd := exec.Command(shell)
	if args.Cwd != nil && *args.Cwd != "" {
		cmd.Dir = *args.Cwd
	} else if home, hErr := os.UserHomeDir(); hErr == nil {
		cmd.Dir = home
	}
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
	}
	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		_ = master.Close()
		return fmt.Errorf("failed to spawn shell: %w", err)
	}
	_ = slave.Close()

	b.termMu.Lock()
	b.termSessions[args.ID] = &ptySession{master: master, cmd: cmd}
	b.termMu.Unlock()

	eventID := args.ID
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rErr := master.Read(buf)
			if n > 0 {
				b.emit("terminal-output-"+eventID, string(buf[:n]))
			}
			if rErr != nil {
				break
			}
		}
		_ = cmd.Wait()
		b.termMu.Lock()
		delete(b.termSessions, eventID)
		b.termMu.Unlock()
		b.emit("terminal-exit-"+eventID, nil)
	}()
	return nil
}

func (b *MigratedBackend) TerminalWrite(_ context.Context, args TerminalWriteArgs) error {
	b.termMu.Lock()
	sess, ok := b.termSessions[args.ID]
	b.termMu.Unlock()
	if !ok {
		return fmt.Errorf("terminal session not found")
	}
	_, err := sess.master.Write([]byte(args.Data))
	return err
}

func (b *MigratedBackend) TerminalResize(_ context.Context, args TerminalResizeArgs) error {
	b.termMu.Lock()
	sess, ok := b.termSessions[args.ID]
	b.termMu.Unlock()
	if !ok {
		return fmt.Errorf("terminal session not found")
	}
	ws := ptyWinsize{Rows: args.Rows, Cols: args.Cols}
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, sess.master.Fd(), darwinTIOCSWINSZ, uintptr(unsafe.Pointer(&ws)))
	if errno != 0 {
		return errno
	}
	return nil
}

func (b *MigratedBackend) TerminalClose(_ context.Context, args TerminalCloseArgs) error {
	b.termMu.Lock()
	sess, ok := b.termSessions[args.ID]
	delete(b.termSessions, args.ID)
	b.termMu.Unlock()
	if ok && sess != nil {
		if sess.cmd != nil && sess.cmd.Process != nil {
			_ = sess.cmd.Process.Kill()
		}
		_ = sess.master.Close()
	}
	return nil
}

// ── Plugins Manager ──

func (b *MigratedBackend) pluginsDir() string {
	return filepath.Join(b.apiarkDir, "plugins")
}

func (b *MigratedBackend) pluginStateFile() string {
	return filepath.Join(b.apiarkDir, "plugins-state.json")
}

func (b *MigratedBackend) loadPluginStatesFromDisk() {
	b.pluginMu.Lock()
	defer b.pluginMu.Unlock()
	data, err := os.ReadFile(b.pluginStateFile())
	if err == nil {
		_ = json.Unmarshal(data, &b.pluginEnabled)
	}
}

func (b *MigratedBackend) savePluginStatesLocked() {
	if data, err := jsonMarshalPretty(b.pluginEnabled); err == nil {
		_ = atomicWriteFile(b.pluginStateFile(), data, 0o644)
	}
}

func (b *MigratedBackend) ListPlugins(_ context.Context) ([]PluginInfo, error) {
	out := make([]PluginInfo, 0)
	entries, err := os.ReadDir(b.pluginsDir())
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, err
	}
	b.pluginMu.Lock()
	defer b.pluginMu.Unlock()
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pDir := filepath.Join(b.pluginsDir(), e.Name())
		mBytes, rErr := os.ReadFile(filepath.Join(pDir, "plugin.json"))
		if rErr != nil {
			continue
		}
		var manifest PluginManifest
		if json.Unmarshal(mBytes, &manifest) != nil {
			continue
		}
		if manifest.Hooks == nil {
			manifest.Hooks = make([]string, 0)
		}
		enabled, has := b.pluginEnabled[manifest.Name]
		if !has {
			enabled = true
		}
		out = append(out, PluginInfo{
			Manifest: manifest,
			Path:     pDir,
			Enabled:  enabled,
		})
	}
	return out, nil
}

type PluginNameArgs struct {
	Name string `json:"name"`
}

type InstallPluginArgs struct {
	Path string `json:"path"`
}

func (b *MigratedBackend) TogglePlugin(_ context.Context, args PluginNameArgs) (bool, error) {
	b.pluginMu.Lock()
	defer b.pluginMu.Unlock()
	cur, has := b.pluginEnabled[args.Name]
	if !has {
		cur = true
	}
	next := !cur
	b.pluginEnabled[args.Name] = next
	b.savePluginStatesLocked()
	return next, nil
}

func (b *MigratedBackend) UninstallPlugin(_ context.Context, args PluginNameArgs) error {
	entries, _ := os.ReadDir(b.pluginsDir())
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pDir := filepath.Join(b.pluginsDir(), e.Name())
		if mBytes, err := os.ReadFile(filepath.Join(pDir, "plugin.json")); err == nil {
			var manifest PluginManifest
			if json.Unmarshal(mBytes, &manifest) == nil && manifest.Name == args.Name {
				_ = os.RemoveAll(pDir)
			}
		}
	}
	b.pluginMu.Lock()
	delete(b.pluginEnabled, args.Name)
	b.savePluginStatesLocked()
	b.pluginMu.Unlock()
	return nil
}

func (b *MigratedBackend) InstallPlugin(_ context.Context, args InstallPluginArgs) (PluginInfo, error) {
	mBytes, err := os.ReadFile(filepath.Join(args.Path, "plugin.json"))
	if err != nil {
		return PluginInfo{}, fmt.Errorf("plugin.json not found in %s: %w", args.Path, err)
	}
	var manifest PluginManifest
	if err := json.Unmarshal(mBytes, &manifest); err != nil {
		return PluginInfo{}, fmt.Errorf("invalid plugin.json: %w", err)
	}
	if manifest.Hooks == nil {
		manifest.Hooks = make([]string, 0)
	}
	destDir := filepath.Join(b.pluginsDir(), sanitizeSlug(manifest.Name))
	if err := copyDirRecursive(args.Path, destDir); err != nil {
		return PluginInfo{}, err
	}
	b.pluginMu.Lock()
	b.pluginEnabled[manifest.Name] = true
	b.savePluginStatesLocked()
	b.pluginMu.Unlock()
	return PluginInfo{Manifest: manifest, Path: destDir, Enabled: true}, nil
}

func copyDirRecursive(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, rErr := os.ReadFile(p)
		if rErr != nil {
			return rErr
		}
		return os.WriteFile(target, data, 0o644)
	})
}

// ── AI Assistant (OpenAI-compatible HTTP client) ──

type AiParamsArgs struct {
	Params AiGenerateParams `json:"params"`
}

type AiGenerateTestsArgs struct {
	Params         AiGenerateParams `json:"params"`
	RequestYaml    string           `json:"requestYaml"`
	ResponseBody   string           `json:"responseBody"`
	ResponseStatus uint16           `json:"responseStatus"`
}

func callOpenAICompat(ctx context.Context, params AiGenerateParams, systemPrompt, userPrompt string) (string, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(params.Endpoint), "/")
	if endpoint == "" {
		endpoint = "https://api.openai.com/v1"
	}
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint += "/chat/completions"
	}
	model := strings.TrimSpace(params.Model)
	if model == "" {
		model = "gpt-4o-mini"
	}
	payload := map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": userPrompt},
		},
		"temperature": 0.2,
	}
	bodyBytes, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(params.APIKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(params.APIKey))
	}
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("AI request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("AI endpoint returned %d: %s", resp.StatusCode, string(raw))
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed.Choices) == 0 {
		return "", fmt.Errorf("unexpected AI response: %s", string(raw))
	}
	return parsed.Choices[0].Message.Content, nil
}

func extractJSONBlock(text string) string {
	s := strings.TrimSpace(text)
	if idx := strings.Index(s, "```json"); idx >= 0 {
		s = s[idx+7:]
		if end := strings.Index(s, "```"); end >= 0 {
			return strings.TrimSpace(s[:end])
		}
	}
	if start, end := strings.IndexByte(s, '{'), strings.LastIndexByte(s, '}'); start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}

func (b *MigratedBackend) AiChat(ctx context.Context, args AiParamsArgs) (AiChatResponse, error) {
	userMsg := args.Params.Prompt
	if args.Params.Context != nil && *args.Params.Context != "" {
		userMsg = *args.Params.Context + "\n\n" + userMsg
	}
	content, err := callOpenAICompat(ctx, args.Params,
		"You are ApiArk's helpful API development assistant. Provide clear, concise answers.", userMsg)
	if err != nil {
		return AiChatResponse{}, err
	}
	var genReq *AiGeneratedRequest
	var candidate AiGeneratedRequest
	if json.Unmarshal([]byte(extractJSONBlock(content)), &candidate) == nil && candidate.URL != "" && candidate.Method != "" {
		if candidate.Headers == nil {
			candidate.Headers = make(map[string]string)
		}
		genReq = &candidate
	}
	return AiChatResponse{Message: content, GeneratedRequest: genReq}, nil
}

func (b *MigratedBackend) AiGenerateRequest(ctx context.Context, args AiParamsArgs) (AiGeneratedRequest, error) {
	content, err := callOpenAICompat(ctx, args.Params,
		`Return ONLY a JSON object with keys: name, method, url, headers (object), body (string or null), bodyType (string or null), description (string or null).`,
		args.Params.Prompt)
	if err != nil {
		return AiGeneratedRequest{}, err
	}
	var out AiGeneratedRequest
	if err := json.Unmarshal([]byte(extractJSONBlock(content)), &out); err != nil {
		return AiGeneratedRequest{}, fmt.Errorf("failed to parse AI generated request: %w", err)
	}
	if out.Headers == nil {
		out.Headers = make(map[string]string)
	}
	if out.Method == "" {
		out.Method = "GET"
	}
	return out, nil
}

func (b *MigratedBackend) AiGenerateTests(ctx context.Context, args AiGenerateTestsArgs) (AiGeneratedTests, error) {
	prompt := fmt.Sprintf("Request YAML:\n%s\n\nResponse Status: %d\nResponse Body:\n%s\n\nPrompt: %s",
		args.RequestYaml, args.ResponseStatus, args.ResponseBody, args.Params.Prompt)
	content, err := callOpenAICompat(ctx, args.Params,
		`Generate ApiArk JavaScript tests using ark.test(...) and ark.expect(...). Return JSON with keys "tests" (string) and "assertions" (YAML string or null).`,
		prompt)
	if err != nil {
		return AiGeneratedTests{}, err
	}
	var out AiGeneratedTests
	if json.Unmarshal([]byte(extractJSONBlock(content)), &out) == nil && out.Tests != "" {
		return out, nil
	}
	return AiGeneratedTests{Tests: content, Assertions: nil}, nil
}

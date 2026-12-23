package main

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/ipc"
)

// newTestBackend closes the databases at the end, so that Windows can delete the
// temporary folder.
func newTestBackend(t *testing.T, dir string) *MigratedBackend {
	t.Helper()
	b := NewMigratedBackend(dir)
	t.Cleanup(func() {
		if b.historyDB != nil {
			_ = b.historyDB.Close()
		}
		if b.auditDB != nil {
			_ = b.auditDB.Close()
		}
	})
	return b
}

// The page loads its own files and no others.
func TestPageFiles(t *testing.T) {
	cfg, err := core.ParseConfig(embeddedConfig)
	if err != nil {
		t.Fatal(err)
	}
	own := map[string]string{
		"index.html":                   "<!doctype html><title>ApiArk</title>",
		"app-icon.png":                 "icon",
		"assets/index.js":              "script",
		"assets/index.css":             "style",
		"monacoeditorwork/json.worker": "worker",
	}
	files := fstest.MapFS{}
	for name, body := range own {
		files[name] = &fstest.MapFile{Data: []byte(body)}
	}
	cfg.Assets = files
	router, err := newProtocolRouter(cfg, ipc.NewBinaryRegistry())
	if err != nil {
		t.Fatal(err)
	}
	get := func(address string) (int, []byte) {
		resp := router.Handle(context.Background(), http.MethodGet, address, map[string]string{"Origin": "gouri://localhost"}, nil)
		if resp == nil {
			return 0, nil
		}
		return resp.StatusCode, resp.Data
	}
	for name, body := range own {
		if status, data := get("gouri://localhost/" + name); status != http.StatusOK || string(data) != body {
			t.Errorf("%s: status %d, %q", name, status, data)
		}
	}

	content := []byte("content of a file of the computer")
	for name, dir := range map[string]string{
		"data folder":      filepath.Join(t.TempDir(), ".apiark"),
		"temporary folder": t.TempDir(),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "settings.json")
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		plain := strings.TrimPrefix(filepath.ToSlash(path), "/")
		for _, address := range []string{
			"gouri://localhost/" + plain,
			"gouri://localhost/" + url.PathEscape("/"+plain),
			"gouri://localhost/asset/" + plain,
			"asset://localhost/" + plain,
			"asset://localhost/" + url.PathEscape("/"+plain),
			"http://asset.localhost/" + url.PathEscape("/"+plain),
		} {
			if status, data := get(address); bytes.Contains(data, content) {
				t.Errorf("%s: %s was served, status %d", name, address, status)
			}
		}
	}
}

// This port does not ask the servers of the original project for updates.
func TestNoUpdateCheck(t *testing.T) {
	cfg, err := core.ParseConfig(embeddedConfig)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(embeddedConfig), "latest.json") || (cfg.Plugins != nil && cfg.Plugins.Updater != nil) {
		t.Error("the configuration names an update server")
	}
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(source, []byte("pkg/plugin/updater")) {
		t.Error("the application contains the updater")
	}
}

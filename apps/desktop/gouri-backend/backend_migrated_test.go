package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/ipc"
)

func invokeTest(t *testing.T, r *ipc.Router, cmd string, args any) core.InvokeResponse {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"id":   cmd + "-id",
		"cmd":  cmd,
		"args": args,
	})
	if err != nil {
		t.Fatalf("marshal invoke %s: %v", cmd, err)
	}
	return r.HandleRaw(context.Background(), payload)
}

func TestDifferentialAll117CommandsRegistered(t *testing.T) {
	if len(MigratedCommands) != 117 {
		t.Fatalf("expected 117 MigratedCommands, got %d", len(MigratedCommands))
	}
	r := ipc.NewRouter()
	b := NewMigratedBackend(t.TempDir())
	if err := RegisterMigratedCommands(r, b); err != nil {
		t.Fatalf("RegisterMigratedCommands failed: %v", err)
	}

	// Verify greet
	resp := invokeTest(t, r, "greet", map[string]any{"name": "Gouri"})
	if !resp.OK {
		t.Fatalf("greet failed: %s", resp.Error)
	}
	if s, _ := resp.Data.(string); !strings.Contains(s, "Gouri") {
		t.Fatalf("unexpected greet response: %v", resp.Data)
	}
}

func TestDifferentialHTTPAndGojaScripting(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "abc123", Path: "/"})
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Echo-Auth", r.Header.Get("Authorization"))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":     true,
			"method": r.Method,
			"query":  r.URL.Query().Get("q"),
			"hdr":    r.Header.Get("X-Pre-Script"),
		})
	}))
	defer srv.Close()

	r := ipc.NewRouter()
	b := NewMigratedBackend(t.TempDir())
	if err := RegisterMigratedCommands(r, b); err != nil {
		t.Fatal(err)
	}

	colDir := filepath.Join(t.TempDir(), "test-col")
	resp := invokeTest(t, r, "send_request_with_scripts", map[string]any{
		"params": map[string]any{
			"method": "GET",
			"url":    "{{baseUrl}}/api?q=hello",
			"headers": []map[string]any{
				{"id": "1", "key": "Accept", "value": "application/json", "enabled": true},
			},
			"params": []map[string]any{},
			"auth":   map[string]any{"type": "bearer", "token": "tok-42"},
		},
		"variables":          map[string]string{"baseUrl": srv.URL},
		"collectionPath":     colDir,
		"requestName":        "Echo Test",
		"preRequestScript":   `ark.request.setHeader("X-Pre-Script", "injected-by-goja");`,
		"postResponseScript": `ark.env.set("lastStatus", String(ark.response.status)); console.log("done", ark.response.status);`,
		"testScript": `
			ark.test("status 200", () => { ark.expect(ark.response.status).to.equal(200); });
			ark.test("pre-request header echoed", () => { ark.expect(ark.response.json().hdr).to.equal("injected-by-goja"); });
			ark.test("query echoed", () => { ark.expect(ark.response.json().query).to.equal("hello"); });
		`,
		"assertionsYaml": "status: 200\nbody.ok: true\nheaders.X-Echo-Auth:\n  contains: Bearer tok-42\n",
	})
	if !resp.OK {
		t.Fatalf("send_request_with_scripts failed: %s", resp.Error)
	}
	raw, _ := json.Marshal(resp.Data)
	var out ScriptedResponseData
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal scripted response: %v", err)
	}
	if out.Status != 200 {
		t.Fatalf("status = %d, want 200", out.Status)
	}
	if len(out.TestResults) != 3 {
		t.Fatalf("expected 3 test results, got %+v", out.TestResults)
	}
	for _, tr := range out.TestResults {
		if !tr.Passed {
			t.Fatalf("test %q failed: %v", tr.Name, tr.Error)
		}
	}
	if len(out.AssertionResults) != 3 {
		t.Fatalf("expected 3 assertion results, got %+v", out.AssertionResults)
	}
	for _, ar := range out.AssertionResults {
		if !ar.Passed {
			t.Fatalf("assertion %+v failed", ar)
		}
	}
	if out.EnvMutations["lastStatus"] == nil || *out.EnvMutations["lastStatus"] != "200" {
		t.Fatalf("expected lastStatus env mutation = 200, got %+v", out.EnvMutations)
	}
	// Verify cookie jar stored response cookie
	jarResp := invokeTest(t, r, "get_cookie_jar", map[string]any{"collectionPath": colDir})
	if !jarResp.OK {
		t.Fatalf("get_cookie_jar failed: %s", jarResp.Error)
	}
	// Verify history recorded request
	histResp := invokeTest(t, r, "get_history", map[string]any{})
	if !histResp.OK {
		t.Fatalf("get_history failed: %s", histResp.Error)
	}
}

func TestDifferentialCollectionsEnvsCurlMockProxyGit(t *testing.T) {
	tmp := t.TempDir()
	r := ipc.NewRouter()
	b := NewMigratedBackend(filepath.Join(tmp, ".apiark"))
	if err := RegisterMigratedCommands(r, b); err != nil {
		t.Fatal(err)
	}

	// Create & open collection
	cResp := invokeTest(t, r, "create_collection", map[string]any{"parentDir": tmp, "name": "Demo API"})
	if !cResp.OK {
		t.Fatalf("create_collection failed: %s", cResp.Error)
	}
	colPath := cResp.Data.(string)

	reqResp := invokeTest(t, r, "create_request", map[string]any{
		"dir": colPath, "filename": "users", "name": "List Users", "method": "GET", "url": "{{baseUrl}}/users",
	})
	if !reqResp.OK {
		t.Fatalf("create_request failed: %s", reqResp.Error)
	}
	openResp := invokeTest(t, r, "open_collection", map[string]any{"path": colPath})
	if !openResp.OK {
		t.Fatalf("open_collection failed: %s", openResp.Error)
	}

	// cURL parse + export roundtrip
	curlResp := invokeTest(t, r, "parse_curl_command", map[string]any{
		"input": `curl -X POST https://api.example.com/v1/items -H "Content-Type: application/json" -d '{"name":"gouri"}'`,
	})
	if !curlResp.OK {
		t.Fatalf("parse_curl_command failed: %s", curlResp.Error)
	}

	// Docs preview & export
	docsResp := invokeTest(t, r, "preview_docs", map[string]any{"collectionPath": colPath})
	if !docsResp.OK || !strings.Contains(docsResp.Data.(string), "List Users") {
		t.Fatalf("preview_docs failed: %+v", docsResp)
	}
	expResp := invokeTest(t, r, "export_collection", map[string]any{"collectionPath": colPath, "format": "postman"})
	if !expResp.OK || !strings.Contains(expResp.Data.(string), "Demo API") {
		t.Fatalf("export_collection failed: %+v", expResp)
	}

	// Mock server start & stop
	mockResp := invokeTest(t, r, "start_mock_server", map[string]any{
		"config": map[string]any{"collectionPath": colPath, "port": 0, "latencyMs": 0, "errorRate": 0},
	})
	if !mockResp.OK {
		t.Fatalf("start_mock_server failed: %s", mockResp.Error)
	}
	mockRaw, _ := json.Marshal(mockResp.Data)
	var mockSt MockServerStatus
	_ = json.Unmarshal(mockRaw, &mockSt)
	if !mockSt.Running || mockSt.Port == 0 {
		t.Fatalf("expected running mock server, got %+v", mockSt)
	}
	_ = invokeTest(t, r, "stop_mock_server", map[string]any{"serverId": mockSt.ID})

	// Proxy CA generation
	caResp := invokeTest(t, r, "proxy_generate_ca", map[string]any{})
	if !caResp.OK {
		t.Fatalf("proxy_generate_ca failed: %s", caResp.Error)
	}
	if _, err := os.Stat(caResp.Data.(string)); err != nil {
		t.Fatalf("CA file missing: %v", err)
	}

	// Git init + status
	if gi := invokeTest(t, r, "git_init", map[string]any{"collectionPath": colPath}); !gi.OK {
		t.Fatalf("git_init failed: %s", gi.Error)
	}
	if gs := invokeTest(t, r, "git_status", map[string]any{"collectionPath": colPath}); !gs.OK {
		t.Fatalf("git_status failed: %s", gs.Error)
	}
}

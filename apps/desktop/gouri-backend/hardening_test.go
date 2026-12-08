package main

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/ipc"
	"github.com/choism4/gouri/pkg/plugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"
	v1reflectiongrpc "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

type testEchoInfoProvider struct {
	srv *grpc.Server
}

func (p testEchoInfoProvider) GetServiceInfo() map[string]grpc.ServiceInfo {
	m := p.srv.GetServiceInfo()
	m["testpkg.EchoService"] = grpc.ServiceInfo{}
	return m
}

func TestHardeningProtobufGRPCReflectionAndStreaming(t *testing.T) {
	tmp := t.TempDir()
	commonProto := filepath.Join(tmp, "common.proto")
	echoProto := filepath.Join(tmp, "echo.proto")

	if err := os.WriteFile(commonProto, []byte(`
syntax = "proto3";
package testpkg;
message Meta {
  string trace_id = 1;
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(echoProto, []byte(`
syntax = "proto3";
package testpkg;
import "common.proto";
message EchoRequest {
  string text = 1;
  Meta meta = 2;
}
message EchoReply {
  string text = 1;
  int32 seq = 2;
}
service EchoService {
  rpc UnaryEcho(EchoRequest) returns (EchoReply);
  rpc ServerStreamEcho(EchoRequest) returns (stream EchoReply);
  rpc ClientStreamEcho(stream EchoRequest) returns (EchoReply);
  rpc BidiStreamEcho(stream EchoRequest) returns (stream EchoReply);
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	b := NewMigratedBackend(t.TempDir())
	var eventsMu sync.Mutex
	var events []map[string]any
	b.setEmitter(func(event string, payload any) {
		if !strings.HasPrefix(event, "grpc:stream:") {
			return
		}
		raw, _ := json.Marshal(payload)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		eventsMu.Lock()
		events = append(events, m)
		eventsMu.Unlock()
	})

	services, err := b.GrpcLoadProto(context.Background(), GrpcLoadProtoArgs{
		ConnectionID: "conn-1",
		ProtoPath:    echoProto,
	})
	if err != nil {
		t.Fatalf("GrpcLoadProto failed: %v", err)
	}
	if len(services) != 1 || services[0].FullName != "testpkg.EchoService" || len(services[0].Methods) != 4 {
		t.Fatalf("unexpected parsed services: %+v", services)
	}

	// Build raw Protobuf codec server using the compiled descriptors + reflection!
	b.grpcMu.Lock()
	bundle := b.grpcProtos["conn-1"]
	b.grpcMu.Unlock()
	mdUnary, err := b.resolveGRPCMethod(context.Background(), "conn-1", "", "testpkg.EchoService", "UnaryEcho")
	if err != nil {
		t.Fatal(err)
	}
	reqDesc := mdUnary.Input()
	respDesc := mdUnary.Output()

	// Register descriptors in reflection server with custom DescriptorResolver
	grpcSrv := grpc.NewServer(grpc.UnknownServiceHandler(func(srv any, stream grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(stream)
		readMsg := func() (*dynamicpb.Message, error) {
			in := dynamicpb.NewMessage(reqDesc)
			if err := stream.RecvMsg(in); err != nil {
				return nil, err
			}
			return in, nil
		}
		makeReply := func(text string, seq int32) *dynamicpb.Message {
			out := dynamicpb.NewMessage(respDesc)
			out.Set(respDesc.Fields().ByName("text"), protoreflect.ValueOfString(text))
			out.Set(respDesc.Fields().ByName("seq"), protoreflect.ValueOfInt32(seq))
			return out
		}
		switch method {
		case "/testpkg.EchoService/UnaryEcho":
			in, err := readMsg()
			if err != nil {
				return err
			}
			txt := in.Get(reqDesc.Fields().ByName("text")).String()
			return stream.SendMsg(makeReply("unary:"+txt, 1))
		case "/testpkg.EchoService/ServerStreamEcho":
			in, err := readMsg()
			if err != nil {
				return err
			}
			txt := in.Get(reqDesc.Fields().ByName("text")).String()
			for i := int32(0); i < 3; i++ {
				if err := stream.SendMsg(makeReply(fmt.Sprintf("%s-%d", txt, i), i)); err != nil {
					return err
				}
			}
			return nil
		case "/testpkg.EchoService/ClientStreamEcho":
			var joined []string
			for {
				in, err := readMsg()
				if err != nil {
					break
				}
				joined = append(joined, in.Get(reqDesc.Fields().ByName("text")).String())
			}
			return stream.SendMsg(makeReply(strings.Join(joined, "+"), int32(len(joined))))
		case "/testpkg.EchoService/BidiStreamEcho":
			var idx int32
			for {
				in, err := readMsg()
				if err != nil {
					break
				}
				txt := in.Get(reqDesc.Fields().ByName("text")).String()
				if err := stream.SendMsg(makeReply("bidi:"+txt, idx)); err != nil {
					return err
				}
				idx++
			}
			return nil
		}
		return fmt.Errorf("unknown method %s", method)
	}))
	v1reflectiongrpc.RegisterServerReflectionServer(grpcSrv, reflection.NewServerV1(reflection.ServerOptions{
		Services:           testEchoInfoProvider{srv: grpcSrv},
		DescriptorResolver: bundle.Files,
	}))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = grpcSrv.Serve(ln) }()
	defer grpcSrv.Stop()

	addr := ln.Addr().String()

	// 1. Unary Protobuf call (with nested imported Meta message!)
	uResp, err := b.GrpcCallUnary(context.Background(), GrpcCallUnaryArgs{
		ConnectionID: "conn-1",
		Address:      addr,
		ServiceName:  "testpkg.EchoService",
		MethodName:   "UnaryEcho",
		RequestJSON:  `{"text":"hello","meta":{"traceId":"t-99"}}`,
	})
	if err != nil {
		t.Fatalf("GrpcCallUnary failed: %v", err)
	}
	var unaryOut map[string]any
	if err := json.Unmarshal([]byte(uResp.Body), &unaryOut); err != nil || unaryOut["text"] != "unary:hello" {
		t.Fatalf("unexpected unary response body: %s (err=%v)", uResp.Body, err)
	}

	// 2. Server Streaming + exact event schema: {type:"message", body, index, timeMs} and {type:"complete"}
	if err := b.GrpcCallServerStream(context.Background(), GrpcCallUnaryArgs{
		ConnectionID: "conn-1",
		Address:      addr,
		ServiceName:  "testpkg.EchoService",
		MethodName:   "ServerStreamEcho",
		RequestJSON:  `{"text":"ping"}`,
	}); err != nil {
		t.Fatalf("GrpcCallServerStream failed: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		eventsMu.Lock()
		n := len(events)
		eventsMu.Unlock()
		if n >= 4 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	eventsMu.Lock()
	if len(events) != 4 {
		eventsMu.Unlock()
		t.Fatalf("expected 4 stream events (3 messages + 1 complete), got %d: %+v", len(events), events)
	}
	for i := 0; i < 3; i++ {
		ev := events[i]
		if ev["type"] != "message" || ev["body"] == nil || ev["index"] == nil || ev["timeMs"] == nil {
			eventsMu.Unlock()
			t.Fatalf("invalid stream message event schema at %d: %+v", i, ev)
		}
	}
	if events[3]["type"] != "complete" {
		eventsMu.Unlock()
		t.Fatalf("expected final event type=complete, got %+v", events[3])
	}
	events = nil
	eventsMu.Unlock()

	// 3. Client streaming
	csResp, err := b.GrpcCallClientStream(context.Background(), GrpcCallStreamArgs{
		ConnectionID: "conn-1",
		Address:      addr,
		ServiceName:  "testpkg.EchoService",
		MethodName:   "ClientStreamEcho",
		MessagesJSON: []string{`{"text":"a"}`, `{"text":"b"}`},
	})
	if err != nil {
		t.Fatalf("GrpcCallClientStream failed: %v", err)
	}
	if !strings.Contains(csResp.Body, "a+b") {
		t.Fatalf("unexpected client stream response: %s", csResp.Body)
	}

	// 4. Bidi streaming
	bidiResp, err := b.GrpcCallBidiStream(context.Background(), GrpcCallStreamArgs{
		ConnectionID: "conn-1",
		Address:      addr,
		ServiceName:  "testpkg.EchoService",
		MethodName:   "BidiStreamEcho",
		MessagesJSON: []string{`{"text":"x"}`, `{"text":"y"}`},
	})
	if err != nil {
		t.Fatalf("GrpcCallBidiStream failed: %v", err)
	}
	if !strings.Contains(bidiResp.Body, "bidi:x") || !strings.Contains(bidiResp.Body, "bidi:y") {
		t.Fatalf("unexpected bidi stream response: %s", bidiResp.Body)
	}

	// 5. Reflection discovery via reflect://
	reflSvcs, err := b.GrpcLoadProto(context.Background(), GrpcLoadProtoArgs{
		ConnectionID: "conn-refl",
		ProtoPath:    "reflect://" + addr,
	})
	if err != nil {
		t.Fatalf("GrpcLoadProto reflect:// failed: %v", err)
	}
	if len(reflSvcs) == 0 {
		t.Fatalf("expected reflected services, got 0")
	}
	foundEcho := false
	for _, s := range reflSvcs {
		if s.FullName == "testpkg.EchoService" && len(s.Methods) == 4 {
			foundEcho = true
		}
	}
	if !foundEcho {
		t.Fatalf("expected testpkg.EchoService via Server Reflection, got %+v", reflSvcs)
	}

	// 6. Disconnect closes pooled connection
	if err := b.GrpcDisconnect(context.Background(), GrpcDisconnectArgs{Address: addr}); err != nil {
		t.Fatal(err)
	}
	b.grpcMu.Lock()
	remConns := len(b.grpcConns)
	b.grpcMu.Unlock()
	if remConns != 0 {
		t.Fatalf("expected grpcConns empty after GrpcDisconnect, got %d", remConns)
	}
}

func TestHardeningNTLMHandshakeNoBasicAuthLeakage(t *testing.T) {
	// Build a valid 48-byte NTLM Type 2 challenge packet
	type2 := make([]byte, 48)
	copy(type2[0:8], []byte("NTLMSSP\x00"))
	binary.LittleEndian.PutUint32(type2[8:12], 2)          // Type 2
	binary.LittleEndian.PutUint32(type2[20:24], 0x00000201) // NTLM | Unicode
	copy(type2[24:32], []byte{1, 2, 3, 4, 5, 6, 7, 8})     // Server challenge
	type2B64 := base64.StdEncoding.EncodeToString(type2)

	var seenHeaders []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		seenHeaders = append(seenHeaders, auth)
		if strings.HasPrefix(auth, "Basic ") {
			t.Errorf("SECURITY VIOLATION: NTLM downgraded to Basic Auth: %s", auth)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if len(seenHeaders) == 1 {
			w.Header().Set("WWW-Authenticate", "NTLM "+type2B64)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ntlm":"authenticated"}`))
	}))
	defer srv.Close()

	b := NewMigratedBackend(t.TempDir())
	resp, err := b.SendRequest(context.Background(), SendRequestArgs{
		Params: SendRequestParams{
			Method: "GET",
			URL:    srv.URL,
			Auth: AuthConfig{
				"type":        "ntlm",
				"username":    "alice",
				"password":    "s3cr3t",
				"domain":      "CORP",
				"workstation": "WKSTN1",
			},
		},
	})
	if err != nil {
		t.Fatalf("NTLM SendRequest failed: %v", err)
	}
	if resp.Status != 200 {
		t.Fatalf("expected 200 after NTLM handshake, got %d", resp.Status)
	}
	if len(seenHeaders) != 2 {
		t.Fatalf("expected 2 requests (Type 1 -> 401 -> Type 3), got %d: %v", len(seenHeaders), seenHeaders)
	}

	dec1, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(seenHeaders[0], "NTLM "))
	if len(dec1) < 12 || string(dec1[:8]) != "NTLMSSP\x00" || binary.LittleEndian.Uint32(dec1[8:12]) != 1 {
		t.Fatalf("first Authorization header was not NTLM Type 1: %q", seenHeaders[0])
	}
	dec3, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(seenHeaders[1], "NTLM "))
	if len(dec3) < 12 || string(dec3[:8]) != "NTLMSSP\x00" || binary.LittleEndian.Uint32(dec3[8:12]) != 3 {
		t.Fatalf("second Authorization header was not NTLM Type 3: %q", seenHeaders[1])
	}
}

func TestHardeningHistoryRedactionAndSQLitePersistence(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	b := NewMigratedBackend(dir)
	defer b.historyDB.Close()
	defer b.auditDB.Close()

	_, err := b.SendRequest(context.Background(), SendRequestArgs{
		Params: SendRequestParams{
			Method: "POST",
			URL:    srv.URL,
			Headers: []KeyValuePair{
				{ID: "h1", Key: "Authorization", Value: "Bearer header-secret-xyz", Enabled: true},
				{ID: "h2", Key: "X-Api-Key", Value: "apikey-secret-123", Enabled: true},
			},
			Auth: AuthConfig{
				"type":         "aws-v4",
				"accessKey":    "AKIASECRETKEY",
				"secretKey":    "super-aws-secret",
				"clientSecret": "oauth-secret-val",
				"token":        "bearer-secret-val",
				"password":     "pw-secret-val",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Check real SQLite files exist on disk
	if _, err := os.Stat(filepath.Join(dir, "data.db")); err != nil {
		t.Fatalf("expected data.db on disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "audit.db")); err != nil {
		t.Fatalf("expected audit.db on disk: %v", err)
	}

	hist, err := b.GetHistory(context.Background(), GetHistoryArgs{})
	if err != nil || len(hist) != 1 {
		t.Fatalf("expected 1 history entry, got %d (err=%v)", len(hist), err)
	}
	rj := hist[0].RequestJSON
	for _, secret := range []string{"header-secret-xyz", "apikey-secret-123", "AKIASECRETKEY", "super-aws-secret", "oauth-secret-val", "bearer-secret-val", "pw-secret-val"} {
		if strings.Contains(rj, secret) {
			t.Fatalf("plaintext secret %q leaked into persisted history: %s", secret, rj)
		}
	}
	if !strings.Contains(rj, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] markers in requestJson: %s", rj)
	}

	// Audit DB persistence across reopen
	if err := b.AuditLogAction(context.Background(), AuditLogActionArgs{Action: "send", Target: srv.URL}); err != nil {
		t.Fatal(err)
	}
	logs, err := b.AuditGetLogs(context.Background(), AuditGetLogsArgs{})
	if err != nil || len(logs) != 1 || logs[0].Action != "send" {
		t.Fatalf("unexpected audit logs: %+v (err=%v)", logs, err)
	}

	// ExportAppState archives real SQLite data.db
	zipPath := filepath.Join(t.TempDir(), "backup.zip")
	summary, err := b.ExportAppState(context.Background(), ExportAppStateArgs{
		OutputPath:     zipPath,
		IncludeHistory: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.OpenReader(summary.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	foundDataDB := false
	for _, f := range zr.File {
		if f.Name == "data.db" {
			foundDataDB = true
			rc, _ := f.Open()
			hdr := make([]byte, 16)
			_, _ = io.ReadFull(rc, hdr)
			_ = rc.Close()
			if !strings.HasPrefix(string(hdr), "SQLite format 3") {
				t.Fatalf("exported data.db is not a valid SQLite database: %q", string(hdr))
			}
		}
	}
	if !foundDataDB {
		t.Fatalf("ExportAppState did not include data.db; included=%v", summary.FilesIncluded)
	}
}

func TestHardeningReadFullResponsePathTraversalRejected(t *testing.T) {
	b := NewMigratedBackend(t.TempDir())
	respDir := b.responseTempDir()
	if err := os.MkdirAll(respDir, 0o700); err != nil {
		t.Fatal(err)
	}
	validFile := filepath.Join(respDir, "apiark-resp-ok.txt")
	if err := os.WriteFile(validFile, []byte("large body"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := b.ReadFullResponse(context.Background(), ReadFullResponseArgs{Path: validFile})
	if err != nil || got != "large body" {
		t.Fatalf("valid ReadFullResponse failed: got=%q err=%v", got, err)
	}

	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	_ = os.WriteFile(outsideFile, []byte("top-secret"), 0o600)
	for _, badPath := range []string{
		outsideFile,
		filepath.Join(respDir, "..", "..", "secret.txt"),
		"/etc/hosts",
		"",
	} {
		if _, err := b.ReadFullResponse(context.Background(), ReadFullResponseArgs{Path: badPath}); err == nil {
			t.Fatalf("expected ReadFullResponse to reject %q", badPath)
		}
	}
}

func TestHardeningCapabilitiesAndSecurityBoundaries(t *testing.T) {
	apiarkDir := filepath.Join(t.TempDir(), ".apiark")
	_ = os.MkdirAll(apiarkDir, 0o755)
	allowedFile := filepath.Join(apiarkDir, "allowed.txt")
	_ = os.WriteFile(allowedFile, []byte("ok"), 0o644)

	outsideDir := t.TempDir()
	forbiddenFile := filepath.Join(outsideDir, "ssh_id_rsa")
	_ = os.WriteFile(forbiddenFile, []byte("PRIVATE KEY"), 0o600)

	policy := buildApiArkIPCPolicy(false)
	router := ipc.NewRouter()
	router.SetPolicy(policy)
	b := NewMigratedBackend(apiarkDir)
	if err := RegisterMigratedCommands(router, b); err != nil {
		t.Fatal(err)
	}
	allowedDirs := []string{apiarkDir}
	if err := plugin.RegisterAllOnRouter(
		router,
		plugin.WithAllowedDirs(allowedDirs...),
		plugin.WithShellAllowFileScheme(false),
		plugin.WithOpenerAllowFileScheme(false),
	); err != nil {
		t.Fatal(err)
	}
	if err := wrapRestrictedOpenHandlers(router, allowedDirs); err != nil {
		t.Fatal(err)
	}

	// 1. Main window + gouri://localhost allowed for app & fs inside allowedDirs
	okResp := router.HandleWithOrigin(context.Background(), "main", "gouri://localhost", core.InvokeRequest{
		ID:   "1",
		Cmd:  "plugin:fs|readTextFile",
		Args: json.RawMessage(fmt.Sprintf(`{"path":%q}`, allowedFile)),
	})
	if !okResp.OK {
		t.Fatalf("expected allowed fs read to succeed: %s", okResp.Error)
	}

	// 2. Arbitrary filesystem outside allowedDirs denied
	denyFS := router.HandleWithOrigin(context.Background(), "main", "gouri://localhost", core.InvokeRequest{
		ID:   "2",
		Cmd:  "plugin:fs|readTextFile",
		Args: json.RawMessage(fmt.Sprintf(`{"path":%q}`, forbiddenFile)),
	})
	if denyFS.OK {
		t.Fatalf("expected fs read outside allowedDirs to be denied")
	}

	// 3. Untrusted origin denied
	denyOrigin := router.HandleWithOrigin(context.Background(), "main", "https://evil.example.com", core.InvokeRequest{
		ID:   "3",
		Cmd:  "greet",
		Args: json.RawMessage(`{"name":"evil"}`),
	})
	if denyOrigin.OK || !strings.Contains(denyOrigin.Error, ipc.ErrCodePermissionDenied) {
		t.Fatalf("expected untrusted origin denied, got %+v", denyOrigin)
	}

	// 4. Untrusted window label denied
	denyWin := router.HandleWithOrigin(context.Background(), "untrusted-popup", "gouri://localhost", core.InvokeRequest{
		ID:   "4",
		Cmd:  "greet",
		Args: json.RawMessage(`{"name":"popup"}`),
	})
	if denyWin.OK || !strings.Contains(denyWin.Error, ipc.ErrCodePermissionDenied) {
		t.Fatalf("expected untrusted window denied, got %+v", denyWin)
	}

	// 5. Disallowed plugins (process/clipboard) denied
	denyProc := router.HandleWithOrigin(context.Background(), "main", "gouri://localhost", core.InvokeRequest{
		ID:   "5",
		Cmd:  "plugin:process|exit",
		Args: json.RawMessage(`{"code":0}`),
	})
	if denyProc.OK || !strings.Contains(denyProc.Error, ipc.ErrCodePermissionDenied) {
		t.Fatalf("expected plugin:process|exit denied, got %+v", denyProc)
	}

	// 6. shell:open & opener:open_url reject file://, mailto:, and local paths
	for _, cmd := range []string{"plugin:shell|open", "plugin:opener|open_url"} {
		for _, badTarget := range []string{"file:///etc/passwd", "/etc/passwd", "mailto:user@example.com", "javascript:alert(1)"} {
			r := router.HandleWithOrigin(context.Background(), "main", "gouri://localhost", core.InvokeRequest{
				ID:   "6",
				Cmd:  cmd,
				Args: json.RawMessage(fmt.Sprintf(`%q`, badTarget)),
			})
			if r.OK {
				t.Fatalf("expected %s(%q) to be rejected", cmd, badTarget)
			}
		}
	}
}

func TestHardeningJSPluginHooksAndArkScriptingAPI(t *testing.T) {
	var hits atomic.Int32
	var gotPluginHdr, gotScriptHdr, gotMethod, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		rawBody, _ := io.ReadAll(r.Body)
		gotPluginHdr = r.Header.Get("X-Plugin-Hook")
		gotScriptHdr = r.Header.Get("X-Script-Added")
		gotMethod = r.Method
		gotBody = string(rawBody)
		if r.Header.Get("X-Remove-Me") != "" {
			t.Errorf("expected X-Remove-Me to be removed by ark.request.removeHeader")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"items":[1,2],"emptyList":[],"name":"gouri"}`))
	}))
	defer srv.Close()

	apiarkDir := t.TempDir()
	pluginDir := filepath.Join(apiarkDir, "plugins", "test-hdr")
	_ = os.MkdirAll(pluginDir, 0o755)
	_ = os.WriteFile(filepath.Join(pluginDir, "plugin.json"), []byte(`{
		"name":"test-hdr","version":"1.0.0","description":"test","author":"ci","runtime":"js","entry":"index.js","hooks":["preRequest","postResponse"]
	}`), 0o644)
	_ = os.WriteFile(filepath.Join(pluginDir, "index.js"), []byte(`
exports.preRequest = function(ctx) {
  ctx.request.headers["X-Plugin-Hook"] = "active-v1";
  return ctx;
};
exports.postResponse = function(ctx) {
  return ctx;
};
`), 0o644)

	b := NewMigratedBackend(apiarkDir)

	// 1. Pre-request error MUST abort HTTP execution
	_, err := b.SendRequestWithScripts(context.Background(), SendRequestWithScriptsArgs{
		Params: SendRequestParams{
			Method: "GET",
			URL:    srv.URL,
		},
		PreRequestScript: strPtr(`throw new Error("abort-now");`),
	})
	if err == nil || !strings.Contains(err.Error(), "abort-now") {
		t.Fatalf("expected pre-request script error, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP request executed despite pre-request script throwing")
	}

	// 2. Full ark.* API + Chai matchers + JS plugin hook
	res, err := b.SendRequestWithScripts(context.Background(), SendRequestWithScriptsArgs{
		Params: SendRequestParams{
			Method: "GET",
			URL:    srv.URL + "/orig",
			Headers: []KeyValuePair{
				{ID: "1", Key: "X-Remove-Me", Value: "bye", Enabled: true},
			},
		},
		Variables: map[string]string{"envKey": "envVal"},
		PreRequestScript: strPtr(`
			ark.request.setMethod("POST");
			ark.request.setUrl(` + fmt.Sprintf("%q", srv.URL+"/mutated") + `);
			ark.request.setHeader("X-Script-Added", "yes");
			ark.request.removeHeader("X-Remove-Me");
			ark.request.setBody("hello-body");
			ark.globals.set("g1", "gv1");
			ark.variables.set("v1", "vv1");
		`),
		PostResponseScript: strPtr(`
			if (ark.response.text().indexOf("gouri") === -1) throw new Error("missing text()");
			if (ark.env.toObject().envKey !== "envVal") throw new Error("missing env.toObject()");
			if (ark.globals.get("g1") !== "gv1") throw new Error("missing globals.get");
			if (ark.variables.get("v1") !== "vv1") throw new Error("missing variables.get");
			var threw = false;
			try { ark.request.setHeader("X-Bad", "1"); } catch (e) { threw = true; }
			if (!threw) throw new Error("phase guard failed to throw in post_response");
		`),
		TestScript: strPtr(`
			ark.test("chai matchers", () => {
				var j = ark.response.json();
				ark.expect(j.emptyList).to.be.empty;
				ark.expect(j.items.length).to.be.at.least(2);
				ark.expect(j.items.length).to.be.at.most(2);
				ark.expect(j.name).to.be.oneOf(["gouri", "other"]);
				ark.expect(j.items).to.deep.equal([1, 2]);
				ark.expect(j.name).to.exist;
				ark.expect(j.missing).to.not.exist;
			});
		`),
	})
	if err != nil {
		t.Fatalf("SendRequestWithScripts failed: %v", err)
	}
	if gotPluginHdr != "active-v1" || gotScriptHdr != "yes" || gotMethod != "POST" || gotBody != "hello-body" {
		t.Fatalf("unexpected request mutations/hooks: plugin=%q script=%q method=%q body=%q", gotPluginHdr, gotScriptHdr, gotMethod, gotBody)
	}
	if len(res.TestResults) != 1 || !res.TestResults[0].Passed {
		t.Fatalf("expected passing Chai test, got %+v", res.TestResults)
	}
	for _, c := range res.ConsoleOutput {
		if c.Level == "error" {
			t.Fatalf("unexpected script console error: %+v", c)
		}
	}

	// Toggle plugin off -> hook should not fire
	enabled, err := b.TogglePlugin(context.Background(), PluginNameArgs{Name: "test-hdr"})
	if err != nil || enabled {
		t.Fatalf("expected plugin toggled off, got enabled=%v err=%v", enabled, err)
	}
	gotPluginHdr = ""
	if _, err := b.SendRequest(context.Background(), SendRequestArgs{
		Params: SendRequestParams{Method: "GET", URL: srv.URL},
	}); err != nil {
		t.Fatal(err)
	}
	if gotPluginHdr != "" {
		t.Fatalf("disabled plugin hook still ran: %q", gotPluginHdr)
	}
}

func TestHardeningCollectionDefaultsAndCookiePersistence(t *testing.T) {
	var seenAuth, seenCookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenCookie = r.Header.Get("Cookie")
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "persisted-99", Path: "/"})
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	apiarkDir := t.TempDir()
	colDir := filepath.Join(t.TempDir(), "col")
	b := NewMigratedBackend(apiarkDir)
	if _, err := b.CreateCollection(context.Background(), CreateCollectionArgs{ParentDir: filepath.Dir(colDir), Name: "col"}); err != nil {
		t.Fatal(err)
	}
	if err := b.UpdateCollectionDefaults(context.Background(), UpdateCollectionDefaultsArgs{
		CollectionPath: colDir,
		Defaults: CollectionDefaults{
			Auth:           AuthConfig{"type": "bearer", "token": "inherited-tok"},
			SendCookies:    true,
			StoreCookies:   true,
			PersistCookies: true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := b.SendRequest(context.Background(), SendRequestArgs{
		Params:         SendRequestParams{Method: "GET", URL: srv.URL},
		CollectionPath: &colDir,
	}); err != nil {
		t.Fatal(err)
	}
	if seenAuth != "Bearer inherited-tok" {
		t.Fatalf("expected inherited collection auth, got %q", seenAuth)
	}

	// New backend instance loads persisted cookie from disk and sends it
	b2 := NewMigratedBackend(apiarkDir)
	if _, err := b2.SendRequest(context.Background(), SendRequestArgs{
		Params:         SendRequestParams{Method: "GET", URL: srv.URL},
		CollectionPath: &colDir,
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seenCookie, "sid=persisted-99") {
		t.Fatalf("expected persisted cookie sent from disk, got %q", seenCookie)
	}
}

func TestHardeningOAuthStateProxyPassthroughCronAndImporters(t *testing.T) {
	// 1. OAuth2 state validation
	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/callback?code=abc&state=wrong", nil)
	handleOAuthCallback("expected-123", rec, req, codeCh, errCh)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on OAuth state mismatch, got %d", rec.Code)
	}
	select {
	case <-errCh:
	default:
		t.Fatalf("expected error on state mismatch")
	}

	// 2. Proxy passthrough skips capture
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxied"))
	}))
	defer upstream.Close()

	b := NewMigratedBackend(t.TempDir())
	st, err := b.ProxyStart(context.Background(), ProxyStartArgs{Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = b.ProxyStop(context.Background()) }()
	_ = b.ProxySetPassthrough(context.Background(), ProxySetPassthroughArgs{Domains: []string{"127.0.0.1"}})
	proxyClient := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(mustParseURL(fmt.Sprintf("http://127.0.0.1:%d", st.Port)))},
	}
	resp, err := proxyClient.Get(upstream.URL + "/skip-me")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	caps, _ := b.ProxyGetCaptures(context.Background())
	if len(caps) != 0 {
		t.Fatalf("expected 0 captures for passthrough domain, got %d", len(caps))
	}

	// 3. Full 5-field cron parser
	for _, valid := range []string{"*/5 * * * *", "0 12 * * 1-5", "15 2 1 * *", "@hourly"} {
		if _, err := parseCronSchedule(valid); err != nil {
			t.Fatalf("expected valid cron %q, got error: %v", valid, err)
		}
	}
	if _, err := parseCronSchedule("not-a-cron"); err == nil {
		t.Fatalf("expected invalid cron error")
	}

	// 4. Postman / OpenAPI / Bruno importers preserve bodies, auth, params, scripts, envs
	tmp := t.TempDir()
	pmFile := filepath.Join(tmp, "pm.json")
	_ = os.WriteFile(pmFile, []byte(`{
		"info": {"name": "PM API", "schema": "https://schema.getpostman.com/json/collection/v2.1.0/collection.json"},
		"variable": [{"key": "host", "value": "https://api.test"}],
		"item": [{
			"name": "Submit Form",
			"event": [{"listen": "prerequest", "script": {"exec": ["console.log('pre');"]}}, {"listen": "test", "script": {"exec": ["ark.test('ok',()=>{});"]}}],
			"request": {
				"method": "POST",
				"url": {"raw": "{{host}}/submit", "query": [{"key": "v", "value": "1"}]},
				"auth": {"type": "bearer", "bearer": [{"key": "token", "value": "tok"}]},
				"body": {"mode": "urlencoded", "urlencoded": [{"key": "a", "value": "b"}]}
			}
		}]
	}`), 0o644)
	pmCol, err := parseImportedCollection(pmFile, "postman")
	if err != nil || len(pmCol.Environments) != 1 || len(pmCol.Requests) != 1 {
		t.Fatalf("postman import incomplete: %+v err=%v", pmCol, err)
	}
	pmReq := pmCol.Requests[0].File
	if pmReq.Body == nil || pmReq.Body.Type != "urlencoded" || pmReq.Auth["type"] != "bearer" || pmReq.Params["v"] != "1" || pmReq.PreRequestScript == nil || pmReq.Tests == nil {
		t.Fatalf("postman request dropped fields: %+v", pmReq)
	}

	oaFile := filepath.Join(tmp, "openapi.yaml")
	_ = os.WriteFile(oaFile, []byte(`
openapi: "3.0.3"
info:
  title: Pet API
servers:
  - url: https://pets.example.com
components:
  securitySchemes:
    bearerAuth:
      type: http
      scheme: bearer
  schemas:
    Pet:
      type: object
      properties:
        name:
          type: string
paths:
  /pets:
    post:
      tags: [pets]
      summary: Create Pet
      security:
        - bearerAuth: []
      parameters:
        - name: X-Trace
          in: header
          example: trace1
      requestBody:
        content:
          application/json:
            schema:
              $ref: "#/components/schemas/Pet"
`), 0o644)
	oaCol, err := parseImportedCollection(oaFile, "openapi")
	if err != nil || len(oaCol.Requests) != 1 || oaCol.Folders != 1 || len(oaCol.Environments) != 1 {
		t.Fatalf("openapi import incomplete: %+v err=%v", oaCol, err)
	}
	oaReq := oaCol.Requests[0].File
	if oaReq.Body == nil || !strings.Contains(oaReq.Body.Content, "name") || oaReq.Headers["X-Trace"] != "trace1" || oaReq.Auth["type"] != "bearer" {
		t.Fatalf("openapi request dropped fields: %+v", oaReq)
	}

	bruReq := parseBruFile(`
meta {
  name: Get Users
}
get {
  url: https://example.com/users
}
headers {
  Accept: application/json
}
params:query {
  page: 2
}
auth:bearer {
  token: bru-tok
}
body:json {
  {"hello": "world"}
}
script:pre-request {
  console.log("hi");
}
tests {
  ark.test("ok", () => {});
}
`, "fallback")
	if bruReq.Headers["Accept"] != "application/json" || bruReq.Params["page"] != "2" || bruReq.Auth["token"] != "bru-tok" || bruReq.Body == nil || bruReq.PreRequestScript == nil || bruReq.Tests == nil {
		t.Fatalf("bruno parser dropped fields: %+v", bruReq)
	}
}

func TestHardeningWebSocketAcceptAndFragmentation(t *testing.T) {
	// Start raw TCP server speaking RFC 6455 fragmented frames
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		var wsKey string
		for {
			line, err := br.ReadString('\n')
			if err != nil || strings.TrimSpace(line) == "" {
				break
			}
			if strings.HasPrefix(strings.ToLower(line), "sec-websocket-key:") {
				wsKey = strings.TrimSpace(strings.SplitN(line, ":", 2)[1])
			}
		}
		accept := computeWSAccept(wsKey)
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		// Fragment 1: FIN=0, opcode=0x1 ("hello ")
		_, _ = conn.Write(append([]byte{0x01, 6}, []byte("hello ")...))
		// Fragment 2: FIN=1, opcode=0x0 ("world")
		_, _ = conn.Write(append([]byte{0x80, 5}, []byte("world")...))
		time.Sleep(100 * time.Millisecond)
		_, _ = conn.Write([]byte{0x88, 0})
	}()

	b := NewMigratedBackend(t.TempDir())
	msgCh := make(chan string, 4)
	b.setEmitter(func(event string, payload any) {
		if event == "ws:message" {
			if msg, ok := payload.(WsMessage); ok && msg.Direction == "received" {
				msgCh <- msg.Content
			}
		}
	})
	if err := b.WsConnect(context.Background(), WsConnectArgs{
		ConnectionID: "ws-frag",
		Params:       WsConnectParams{URL: "ws://" + ln.Addr().String() + "/ws"},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-msgCh:
		if got != "hello world" {
			t.Fatalf("expected reassembled fragmented message 'hello world', got %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for fragmented WS message")
	}
}

func TestHardeningClientCertPassphrasePEM(t *testing.T) {
	// Generate encrypted RSA private key + self-signed cert in PEM format
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	encBlk, err := x509.EncryptPEMBlock(rand.Reader, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key), []byte("pass-123"), x509.PEMCipherAES256) //nolint:staticcheck
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(encBlk)

	tmp := t.TempDir()
	certFile := filepath.Join(tmp, "client.crt")
	keyFile := filepath.Join(tmp, "client.key")
	_ = os.WriteFile(certFile, certPEM, 0o600)
	_ = os.WriteFile(keyFile, keyPEM, 0o600)

	if _, err := loadClientCertificate(certFile, keyFile, "pass-123"); err != nil {
		t.Fatalf("expected encrypted PEM client cert with passphrase to load: %v", err)
	}
	if _, err := loadClientCertificate(certFile, keyFile, "wrong-pass"); err == nil {
		t.Fatalf("expected wrong passphrase to fail loading encrypted client cert")
	}
}

func mustParseURL(raw string) *url.URL {
	u, _ := url.Parse(raw)
	return u
}

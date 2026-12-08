package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/choism4/gouri/pkg/ipc"
	"github.com/choism4/gouri/pkg/migrate"
	"google.golang.org/grpc"
)

const apiarkVersion = "0.4.6"

// MigratedBackend implements all 117 ApiArk desktop IPC commands in Pure Go (CGO_ENABLED=0).
type MigratedBackend struct {
	apiarkDir   string
	emitFn      func(event string, payload any)
	newWindowFn func(label string) error

	settingsMu sync.Mutex
	settings   AppSettings

	licenseMu sync.Mutex
	license   LicenseStatus

	historyDB *sqliteHistoryDB
	auditDB   *sqliteAuditDB

	cookieMu sync.Mutex
	cookies  map[string][]CookieJarEntry // collectionPath -> cookies

	oauthMu     sync.Mutex
	oauthTokens map[string]*oauthTokenRecord

	wsMu    sync.Mutex
	wsConns map[string]*wsConnHandle

	sseMu    sync.Mutex
	sseConns map[string]func()

	mqttMu    sync.Mutex
	mqttConns map[string]*mqttClientHandle

	grpcMu      sync.Mutex
	grpcProtos  map[string]*grpcProtoBundle
	grpcConns   map[string]*grpc.ClientConn
	grpcCancels map[string][]context.CancelFunc

	mockMu      sync.Mutex
	mockServers map[string]*mockServerHandle

	monitorMu     sync.Mutex
	monitors      map[string]*monitorHandle
	monitorRes    map[string][]MonitorResult
	nextMonResID  int64

	proxyMu         sync.Mutex
	proxyServer     *http.Server
	proxyListener   net.Listener
	proxyPort       uint16
	proxyCaptures   []CapturedRequest
	proxyPass       []string
	proxyRunning    bool

	watcherMu sync.Mutex
	watchers  map[string]chan struct{}

	termMu       sync.Mutex
	termSessions map[string]*ptySession

	pluginMu      sync.Mutex
	pluginEnabled map[string]bool

	globalsMu     sync.Mutex
	scriptGlobals map[string]string
}

type oauthTokenRecord struct {
	AccessToken string
	TokenType   string
	ExpiresAt   *int64
}

type mockServerHandle struct {
	status   MockServerStatus
	server   *http.Server
	listener net.Listener
}

type monitorHandle struct {
	config MonitorConfig
	status MonitorStatus
	stopCh chan struct{}
}

// NewMigratedBackend initializes ApiArk's persistent stores under baseDir (defaults to ~/.apiark).
func NewMigratedBackend(baseDir string) *MigratedBackend {
	if baseDir == "" {
		home, _ := os.UserHomeDir()
		baseDir = filepath.Join(home, ".apiark")
	}
	_ = os.MkdirAll(baseDir, 0o755)

	b := &MigratedBackend{
		apiarkDir:     baseDir,
		settings:      loadSettingsFile(filepath.Join(baseDir, "settings.json")),
		license:       loadLicenseStatusFile(filepath.Join(baseDir, "license.key")),
		cookies:       make(map[string][]CookieJarEntry),
		oauthTokens:   make(map[string]*oauthTokenRecord),
		wsConns:       make(map[string]*wsConnHandle),
		sseConns:      make(map[string]func()),
		mqttConns:     make(map[string]*mqttClientHandle),
		grpcProtos:    make(map[string]*grpcProtoBundle),
		grpcConns:     make(map[string]*grpc.ClientConn),
		grpcCancels:   make(map[string][]context.CancelFunc),
		mockServers:   make(map[string]*mockServerHandle),
		monitors:      make(map[string]*monitorHandle),
		monitorRes:    make(map[string][]MonitorResult),
		watchers:      make(map[string]chan struct{}),
		termSessions:  make(map[string]*ptySession),
		pluginEnabled: make(map[string]bool),
		scriptGlobals: make(map[string]string),
	}
	if hdb, err := openHistoryDB(filepath.Join(baseDir, "data.db")); err == nil {
		b.historyDB = hdb
	}
	if adb, err := openAuditDB(filepath.Join(baseDir, "audit.db")); err == nil {
		b.auditDB = adb
	}
	b.loadPluginStatesFromDisk()
	return b
}

func (b *MigratedBackend) setEmitter(fn func(event string, payload any)) {
	b.emitFn = fn
}

func (b *MigratedBackend) setWindowOpener(fn func(label string) error) {
	b.newWindowFn = fn
}

func (b *MigratedBackend) emit(event string, payload any) {
	if b.emitFn != nil {
		b.emitFn(event, payload)
	}
}

func newUUID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	s := hex.EncodeToString(buf[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", s[0:8], s[8:12], s[12:16], s[16:20], s[20:32])
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func utcNowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func strPtr(s string) *string { return &s }

func jsonMarshalPretty(v any) ([]byte, error) {
	return json.MarshalIndent(v, "", "  ")
}

// MigratedCommands lists all 117 ApiArk IPC commands in exact snake_case parity with src-tauri/src/lib.rs.
var MigratedCommands = []migrate.RustCommand{
	{Name: "greet", GoMethodName: "Greet"},
	{Name: "send_request", GoMethodName: "SendRequest"},
	{Name: "send_request_with_scripts", GoMethodName: "SendRequestWithScripts"},
	{Name: "read_full_response", GoMethodName: "ReadFullResponse"},
	// Collections
	{Name: "open_collection", GoMethodName: "OpenCollection"},
	{Name: "read_request_file", GoMethodName: "ReadRequestFile"},
	{Name: "save_request_file", GoMethodName: "SaveRequestFile"},
	{Name: "create_request", GoMethodName: "CreateRequest"},
	{Name: "create_folder", GoMethodName: "CreateFolder"},
	{Name: "delete_item", GoMethodName: "DeleteItem"},
	{Name: "rename_item", GoMethodName: "RenameItem"},
	{Name: "save_folder_order", GoMethodName: "SaveFolderOrder"},
	{Name: "create_sample_collection", GoMethodName: "CreateSampleCollection"},
	{Name: "create_collection", GoMethodName: "CreateCollection"},
	{Name: "get_collection_defaults", GoMethodName: "GetCollectionDefaults"},
	{Name: "update_collection_defaults", GoMethodName: "UpdateCollectionDefaults"},
	// Migration
	{Name: "check_collection_version", GoMethodName: "CheckCollectionVersion"},
	{Name: "migrate_collection", GoMethodName: "MigrateCollection"},
	// Backup
	{Name: "export_app_state", GoMethodName: "ExportAppState"},
	{Name: "import_app_state", GoMethodName: "ImportAppState"},
	// Environments
	{Name: "load_environments", GoMethodName: "LoadEnvironments"},
	{Name: "save_environment", GoMethodName: "SaveEnvironment"},
	{Name: "get_resolved_variables", GoMethodName: "GetResolvedVariables"},
	{Name: "load_root_dotenv", GoMethodName: "LoadRootDotenv"},
	// History
	{Name: "get_history", GoMethodName: "GetHistory"},
	{Name: "search_history", GoMethodName: "SearchHistory"},
	{Name: "clear_history", GoMethodName: "ClearHistory"},
	{Name: "delete_history_entry", GoMethodName: "DeleteHistoryEntry"},
	// cURL
	{Name: "parse_curl_command", GoMethodName: "ParseCurlCommand"},
	{Name: "export_curl_command", GoMethodName: "ExportCurlCommand"},
	// State persistence
	{Name: "load_persisted_state", GoMethodName: "LoadPersistedState"},
	{Name: "save_persisted_state", GoMethodName: "SavePersistedState"},
	// Runner
	{Name: "run_collection_command", GoMethodName: "RunCollectionCommand"},
	// WebSocket
	{Name: "ws_connect", GoMethodName: "WsConnect"},
	{Name: "ws_send", GoMethodName: "WsSend"},
	{Name: "ws_disconnect", GoMethodName: "WsDisconnect"},
	// SSE
	{Name: "sse_connect", GoMethodName: "SseConnect"},
	{Name: "sse_disconnect", GoMethodName: "SseDisconnect"},
	// OAuth
	{Name: "oauth_start_flow", GoMethodName: "OauthStartFlow"},
	{Name: "oauth_get_token_status", GoMethodName: "OauthGetTokenStatus"},
	{Name: "oauth_clear_token", GoMethodName: "OauthClearToken"},
	// Import/Export
	{Name: "detect_import_format", GoMethodName: "DetectImportFormat"},
	{Name: "import_preview", GoMethodName: "ImportPreview"},
	{Name: "import_collection", GoMethodName: "ImportCollection"},
	{Name: "import_environment", GoMethodName: "ImportEnvironment"},
	{Name: "export_collection", GoMethodName: "ExportCollection"},
	// Settings
	{Name: "get_settings", GoMethodName: "GetSettings"},
	{Name: "update_settings", GoMethodName: "UpdateSettings"},
	// Watcher
	{Name: "watch_collection", GoMethodName: "WatchCollection"},
	{Name: "unwatch_collection", GoMethodName: "UnwatchCollection"},
	// gRPC
	{Name: "grpc_load_proto", GoMethodName: "GrpcLoadProto"},
	{Name: "grpc_call_unary", GoMethodName: "GrpcCallUnary"},
	{Name: "grpc_call_server_stream", GoMethodName: "GrpcCallServerStream"},
	{Name: "grpc_call_client_stream", GoMethodName: "GrpcCallClientStream"},
	{Name: "grpc_call_bidi_stream", GoMethodName: "GrpcCallBidiStream"},
	{Name: "grpc_disconnect", GoMethodName: "GrpcDisconnect"},
	// Cookie Jar
	{Name: "get_cookie_jar", GoMethodName: "GetCookieJar"},
	{Name: "delete_cookie", GoMethodName: "DeleteCookie"},
	{Name: "clear_cookie_jar", GoMethodName: "ClearCookieJar"},
	// Mock Server
	{Name: "start_mock_server", GoMethodName: "StartMockServer"},
	{Name: "stop_mock_server", GoMethodName: "StopMockServer"},
	{Name: "list_mock_servers", GoMethodName: "ListMockServers"},
	// Docs
	{Name: "generate_docs", GoMethodName: "GenerateDocs"},
	{Name: "preview_docs", GoMethodName: "PreviewDocs"},
	// Monitor/Scheduler
	{Name: "create_monitor", GoMethodName: "CreateMonitor"},
	{Name: "delete_monitor", GoMethodName: "DeleteMonitor"},
	{Name: "toggle_monitor", GoMethodName: "ToggleMonitor"},
	{Name: "list_monitors", GoMethodName: "ListMonitors"},
	{Name: "get_monitor_results", GoMethodName: "GetMonitorResults"},
	// Trash
	{Name: "list_trash", GoMethodName: "ListTrash"},
	{Name: "restore_from_trash", GoMethodName: "RestoreFromTrash"},
	{Name: "empty_trash", GoMethodName: "EmptyTrash"},
	// License
	{Name: "get_license_status", GoMethodName: "GetLicenseStatus"},
	{Name: "activate_license", GoMethodName: "ActivateLicense"},
	{Name: "deactivate_license", GoMethodName: "DeactivateLicense"},
	// Window
	{Name: "open_new_window", GoMethodName: "OpenNewWindow"},
	// Socket.IO
	{Name: "socketio_build_url", GoMethodName: "SocketioBuildURL"},
	// MQTT
	{Name: "mqtt_connect", GoMethodName: "MqttConnect"},
	{Name: "mqtt_subscribe", GoMethodName: "MqttSubscribe"},
	{Name: "mqtt_publish", GoMethodName: "MqttPublish"},
	{Name: "mqtt_disconnect", GoMethodName: "MqttDisconnect"},
	// Proxy capture
	{Name: "proxy_start", GoMethodName: "ProxyStart"},
	{Name: "proxy_stop", GoMethodName: "ProxyStop"},
	{Name: "proxy_status", GoMethodName: "ProxyStatus"},
	{Name: "proxy_get_captures", GoMethodName: "ProxyGetCaptures"},
	{Name: "proxy_clear_captures", GoMethodName: "ProxyClearCaptures"},
	{Name: "proxy_set_passthrough", GoMethodName: "ProxySetPassthrough"},
	{Name: "proxy_generate_ca", GoMethodName: "ProxyGenerateCa"},
	{Name: "proxy_get_ca_cert", GoMethodName: "ProxyGetCaCert"},
	{Name: "proxy_ca_exists", GoMethodName: "ProxyCaExists"},
	// Plugins
	{Name: "list_plugins", GoMethodName: "ListPlugins"},
	{Name: "toggle_plugin", GoMethodName: "TogglePlugin"},
	{Name: "uninstall_plugin", GoMethodName: "UninstallPlugin"},
	{Name: "install_plugin", GoMethodName: "InstallPlugin"},
	// AI
	{Name: "ai_chat", GoMethodName: "AiChat"},
	{Name: "ai_generate_request", GoMethodName: "AiGenerateRequest"},
	{Name: "ai_generate_tests", GoMethodName: "AiGenerateTests"},
	// Audit
	{Name: "audit_get_logs", GoMethodName: "AuditGetLogs"},
	{Name: "audit_clear", GoMethodName: "AuditClear"},
	{Name: "audit_log_action", GoMethodName: "AuditLogAction"},
	// Terminal
	{Name: "terminal_create", GoMethodName: "TerminalCreate"},
	{Name: "terminal_write", GoMethodName: "TerminalWrite"},
	{Name: "terminal_resize", GoMethodName: "TerminalResize"},
	{Name: "terminal_close", GoMethodName: "TerminalClose"},
	// Updater/rollback
	{Name: "list_rollback_versions", GoMethodName: "ListRollbackVersions"},
	{Name: "backup_current_binary", GoMethodName: "BackupCurrentBinary"},
	{Name: "clear_backups", GoMethodName: "ClearBackups"},
	{Name: "get_install_type", GoMethodName: "GetInstallType"},
	// Git
	{Name: "git_status", GoMethodName: "GitStatus"},
	{Name: "git_stage", GoMethodName: "GitStage"},
	{Name: "git_unstage", GoMethodName: "GitUnstage"},
	{Name: "git_commit", GoMethodName: "GitCommit"},
	{Name: "git_push", GoMethodName: "GitPush"},
	{Name: "git_pull", GoMethodName: "GitPull"},
	{Name: "git_diff", GoMethodName: "GitDiff"},
	{Name: "git_log", GoMethodName: "GitLog"},
	{Name: "git_init", GoMethodName: "GitInit"},
}

// RegisterMigratedCommands binds all 117 ApiArk commands onto the Gouri IPC router.
func RegisterMigratedCommands(r *ipc.Router, b *MigratedBackend) error {
	return migrate.BindMigratedStruct(r, b, MigratedCommands)
}

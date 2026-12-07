package main

import (
	"encoding/json"
)

// KeyValuePair matches ApiArk's KeyValuePair in both Rust and TypeScript.
type KeyValuePair struct {
	ID        string  `json:"id" yaml:"id,omitempty"`
	Key       string  `json:"key" yaml:"key"`
	Value     string  `json:"value" yaml:"value"`
	Enabled   bool    `json:"enabled" yaml:"enabled"`
	ValueType *string `json:"valueType,omitempty" yaml:"valueType,omitempty"`
}

// RequestBody matches Rust RequestBody.
type RequestBody struct {
	Type     string         `json:"type" yaml:"type"`
	Content  string         `json:"content" yaml:"content"`
	FormData []KeyValuePair `json:"formData" yaml:"formData,omitempty"`
}

// AuthConfig represents the discriminated union matching Rust's #[serde(tag = "type", rename_all = "kebab-case")].
type AuthConfig map[string]any

// ProxyConfig matches Rust ProxyConfig.
type ProxyConfig struct {
	URL      string  `json:"url"`
	Username *string `json:"username,omitempty"`
	Password *string `json:"password,omitempty"`
}

// SendRequestParams matches Rust SendRequestParams.
type SendRequestParams struct {
	Method               string            `json:"method"`
	URL                  string            `json:"url"`
	Headers              []KeyValuePair    `json:"headers"`
	Params               []KeyValuePair    `json:"params"`
	Body                 *RequestBody      `json:"body,omitempty"`
	Auth                 AuthConfig        `json:"auth,omitempty"`
	Proxy                *ProxyConfig      `json:"proxy,omitempty"`
	TimeoutMs            *uint64           `json:"timeoutMs,omitempty"`
	FollowRedirects      *bool             `json:"followRedirects,omitempty"`
	VerifySSL            *bool             `json:"verifySsl,omitempty"`
	Cookies              map[string]string `json:"cookies,omitempty"`
	CaCertPath           *string           `json:"caCertPath,omitempty"`
	ClientCertPath       *string           `json:"clientCertPath,omitempty"`
	ClientKeyPath        *string           `json:"clientKeyPath,omitempty"`
	ClientCertPassphrase *string           `json:"clientCertPassphrase,omitempty"`
}

// CookieData matches Rust CookieData.
type CookieData struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   *string `json:"domain,omitempty"`
	Path     *string `json:"path,omitempty"`
	Expires  *string `json:"expires,omitempty"`
	HTTPOnly bool    `json:"httpOnly"`
	Secure   bool    `json:"secure"`
}

// ResponseData matches Rust ResponseData.
type ResponseData struct {
	Status     uint16         `json:"status"`
	StatusText string         `json:"statusText"`
	Headers    []KeyValuePair `json:"headers"`
	Cookies    []CookieData   `json:"cookies"`
	Body       string         `json:"body"`
	TimeMs     uint64         `json:"timeMs"`
	SizeBytes  uint64         `json:"sizeBytes"`
	Truncated  *bool          `json:"truncated,omitempty"`
	FullSize   *uint64        `json:"fullSize,omitempty"`
	TempPath   *string        `json:"tempPath,omitempty"`
}

// HttpError matches Rust HttpError (serialized as JSON string in error returns).
type HttpError struct {
	ErrorType  string  `json:"errorType"`
	Message    string  `json:"message"`
	Suggestion *string `json:"suggestion,omitempty"`
}

func (e HttpError) Error() string {
	b, _ := json.Marshal(e)
	return string(b)
}

// TestResult matches Rust TestResult.
type TestResult struct {
	Name   string  `json:"name"`
	Passed bool    `json:"passed"`
	Error  *string `json:"error,omitempty"`
}

// ConsoleEntry matches Rust ConsoleEntry.
type ConsoleEntry struct {
	Level   string `json:"level"`
	Message string `json:"message"`
}

// AssertionResult matches Rust AssertionResult.
type AssertionResult struct {
	Path     string `json:"path"`
	Operator string `json:"operator"`
	Expected any    `json:"expected"`
	Actual   any    `json:"actual"`
	Passed   bool   `json:"passed"`
}

// ScriptedResponseData matches Rust ScriptedResponseData (flattens ResponseData).
type ScriptedResponseData struct {
	Status           uint16             `json:"status"`
	StatusText       string             `json:"statusText"`
	Headers          []KeyValuePair     `json:"headers"`
	Cookies          []CookieData       `json:"cookies"`
	Body             string             `json:"body"`
	TimeMs           uint64             `json:"timeMs"`
	SizeBytes        uint64             `json:"sizeBytes"`
	Truncated        *bool              `json:"truncated,omitempty"`
	FullSize         *uint64            `json:"fullSize,omitempty"`
	TempPath         *string            `json:"tempPath,omitempty"`
	TestResults      []TestResult       `json:"testResults"`
	AssertionResults []AssertionResult  `json:"assertionResults"`
	ConsoleOutput    []ConsoleEntry     `json:"consoleOutput"`
	EnvMutations     map[string]*string `json:"envMutations"`
}

// CollectionDefaults matches Rust CollectionDefaults.
type CollectionDefaults struct {
	Auth           AuthConfig `json:"auth,omitempty" yaml:"auth,omitempty"`
	SendCookies    bool       `json:"sendCookies" yaml:"sendCookies"`
	StoreCookies   bool       `json:"storeCookies" yaml:"storeCookies"`
	PersistCookies bool       `json:"persistCookies" yaml:"persistCookies"`
}

// CollectionConfig matches .apiark/apiark.yaml.
type CollectionConfig struct {
	Name     string             `json:"name" yaml:"name"`
	Version  uint32             `json:"version" yaml:"version"`
	Defaults CollectionDefaults `json:"defaults" yaml:"defaults,omitempty"`
}

// FolderConfig matches _folder.yaml.
type FolderConfig struct {
	Name  *string    `json:"name,omitempty" yaml:"name,omitempty"`
	Auth  AuthConfig `json:"auth,omitempty" yaml:"auth,omitempty"`
	Order []string   `json:"order,omitempty" yaml:"order,omitempty"`
}

// RequestBodyFile matches on-disk YAML body block.
type RequestBodyFile struct {
	Type    string `json:"type" yaml:"type"`
	Content string `json:"content" yaml:"content"`
}

// RequestFile matches on-disk YAML request file and frontend RequestFile.
type RequestFile struct {
	Name               string            `json:"name" yaml:"name"`
	Method             string            `json:"method" yaml:"method"`
	URL                string            `json:"url" yaml:"url"`
	Protocol           *string           `json:"protocol,omitempty" yaml:"protocol,omitempty"`
	Description        *string           `json:"description,omitempty" yaml:"description,omitempty"`
	Headers            map[string]string `json:"headers" yaml:"headers,omitempty"`
	Auth               AuthConfig        `json:"auth,omitempty" yaml:"auth,omitempty"`
	Body               *RequestBodyFile  `json:"body,omitempty" yaml:"body,omitempty"`
	Params             map[string]string `json:"params,omitempty" yaml:"params,omitempty"`
	Assert             any               `json:"assert,omitempty" yaml:"assert,omitempty"`
	Tests              *string           `json:"tests,omitempty" yaml:"tests,omitempty"`
	PreRequestScript   *string           `json:"preRequestScript,omitempty" yaml:"preRequestScript,omitempty"`
	PostResponseScript *string           `json:"postResponseScript,omitempty" yaml:"postResponseScript,omitempty"`
	Cookies            map[string]string `json:"cookies,omitempty" yaml:"cookies,omitempty"`
}

// CollectionNode matches the tagged CollectionNode enum.
type CollectionNode struct {
	Type      string           `json:"type"`
	Name      string           `json:"name"`
	Path      string           `json:"path"`
	Children  []CollectionNode `json:"children,omitempty"`
	Method    string           `json:"method,omitempty"`
	IsGraphql bool             `json:"isGraphql,omitempty"`
	Protocol  *string          `json:"protocol,omitempty"`
}

// VersionStatus matches Rust VersionStatus.
type VersionStatus struct {
	CollectionVersion uint32 `json:"collectionVersion"`
	CurrentVersion    uint32 `json:"currentVersion"`
	NeedsMigration    bool   `json:"needsMigration"`
	IsNewer           bool   `json:"isNewer"`
}

// EnvironmentData matches Rust EnvironmentData.
type EnvironmentData struct {
	Name      string            `json:"name" yaml:"name"`
	Variables map[string]string `json:"variables" yaml:"variables"`
	Secrets   []string          `json:"secrets" yaml:"secrets,omitempty"`
	Scope     *string           `json:"scope,omitempty" yaml:"scope,omitempty"`
}

// HistoryEntry matches Rust HistoryEntry.
type HistoryEntry struct {
	ID             int64   `json:"id"`
	Method         string  `json:"method"`
	URL            string  `json:"url"`
	Status         *int    `json:"status,omitempty"`
	StatusText     *string `json:"statusText,omitempty"`
	TimeMs         *int64  `json:"timeMs,omitempty"`
	SizeBytes      *int64  `json:"sizeBytes,omitempty"`
	Timestamp      string  `json:"timestamp"`
	CollectionPath *string `json:"collectionPath,omitempty"`
	RequestName    *string `json:"requestName,omitempty"`
	RequestJSON    string  `json:"requestJson"`
}

// AuditEntry matches Rust AuditEntry.
type AuditEntry struct {
	ID        int64  `json:"id"`
	Action    string `json:"action"`
	Target    string `json:"target"`
	Detail    string `json:"detail"`
	Timestamp string `json:"timestamp"`
}

// ParsedCurlRequest matches Rust ParsedCurlRequest.
type ParsedCurlRequest struct {
	Method          string            `json:"method"`
	URL             string            `json:"url"`
	Headers         map[string]string `json:"headers"`
	Body            *string           `json:"body"`
	BodyType        *string           `json:"bodyType"`
	AuthBasic       *[2]string        `json:"authBasic"`
	VerifySSL       bool              `json:"verifySsl"`
	FollowRedirects bool              `json:"followRedirects"`
}

// AppSettings matches Rust AppSettings.
type AppSettings struct {
	Theme                string  `json:"theme"`
	AccentColor          string  `json:"accentColor"`
	ProxyURL             *string `json:"proxyUrl"`
	ProxyUsername        *string `json:"proxyUsername"`
	ProxyPassword        *string `json:"proxyPassword"`
	VerifySSL            bool    `json:"verifySsl"`
	FollowRedirects      bool    `json:"followRedirects"`
	TimeoutMs            uint64  `json:"timeoutMs"`
	SidebarWidth         uint32  `json:"sidebarWidth"`
	OnboardingComplete   bool    `json:"onboardingComplete"`
	CrashReportsEnabled  *bool   `json:"crashReportsEnabled"`
	CaCertPath           *string `json:"caCertPath"`
	ClientCertPath       *string `json:"clientCertPath"`
	ClientKeyPath        *string `json:"clientKeyPath"`
	ClientCertPassphrase *string `json:"clientCertPassphrase"`
	UpdateChannel        string  `json:"updateChannel"`
	AiEndpoint           *string `json:"aiEndpoint"`
	AiAPIKey             *string `json:"aiApiKey"`
	AiModel              *string `json:"aiModel"`
	PanelRatio           float64 `json:"panelRatio"`
	Layout               string  `json:"layout"`
}

func defaultAppSettings() AppSettings {
	return AppSettings{
		Theme:           "dark",
		AccentColor:     "indigo",
		VerifySSL:       true,
		FollowRedirects: true,
		TimeoutMs:       30000,
		SidebarWidth:    256,
		UpdateChannel:   "stable",
		PanelRatio:      0.5,
		Layout:          "horizontal",
	}
}

// PersistedTab matches Rust PersistedTab.
type PersistedTab struct {
	FilePath       string `json:"filePath"`
	CollectionPath string `json:"collectionPath"`
}

// WindowState matches Rust WindowState.
type WindowState struct {
	X         int32  `json:"x"`
	Y         int32  `json:"y"`
	Width     uint32 `json:"width"`
	Height    uint32 `json:"height"`
	Maximized bool   `json:"maximized"`
}

// PersistedState matches Rust PersistedState.
type PersistedState struct {
	Tabs           []PersistedTab `json:"tabs"`
	ActiveTabIndex *int           `json:"activeTabIndex"`
	WindowState    *WindowState   `json:"windowState,omitempty"`
	Collections    []string       `json:"collections,omitempty"`
}

// LicenseStatus matches Rust LicenseStatus.
type LicenseStatus struct {
	Tier        string  `json:"tier"`
	Email       *string `json:"email"`
	ExpiresAt   *string `json:"expiresAt"`
	Seats       *uint32 `json:"seats"`
	GracePeriod bool    `json:"gracePeriod"`
	Valid       bool    `json:"valid"`
}

// ExportSummary matches Rust ExportSummary.
type ExportSummary struct {
	Path          string   `json:"path"`
	FilesIncluded []string `json:"filesIncluded"`
}

// ImportSummary matches Rust ImportSummary.
type ImportSummary struct {
	FilesRestored  []string `json:"filesRestored"`
	HistoryEntries *string  `json:"historyEntries"`
}

// TrashItem matches Rust TrashItem.
type TrashItem struct {
	Name           string `json:"name"`
	CollectionName string `json:"collectionName"`
	TrashPath      string `json:"trashPath"`
	DeletedAt      string `json:"deletedAt"`
	IsFolder       bool   `json:"isFolder"`
}

// CookieJarEntry matches Rust CookieEntry / CookieJarEntry.
type CookieJarEntry struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Expires  *string `json:"expires,omitempty"`
	HTTPOnly bool    `json:"httpOnly"`
	Secure   bool    `json:"secure"`
	SameSite *string `json:"sameSite,omitempty"`
}

// OAuthTokenStatus matches Rust OAuthTokenStatus.
type OAuthTokenStatus struct {
	HasToken  bool    `json:"hasToken"`
	IsExpired bool    `json:"isExpired"`
	ExpiresAt *int64  `json:"expiresAt"`
	TokenType *string `json:"tokenType"`
}

// ImportWarning matches Rust ImportWarning.
type ImportWarning struct {
	ItemName string `json:"itemName"`
	Message  string `json:"message"`
}

// ImportPreview matches Rust ImportPreview.
type ImportPreview struct {
	CollectionName   string          `json:"collectionName"`
	RequestCount     int             `json:"requestCount"`
	FolderCount      int             `json:"folderCount"`
	EnvironmentCount int             `json:"environmentCount"`
	Warnings         []ImportWarning `json:"warnings"`
}

// RunConfig matches Rust RunConfig.
type RunConfig struct {
	CollectionPath  string  `json:"collectionPath"`
	FolderPath      *string `json:"folderPath,omitempty"`
	EnvironmentName *string `json:"environmentName,omitempty"`
	DelayMs         uint64  `json:"delayMs"`
	Iterations      uint32  `json:"iterations"`
	DataFile        *string `json:"dataFile,omitempty"`
	StopOnError     bool    `json:"stopOnError"`
}

// RequestRunResult matches Rust RequestRunResult.
type RequestRunResult struct {
	Name            string  `json:"name"`
	Method          string  `json:"method"`
	URL             string  `json:"url"`
	Status          *uint16 `json:"status,omitempty"`
	TimeMs          *uint64 `json:"timeMs,omitempty"`
	Passed          bool    `json:"passed"`
	TestCount       int     `json:"testCount"`
	TestPassed      int     `json:"testPassed"`
	AssertionCount  int     `json:"assertionCount"`
	AssertionPassed int     `json:"assertionPassed"`
	Error           *string `json:"error,omitempty"`
}

// IterationResult matches Rust IterationResult.
type IterationResult struct {
	Iteration uint32             `json:"iteration"`
	Results   []RequestRunResult `json:"results"`
}

// RunSummary matches Rust RunSummary.
type RunSummary struct {
	TotalRequests int               `json:"totalRequests"`
	TotalPassed   int               `json:"totalPassed"`
	TotalFailed   int               `json:"totalFailed"`
	TotalTimeMs   uint64            `json:"totalTimeMs"`
	Iterations    []IterationResult `json:"iterations"`
}

// RunProgress matches Rust RunProgress.
type RunProgress struct {
	RunID         string           `json:"runId"`
	Iteration     uint32           `json:"iteration"`
	RequestIndex  int              `json:"requestIndex"`
	TotalRequests int              `json:"totalRequests"`
	Result        RequestRunResult `json:"result"`
}

// WsConnectParams matches Rust WsConnectParams.
type WsConnectParams struct {
	URL       string         `json:"url"`
	Headers   []KeyValuePair `json:"headers"`
	Protocols []string       `json:"protocols"`
}

// WsMessage matches Rust WsMessage.
type WsMessage struct {
	ConnectionID string `json:"connectionId"`
	Direction    string `json:"direction"`
	Content      string `json:"content"`
	MessageType  string `json:"messageType"`
	Timestamp    string `json:"timestamp"`
	SizeBytes    uint64 `json:"sizeBytes"`
}

// WsStatus matches Rust WsStatus.
type WsStatus struct {
	ConnectionID string  `json:"connectionId"`
	State        string  `json:"state"`
	Error        *string `json:"error,omitempty"`
}

// SseConnectParams matches Rust SseConnectParams.
type SseConnectParams struct {
	URL     string         `json:"url"`
	Headers []KeyValuePair `json:"headers"`
}

// SseEvent matches Rust SseEvent.
type SseEvent struct {
	ConnectionID string  `json:"connectionId"`
	EventType    string  `json:"eventType"`
	Data         string  `json:"data"`
	ID           *string `json:"id,omitempty"`
	Timestamp    string  `json:"timestamp"`
}

// SseStatus matches Rust SseStatus.
type SseStatus struct {
	ConnectionID string  `json:"connectionId"`
	State        string  `json:"state"`
	Error        *string `json:"error,omitempty"`
}

// GrpcMethodInfo matches Rust GrpcMethodInfo.
type GrpcMethodInfo struct {
	Name       string `json:"name"`
	FullName   string `json:"fullName"`
	InputType  string `json:"inputType"`
	OutputType string `json:"outputType"`
	CallType   string `json:"callType"`
}

// GrpcServiceInfo matches Rust GrpcServiceInfo.
type GrpcServiceInfo struct {
	Name     string           `json:"name"`
	FullName string           `json:"fullName"`
	Methods  []GrpcMethodInfo `json:"methods"`
}

// GrpcMetadataEntry matches Rust GrpcMetadataEntry.
type GrpcMetadataEntry struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// GrpcResponse matches Rust GrpcResponse.
type GrpcResponse struct {
	StatusCode    int32               `json:"statusCode"`
	StatusMessage string              `json:"statusMessage"`
	Body          string              `json:"body"`
	TimeMs        uint64              `json:"timeMs"`
	Metadata      []GrpcMetadataEntry `json:"metadata"`
}

// MockServerConfig matches Rust MockServerConfig.
type MockServerConfig struct {
	CollectionPath string  `json:"collectionPath"`
	Port           uint16  `json:"port"`
	LatencyMs      uint64  `json:"latencyMs"`
	ErrorRate      float64 `json:"errorRate"`
}

// MockEndpoint matches Rust MockEndpoint.
type MockEndpoint struct {
	Method      string `json:"method"`
	Path        string `json:"path"`
	Status      uint16 `json:"status"`
	Body        string `json:"body"`
	ContentType string `json:"contentType"`
}

// MockServerStatus matches Rust MockServerStatus.
type MockServerStatus struct {
	ID             string         `json:"id"`
	CollectionName string         `json:"collectionName"`
	Port           uint16         `json:"port"`
	Endpoints      []MockEndpoint `json:"endpoints"`
	Running        bool           `json:"running"`
}

// MockRequestLog matches Rust MockRequestLog.
type MockRequestLog struct {
	Method    string `json:"method"`
	Path      string `json:"path"`
	Status    uint16 `json:"status"`
	TimeMs    uint64 `json:"timeMs"`
	Timestamp string `json:"timestamp"`
}

// MonitorConfig matches Rust MonitorConfig.
type MonitorConfig struct {
	Name            string  `json:"name"`
	CollectionPath  string  `json:"collectionPath"`
	FolderPath      *string `json:"folderPath,omitempty"`
	EnvironmentName *string `json:"environmentName,omitempty"`
	CronExpression  string  `json:"cronExpression"`
	NotifyOnFailure bool    `json:"notifyOnFailure"`
	WebhookURL      *string `json:"webhookUrl,omitempty"`
}

// MonitorStatus matches Rust MonitorStatus.
type MonitorStatus struct {
	ID             string  `json:"id"`
	Name           string  `json:"name"`
	CollectionPath string  `json:"collectionPath"`
	CronExpression string  `json:"cronExpression"`
	Enabled        bool    `json:"enabled"`
	LastRun        *string `json:"lastRun,omitempty"`
	LastStatus     *string `json:"lastStatus,omitempty"`
	RunCount       uint32  `json:"runCount"`
}

// MonitorResult matches Rust MonitorResult.
type MonitorResult struct {
	ID            int64   `json:"id"`
	MonitorID     string  `json:"monitorId"`
	Timestamp     string  `json:"timestamp"`
	TotalRequests int     `json:"totalRequests"`
	TotalPassed   int     `json:"totalPassed"`
	TotalFailed   int     `json:"totalFailed"`
	TotalTimeMs   uint64  `json:"totalTimeMs"`
	Status        string  `json:"status"`
	Error         *string `json:"error,omitempty"`
}

// MqttConnectParams matches Rust MqttConnectParams.
type MqttConnectParams struct {
	BrokerURL     string  `json:"brokerUrl"`
	Port          uint16  `json:"port"`
	ClientID      string  `json:"clientId"`
	Username      *string `json:"username,omitempty"`
	Password      *string `json:"password,omitempty"`
	KeepAliveSecs *uint16 `json:"keepAliveSecs,omitempty"`
}

// MqttMessage matches Rust MqttMessage.
type MqttMessage struct {
	Topic     string `json:"topic"`
	Payload   string `json:"payload"`
	Qos       uint8  `json:"qos"`
	Retain    bool   `json:"retain"`
	Timestamp string `json:"timestamp"`
}

// CapturedRequest matches Rust CapturedRequest.
type CapturedRequest struct {
	ID              string            `json:"id"`
	Method          string            `json:"method"`
	URL             string            `json:"url"`
	RequestHeaders  map[string]string `json:"requestHeaders"`
	RequestBody     *string           `json:"requestBody"`
	Status          *uint16           `json:"status"`
	ResponseHeaders map[string]string `json:"responseHeaders"`
	ResponseBody    *string           `json:"responseBody"`
	TimeMs          uint64            `json:"timeMs"`
	Timestamp       string            `json:"timestamp"`
}

// ProxyStatus matches Rust ProxyStatus.
type ProxyStatus struct {
	Running      bool   `json:"running"`
	Port         uint16 `json:"port"`
	CaptureCount int    `json:"captureCount"`
}

// PluginManifest matches Rust PluginManifest.
type PluginManifest struct {
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Description string   `json:"description"`
	Author      string   `json:"author"`
	Runtime     string   `json:"runtime"`
	Entry       string   `json:"entry"`
	Hooks       []string `json:"hooks"`
}

// PluginInfo matches Rust PluginInfo.
type PluginInfo struct {
	Manifest PluginManifest `json:"manifest"`
	Path     string         `json:"path"`
	Enabled  bool           `json:"enabled"`
}

// AiGenerateParams matches Rust AiGenerateParams.
type AiGenerateParams struct {
	Prompt   string  `json:"prompt"`
	Context  *string `json:"context,omitempty"`
	APIKey   string  `json:"apiKey"`
	Endpoint string  `json:"endpoint"`
	Model    string  `json:"model"`
}

// AiGeneratedRequest matches Rust AiGeneratedRequest.
type AiGeneratedRequest struct {
	Name        string            `json:"name"`
	Method      string            `json:"method"`
	URL         string            `json:"url"`
	Headers     map[string]string `json:"headers"`
	Body        *string           `json:"body"`
	BodyType    *string           `json:"bodyType"`
	Description *string           `json:"description"`
}

// AiGeneratedTests matches Rust AiGeneratedTests.
type AiGeneratedTests struct {
	Tests      string  `json:"tests"`
	Assertions *string `json:"assertions"`
}

// AiChatResponse matches Rust AiChatResponse.
type AiChatResponse struct {
	Message          string              `json:"message"`
	GeneratedRequest *AiGeneratedRequest `json:"generatedRequest"`
}

// GitChange matches Rust GitChange.
type GitChange struct {
	Path   string `json:"path"`
	Status string `json:"status"`
	Staged bool   `json:"staged"`
}

// GitStatus matches Rust GitStatus.
type GitStatus struct {
	IsRepo  bool        `json:"isRepo"`
	Branch  string      `json:"branch"`
	IsClean bool        `json:"isClean"`
	Ahead   int         `json:"ahead"`
	Behind  int         `json:"behind"`
	Changes []GitChange `json:"changes"`
}

// GitLogEntry matches Rust GitLogEntry.
type GitLogEntry struct {
	Hash    string `json:"hash"`
	Message string `json:"message"`
	Author  string `json:"author"`
	Date    string `json:"date"`
}

// FileChangeEvent matches Rust FileChangeEvent.
type FileChangeEvent struct {
	Path           string `json:"path"`
	ChangeType     string `json:"changeType"`
	CollectionPath string `json:"collectionPath"`
}

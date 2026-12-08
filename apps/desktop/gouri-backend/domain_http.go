package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"math/rand"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	ntlmssp "github.com/Azure/go-ntlmssp"
	"github.com/dop251/goja"
	"gopkg.in/yaml.v3"
	pkcs12 "software.sslmate.com/src/go-pkcs12"
)

const maxInlineResponseBytes = 1024 * 1024 // 1 MB truncation threshold matching Rust backend

type SendRequestArgs struct {
	Params         SendRequestParams `json:"params"`
	Variables      map[string]string `json:"variables"`
	CollectionPath *string           `json:"collectionPath"`
	RequestName    *string           `json:"requestName"`
}

type SendRequestWithScriptsArgs struct {
	Params             SendRequestParams `json:"params"`
	Variables          map[string]string `json:"variables"`
	CollectionPath     *string           `json:"collectionPath"`
	RequestName        *string           `json:"requestName"`
	PreRequestScript   *string           `json:"preRequestScript"`
	PostResponseScript *string           `json:"postResponseScript"`
	TestScript         *string           `json:"testScript"`
	AssertionsYaml     *string           `json:"assertionsYaml"`
}

type ReadFullResponseArgs struct {
	Path string `json:"path"`
}

var interpolationRe = regexp.MustCompile(`\{\{\s*([^}]+?)\s*\}\}`)

func interpolateString(input string, vars map[string]string) string {
	if !strings.Contains(input, "{{") {
		return input
	}
	return interpolationRe.ReplaceAllStringFunc(input, func(match string) string {
		sub := interpolationRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		key := strings.TrimSpace(sub[1])
		if val, ok := resolveDynamicVar(key); ok {
			return val
		}
		if vars != nil {
			if val, ok := vars[key]; ok {
				return val
			}
		}
		return match
	})
}

func resolveDynamicVar(key string) (string, bool) {
	switch key {
	case "$guid", "$uuid", "$randomUUID":
		return newUUID(), true
	case "$timestamp":
		return strconv.FormatInt(time.Now().Unix(), 10), true
	case "$isoTimestamp":
		return time.Now().UTC().Format(time.RFC3339), true
	case "$randomInt":
		return strconv.Itoa(rand.Intn(1000)), true
	case "$randomEmail":
		return fmt.Sprintf("user%d@example.com", rand.Intn(100000)), true
	case "$randomName", "$randomFullName":
		names := []string{"Ada Lovelace", "Grace Hopper", "Alan Turing", "Ken Thompson", "Rob Pike"}
		return names[rand.Intn(len(names))], true
	case "$randomString":
		return strings.ReplaceAll(newUUID(), "-", "")[:12], true
	case "$randomBoolean":
		if rand.Intn(2) == 0 {
			return "false", true
		}
		return "true", true
	default:
		if strings.HasPrefix(key, "$env.") {
			return os.Getenv(strings.TrimPrefix(key, "$env.")), true
		}
		return "", false
	}
}

func interpolateParams(p SendRequestParams, vars map[string]string) SendRequestParams {
	out := p
	out.URL = interpolateString(p.URL, vars)
	out.Headers = make([]KeyValuePair, len(p.Headers))
	for i, h := range p.Headers {
		h.Key = interpolateString(h.Key, vars)
		h.Value = interpolateString(h.Value, vars)
		out.Headers[i] = h
	}
	out.Params = make([]KeyValuePair, len(p.Params))
	for i, q := range p.Params {
		q.Key = interpolateString(q.Key, vars)
		q.Value = interpolateString(q.Value, vars)
		out.Params[i] = q
	}
	if p.Body != nil {
		bodyCopy := *p.Body
		bodyCopy.Content = interpolateString(p.Body.Content, vars)
		if len(p.Body.FormData) > 0 {
			bodyCopy.FormData = make([]KeyValuePair, len(p.Body.FormData))
			for i, f := range p.Body.FormData {
				f.Key = interpolateString(f.Key, vars)
				f.Value = interpolateString(f.Value, vars)
				bodyCopy.FormData[i] = f
			}
		}
		out.Body = &bodyCopy
	}
	if p.Auth != nil {
		authCopy := make(AuthConfig, len(p.Auth))
		for k, v := range p.Auth {
			if s, ok := v.(string); ok {
				authCopy[k] = interpolateString(s, vars)
			} else {
				authCopy[k] = v
			}
		}
		out.Auth = authCopy
	}
	return out
}

func (b *MigratedBackend) responseTempDir() string {
	return filepath.Join(b.apiarkDir, "cache", "responses")
}

func (b *MigratedBackend) SendRequest(ctx context.Context, args SendRequestArgs) (ResponseData, error) {
	return b.executeHTTPRequest(ctx, args.Params, args.Variables, args.CollectionPath, args.RequestName, nil)
}

func (b *MigratedBackend) ReadFullResponse(_ context.Context, args ReadFullResponseArgs) (string, error) {
	rawPath := strings.TrimSpace(args.Path)
	if rawPath == "" {
		return "", fmt.Errorf("ERR_PERMISSION_DENIED: response path is required")
	}
	baseDir := b.responseTempDir()
	_ = os.MkdirAll(baseDir, 0o700)
	baseReal, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		baseReal, _ = filepath.Abs(baseDir)
	}
	targetAbs, err := filepath.Abs(rawPath)
	if err != nil {
		return "", fmt.Errorf("ERR_PERMISSION_DENIED: invalid response path: %w", err)
	}
	targetReal, err := filepath.EvalSymlinks(targetAbs)
	if err != nil {
		if os.IsNotExist(err) {
			// Still check lexical containment before reporting not found
			rel, rErr := filepath.Rel(baseReal, targetAbs)
			if rErr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				return "", fmt.Errorf("ERR_PERMISSION_DENIED: path %q is outside ApiArk response cache directory", args.Path)
			}
			return "", fmt.Errorf("failed to read response file: %w", err)
		}
		return "", fmt.Errorf("ERR_PERMISSION_DENIED: invalid response path: %w", err)
	}
	rel, err := filepath.Rel(baseReal, targetReal)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("ERR_PERMISSION_DENIED: path %q is outside ApiArk response cache directory", args.Path)
	}
	data, err := os.ReadFile(targetReal)
	if err != nil {
		return "", fmt.Errorf("failed to read response file: %w", err)
	}
	return string(data), nil
}

func (b *MigratedBackend) loadDefaultsForCollection(collectionPath *string) CollectionDefaults {
	if collectionPath == nil || strings.TrimSpace(*collectionPath) == "" {
		return CollectionDefaults{SendCookies: true, StoreCookies: true}
	}
	cfg, err := loadCollectionConfigFile(*collectionPath)
	if err != nil {
		return CollectionDefaults{SendCookies: true, StoreCookies: true}
	}
	return cfg.Defaults
}

func (b *MigratedBackend) executeHTTPRequest(
	ctx context.Context,
	rawParams SendRequestParams,
	variables map[string]string,
	collectionPath *string,
	requestName *string,
	pluginConsole *[]ConsoleEntry,
) (ResponseData, error) {
	params := interpolateParams(rawParams, variables)
	colDefaults := b.loadDefaultsForCollection(collectionPath)

	// Inherit collection-level auth if request has no auth configured
	if params.Auth == nil || strVal(params.Auth["type"]) == "" || strVal(params.Auth["type"]) == "none" {
		if colDefaults.Auth != nil && strVal(colDefaults.Auth["type"]) != "" && strVal(colDefaults.Auth["type"]) != "none" {
			authCopy := make(AuthConfig, len(colDefaults.Auth))
			for k, v := range colDefaults.Auth {
				if s, ok := v.(string); ok {
					authCopy[k] = interpolateString(s, variables)
				} else {
					authCopy[k] = v
				}
			}
			params.Auth = authCopy
		}
	}

	// Execute enabled preRequest JS plugin hooks
	b.runPluginHooks("preRequest", &params, nil, pluginConsole)

	rawURL := strings.TrimSpace(params.URL)
	if rawURL == "" {
		return ResponseData{}, HttpError{
			ErrorType:  "invalid_url",
			Message:    "Request URL is empty",
			Suggestion: strPtr("Enter a valid http:// or https:// URL"),
		}
	}
	if !strings.Contains(rawURL, "://") {
		rawURL = "https://" + rawURL
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil || parsedURL.Host == "" {
		return ResponseData{}, HttpError{
			ErrorType:  "invalid_url",
			Message:    fmt.Sprintf("Invalid URL %q: %v", params.URL, err),
			Suggestion: strPtr("Check URL syntax and ensure host is specified"),
		}
	}

	// Merge query params
	q := parsedURL.Query()
	for _, kv := range params.Params {
		if kv.Enabled && kv.Key != "" {
			q.Add(kv.Key, kv.Value)
		}
	}

	// Auth query param if api-key in query
	if params.Auth != nil && strVal(params.Auth["type"]) == "api-key" && strVal(params.Auth["addTo"]) == "query" {
		if k := strVal(params.Auth["key"]); k != "" {
			q.Set(k, strVal(params.Auth["value"]))
		}
	}
	parsedURL.RawQuery = q.Encode()

	// Build request body
	var bodyBytes []byte
	var autoContentType string
	if params.Body != nil {
		switch params.Body.Type {
		case "none", "":
		case "json":
			bodyBytes = []byte(params.Body.Content)
			autoContentType = "application/json"
		case "xml":
			bodyBytes = []byte(params.Body.Content)
			autoContentType = "application/xml"
		case "raw":
			bodyBytes = []byte(params.Body.Content)
			autoContentType = "text/plain"
		case "urlencoded":
			if len(params.Body.FormData) > 0 {
				vals := url.Values{}
				for _, kv := range params.Body.FormData {
					if kv.Enabled && kv.Key != "" {
						vals.Add(kv.Key, kv.Value)
					}
				}
				bodyBytes = []byte(vals.Encode())
			} else {
				bodyBytes = []byte(params.Body.Content)
			}
			autoContentType = "application/x-www-form-urlencoded"
		case "form-data":
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			for _, kv := range params.Body.FormData {
				if !kv.Enabled || kv.Key == "" {
					continue
				}
				if kv.ValueType != nil && *kv.ValueType == "file" && kv.Value != "" {
					fData, fErr := os.ReadFile(kv.Value)
					if fErr != nil {
						return ResponseData{}, HttpError{
							ErrorType: "io_error",
							Message:   fmt.Sprintf("Failed to read form file %q: %v", kv.Value, fErr),
						}
					}
					part, pErr := mw.CreateFormFile(kv.Key, filepath.Base(kv.Value))
					if pErr != nil {
						return ResponseData{}, HttpError{ErrorType: "io_error", Message: pErr.Error()}
					}
					_, _ = part.Write(fData)
				} else {
					_ = mw.WriteField(kv.Key, kv.Value)
				}
			}
			_ = mw.Close()
			bodyBytes = buf.Bytes()
			autoContentType = mw.FormDataContentType()
		case "binary":
			if params.Body.Content != "" {
				if data, rErr := os.ReadFile(params.Body.Content); rErr == nil {
					bodyBytes = data
				} else {
					bodyBytes = []byte(params.Body.Content)
				}
			}
			autoContentType = "application/octet-stream"
		}
	}

	method := strings.ToUpper(strings.TrimSpace(params.Method))
	if method == "" {
		method = http.MethodGet
	}

	// Build HTTP client with settings + per-request overrides
	b.settingsMu.Lock()
	settings := b.settings
	b.settingsMu.Unlock()

	verifySSL := settings.VerifySSL
	if params.VerifySSL != nil {
		verifySSL = *params.VerifySSL
	}
	followRedirects := settings.FollowRedirects
	if params.FollowRedirects != nil {
		followRedirects = *params.FollowRedirects
	}
	timeoutMs := settings.TimeoutMs
	if params.TimeoutMs != nil && *params.TimeoutMs > 0 {
		timeoutMs = *params.TimeoutMs
	}
	if timeoutMs == 0 {
		timeoutMs = 30000
	}

	tlsCfg := &tls.Config{InsecureSkipVerify: !verifySSL}
	caPath := firstNonEmpty(params.CaCertPath, settings.CaCertPath)
	if caPath != "" {
		if pemBytes, rErr := os.ReadFile(caPath); rErr == nil {
			pool, _ := x509.SystemCertPool()
			if pool == nil {
				pool = x509.NewCertPool()
			}
			pool.AppendCertsFromPEM(pemBytes)
			tlsCfg.RootCAs = pool
		}
	}
	certPath := firstNonEmpty(params.ClientCertPath, settings.ClientCertPath)
	keyPath := firstNonEmpty(params.ClientKeyPath, settings.ClientKeyPath)
	passphrase := firstNonEmpty(params.ClientCertPassphrase, settings.ClientCertPassphrase)
	if certPath != "" {
		cert, cErr := loadClientCertificate(certPath, keyPath, passphrase)
		if cErr != nil {
			return ResponseData{}, HttpError{
				ErrorType:  "tls_error",
				Message:    cErr.Error(),
				Suggestion: strPtr("Verify client certificate path, key path, and passphrase"),
			}
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}

	tr := &http.Transport{
		TLSClientConfig: tlsCfg,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}

	// Proxy configuration
	proxyURLStr := ""
	var proxyUser, proxyPass string
	if params.Proxy != nil && params.Proxy.URL != "" {
		proxyURLStr = params.Proxy.URL
		if params.Proxy.Username != nil {
			proxyUser = *params.Proxy.Username
		}
		if params.Proxy.Password != nil {
			proxyPass = *params.Proxy.Password
		}
	} else if settings.ProxyURL != nil && *settings.ProxyURL != "" {
		proxyURLStr = *settings.ProxyURL
		if settings.ProxyUsername != nil {
			proxyUser = *settings.ProxyUsername
		}
		if settings.ProxyPassword != nil {
			proxyPass = *settings.ProxyPassword
		}
	}
	if proxyURLStr != "" {
		if pu, pErr := url.Parse(proxyURLStr); pErr == nil {
			if proxyUser != "" {
				pu.User = url.UserPassword(proxyUser, proxyPass)
			}
			tr.Proxy = http.ProxyURL(pu)
		}
	}

	client := &http.Client{
		Transport: tr,
		Timeout:   time.Duration(timeoutMs) * time.Millisecond,
	}
	if !followRedirects {
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}

	buildReq := func() (*http.Request, error) {
		var rdr io.Reader
		if len(bodyBytes) > 0 {
			rdr = bytes.NewReader(bodyBytes)
		}
		req, rErr := http.NewRequestWithContext(ctx, method, parsedURL.String(), rdr)
		if rErr != nil {
			return nil, rErr
		}
		req.Header.Set("User-Agent", "ApiArk/"+apiarkVersion)
		hasContentType := false
		for _, h := range params.Headers {
			if !h.Enabled || strings.TrimSpace(h.Key) == "" {
				continue
			}
			if strings.EqualFold(h.Key, "Content-Type") {
				hasContentType = true
			}
			req.Header.Add(h.Key, h.Value)
		}
		if !hasContentType && autoContentType != "" {
			req.Header.Set("Content-Type", autoContentType)
		}

		// Attach cookies from collection jar (when sendCookies enabled) + per-request overrides
		cookiePairs := make([]string, 0)
		if colDefaults.SendCookies && collectionPath != nil && *collectionPath != "" {
			for _, c := range b.matchingCookies(*collectionPath, parsedURL) {
				cookiePairs = append(cookiePairs, c.Name+"="+c.Value)
			}
		}
		for k, v := range params.Cookies {
			cookiePairs = append(cookiePairs, k+"="+v)
		}
		if len(cookiePairs) > 0 && req.Header.Get("Cookie") == "" {
			req.Header.Set("Cookie", strings.Join(cookiePairs, "; "))
		}

		// Apply Auth
		b.applyAuth(req, params.Auth, bodyBytes)
		return req, nil
	}

	req, err := buildReq()
	if err != nil {
		return ResponseData{}, classifyHTTPError(err)
	}

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return ResponseData{}, classifyHTTPError(err)
	}

	// Digest Auth challenge-response retry if 401
	if resp.StatusCode == http.StatusUnauthorized && params.Auth != nil && strVal(params.Auth["type"]) == "digest" {
		wwwAuth := resp.Header.Get("WWW-Authenticate")
		if strings.HasPrefix(strings.ToLower(wwwAuth), "digest ") {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if retryReq, rErr := buildReq(); rErr == nil {
				digestHdr := computeDigestHeader(wwwAuth, method, parsedURL.RequestURI(), strVal(params.Auth["username"]), strVal(params.Auth["password"]))
				if digestHdr != "" {
					retryReq.Header.Set("Authorization", digestHdr)
					if retryResp, dErr := client.Do(retryReq); dErr == nil {
						resp = retryResp
					}
				}
			}
		}
	}

	// NTLM Type 2 challenge -> Type 3 authenticate retry if 401
	if resp.StatusCode == http.StatusUnauthorized && params.Auth != nil && strVal(params.Auth["type"]) == "ntlm" {
		if challengeB64, ok := extractNTLMChallenge(resp.Header.Values("WWW-Authenticate")); ok {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if challengeBytes, dErr := base64.StdEncoding.DecodeString(challengeB64); dErr == nil {
				u := strVal(params.Auth["username"])
				p := strVal(params.Auth["password"])
				dom := strVal(params.Auth["domain"])
				ws := strVal(params.Auth["workstation"])
				ntlmUser := u
				if dom != "" && !strings.Contains(u, `\`) && !strings.Contains(u, "@") {
					ntlmUser = dom + `\` + u
				}
				var authOpts *ntlmssp.AuthenticateMessageOptions
				if ws != "" {
					authOpts = &ntlmssp.AuthenticateMessageOptions{WorkstationName: ws}
				}
				if type3Bytes, aErr := ntlmssp.NewAuthenticateMessage(challengeBytes, ntlmUser, p, authOpts); aErr == nil {
					if retryReq, rErr := buildReq(); rErr == nil {
						retryReq.Header.Set("Authorization", "NTLM "+base64.StdEncoding.EncodeToString(type3Bytes))
						if retryResp, doErr := client.Do(retryReq); doErr == nil {
							resp = retryResp
						}
					}
				}
			}
		}
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	elapsedMs := uint64(time.Since(start).Milliseconds())
	if err != nil {
		return ResponseData{}, classifyHTTPError(err)
	}

	// Build response headers (non-nil!)
	respHeaders := make([]KeyValuePair, 0, len(resp.Header))
	headerKeys := make([]string, 0, len(resp.Header))
	for k := range resp.Header {
		headerKeys = append(headerKeys, k)
	}
	sort.Strings(headerKeys)
	for _, k := range headerKeys {
		for idx, v := range resp.Header[k] {
			respHeaders = append(respHeaders, KeyValuePair{
				ID:      fmt.Sprintf("%s-%d", strings.ToLower(k), idx),
				Key:     k,
				Value:   v,
				Enabled: true,
			})
		}
	}

	// Parse response cookies
	respCookies := make([]CookieData, 0)
	for _, c := range resp.Cookies() {
		cd := CookieData{
			Name:     c.Name,
			Value:    c.Value,
			HTTPOnly: c.HttpOnly,
			Secure:   c.Secure,
		}
		if c.Domain != "" {
			d := c.Domain
			cd.Domain = &d
		}
		if c.Path != "" {
			p := c.Path
			cd.Path = &p
		}
		if !c.Expires.IsZero() {
			exp := c.Expires.UTC().Format(time.RFC3339)
			cd.Expires = &exp
		}
		respCookies = append(respCookies, cd)

		if colDefaults.StoreCookies && collectionPath != nil && *collectionPath != "" {
			domain := c.Domain
			if domain == "" {
				domain = parsedURL.Hostname()
			}
			cPath := c.Path
			if cPath == "" {
				cPath = "/"
			}
			b.storeCookie(*collectionPath, CookieJarEntry{
				Name:     c.Name,
				Value:    c.Value,
				Domain:   domain,
				Path:     cPath,
				Expires:  cd.Expires,
				HTTPOnly: c.HttpOnly,
				Secure:   c.Secure,
			}, colDefaults.PersistCookies)
		}
	}

	statusText := http.StatusText(resp.StatusCode)
	if statusText == "" && len(resp.Status) > 4 {
		statusText = strings.TrimSpace(resp.Status[4:])
	}

	fullSize := uint64(len(respBytes))
	bodyStr := string(respBytes)
	var truncated *bool
	var fullSizePtr *uint64
	var tempPathPtr *string
	if len(respBytes) > maxInlineResponseBytes {
		t := true
		truncated = &t
		fullSizePtr = &fullSize
		respDir := b.responseTempDir()
		if mkErr := os.MkdirAll(respDir, 0o700); mkErr == nil {
			tmpFile := filepath.Join(respDir, fmt.Sprintf("apiark-resp-%s.txt", newUUID()))
			if wErr := os.WriteFile(tmpFile, respBytes, 0o600); wErr == nil {
				tempPathPtr = &tmpFile
			}
		}
		bodyStr = string(respBytes[:maxInlineResponseBytes])
	}

	res := ResponseData{
		Status:     uint16(resp.StatusCode),
		StatusText: statusText,
		Headers:    respHeaders,
		Cookies:    respCookies,
		Body:       bodyStr,
		TimeMs:     elapsedMs,
		SizeBytes:  fullSize,
		Truncated:  truncated,
		FullSize:   fullSizePtr,
		TempPath:   tempPathPtr,
	}

	// Execute enabled postResponse JS plugin hooks
	b.runPluginHooks("postResponse", &params, &res, pluginConsole)

	// Persist redacted request to SQLite history (never store plaintext secrets)
	reqJSONBytes, _ := json.Marshal(rawParams)
	st := resp.StatusCode
	tm := int64(elapsedMs)
	sz := int64(fullSize)
	b.recordHistory(HistoryEntry{
		Method:         method,
		URL:            parsedURL.String(),
		Status:         &st,
		StatusText:     &statusText,
		TimeMs:         &tm,
		SizeBytes:      &sz,
		Timestamp:      utcNowRFC3339(),
		CollectionPath: collectionPath,
		RequestName:    requestName,
		RequestJSON:    redactSecrets(string(reqJSONBytes)),
	})

	return res, nil
}

func (b *MigratedBackend) applyAuth(req *http.Request, auth AuthConfig, bodyBytes []byte) {
	if auth == nil {
		return
	}
	switch strVal(auth["type"]) {
	case "none", "":
	case "bearer":
		if tok := strVal(auth["token"]); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	case "basic":
		u, p := strVal(auth["username"]), strVal(auth["password"])
		cred := base64.StdEncoding.EncodeToString([]byte(u + ":" + p))
		req.Header.Set("Authorization", "Basic "+cred)
	case "api-key":
		if strVal(auth["addTo"]) != "query" {
			if k := strVal(auth["key"]); k != "" {
				req.Header.Set(k, strVal(auth["value"]))
			}
		}
	case "oauth2":
		key := oauthStoreKey(auth)
		b.oauthMu.Lock()
		rec := b.oauthTokens[key]
		b.oauthMu.Unlock()
		if rec != nil && rec.AccessToken != "" {
			prefix := rec.TokenType
			if prefix == "" {
				prefix = "Bearer"
			}
			req.Header.Set("Authorization", prefix+" "+rec.AccessToken)
		}
	case "jwt-bearer":
		if tok := signJWTBearer(auth); tok != "" {
			prefix := strVal(auth["headerPrefix"])
			if prefix == "" {
				prefix = "Bearer"
			}
			req.Header.Set("Authorization", prefix+" "+tok)
		}
	case "aws-v4":
		signAWSV4(req, auth, bodyBytes)
	case "saml":
		if tok := strVal(auth["samlToken"]); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	case "ntlm":
		dom := strVal(auth["domain"])
		ws := strVal(auth["workstation"])
		if negMsg, err := ntlmssp.NewNegotiateMessage(dom, ws); err == nil {
			req.Header.Set("Authorization", "NTLM "+base64.StdEncoding.EncodeToString(negMsg))
		}
	}
}

func extractNTLMChallenge(headers []string) (string, bool) {
	for _, h := range headers {
		for _, part := range strings.Split(h, ",") {
			trimmed := strings.TrimSpace(part)
			if len(trimmed) > 5 && strings.EqualFold(trimmed[:5], "NTLM ") {
				b64 := strings.TrimSpace(trimmed[5:])
				if b64 != "" {
					return b64, true
				}
			}
		}
	}
	return "", false
}

func loadClientCertificate(certPath, keyPath, passphrase string) (tls.Certificate, error) {
	certData, err := os.ReadFile(certPath)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("failed to read client cert %q: %w", certPath, err)
	}
	lowerPath := strings.ToLower(certPath)
	if strings.HasSuffix(lowerPath, ".p12") || strings.HasSuffix(lowerPath, ".pfx") {
		privKey, leafCert, caCerts, pErr := pkcs12.DecodeChain(certData, passphrase)
		if pErr != nil {
			return tls.Certificate{}, fmt.Errorf("failed to decode PKCS#12 client cert %q: %w", certPath, pErr)
		}
		chain := [][]byte{leafCert.Raw}
		for _, ca := range caCerts {
			chain = append(chain, ca.Raw)
		}
		return tls.Certificate{
			Certificate: chain,
			PrivateKey:  privKey,
			Leaf:        leafCert,
		}, nil
	}

	keyData := certData
	if keyPath != "" {
		keyData, err = os.ReadFile(keyPath)
		if err != nil {
			return tls.Certificate{}, fmt.Errorf("failed to read client key %q: %w", keyPath, err)
		}
	}
	if passphrase != "" {
		keyData = decryptPEMKeyBlocks(keyData, passphrase)
	}
	cert, err := tls.X509KeyPair(certData, keyData)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("failed to parse client certificate/key: %w", err)
	}
	return cert, nil
}

func decryptPEMKeyBlocks(pemBytes []byte, passphrase string) []byte {
	var out bytes.Buffer
	rest := pemBytes
	for len(rest) > 0 {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		if x509.IsEncryptedPEMBlock(blk) { //nolint:staticcheck // Needed to support passphrase-protected RFC 1423 PEM client keys
			if dec, err := x509.DecryptPEMBlock(blk, []byte(passphrase)); err == nil { //nolint:staticcheck
				blk = &pem.Block{
					Type:  blk.Type,
					Bytes: dec,
				}
			}
		}
		_ = pem.Encode(&out, blk)
	}
	if out.Len() == 0 {
		return pemBytes
	}
	return out.Bytes()
}

var historySensitiveKeys = []string{
	"token",
	"password",
	"secret",
	"accesstoken",
	"refreshtoken",
	"secretkey",
	"accesskey",
	"sessiontoken",
	"apikey",
	"clientsecret",
	"authorizationurl",
	"tokenurl",
	"passphrase",
}

// redactSecrets replaces sensitive auth tokens, passwords, and secret headers with [REDACTED].
func redactSecrets(rawJSON string) string {
	var val any
	dec := json.NewDecoder(strings.NewReader(rawJSON))
	dec.UseNumber()
	if err := dec.Decode(&val); err != nil {
		return rawJSON
	}
	redactValue(val)
	out, err := json.Marshal(val)
	if err != nil {
		return rawJSON
	}
	return string(out)
}

func isSensitiveKey(k string) bool {
	lower := strings.ToLower(k)
	norm := strings.NewReplacer("-", "", "_", "").Replace(lower)
	for _, s := range historySensitiveKeys {
		if strings.Contains(lower, s) || strings.Contains(norm, s) {
			return true
		}
	}
	return false
}

func isSensitiveHeaderName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "authorization" || lower == "proxy-authorization" || lower == "cookie" || lower == "set-cookie" {
		return true
	}
	return isSensitiveKey(lower)
}

func redactValue(v any) {
	switch typed := v.(type) {
	case map[string]any:
		// If this object looks like a KeyValuePair header/param with a sensitive key name, redact its value
		if kStr, ok := typed["key"].(string); ok && isSensitiveHeaderName(kStr) {
			if _, hasVal := typed["value"].(string); hasVal {
				typed["value"] = "[REDACTED]"
			}
		}
		for k, child := range typed {
			if isSensitiveKey(k) {
				if _, isStr := child.(string); isStr {
					typed[k] = "[REDACTED]"
					continue
				}
			}
			redactValue(child)
		}
	case []any:
		for _, item := range typed {
			redactValue(item)
		}
	}
}

func signJWTBearer(auth AuthConfig) string {
	alg := strings.ToUpper(strVal(auth["algorithm"]))
	if alg == "" {
		alg = "HS256"
	}
	secret := strVal(auth["secret"])
	payloadStr := strings.TrimSpace(strVal(auth["payload"]))
	if payloadStr == "" {
		payloadStr = "{}"
	}
	hdrJSON, _ := json.Marshal(map[string]string{"alg": alg, "typ": "JWT"})
	encHdr := base64.RawURLEncoding.EncodeToString(hdrJSON)
	encPay := base64.RawURLEncoding.EncodeToString([]byte(payloadStr))
	signingInput := encHdr + "." + encPay

	var h func() hash.Hash
	switch alg {
	case "HS384":
		h = sha512.New384
	case "HS512":
		h = sha512.New
	default:
		h = sha256.New
	}
	mac := hmac.New(h, []byte(secret))
	mac.Write([]byte(signingInput))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return signingInput + "." + sig
}

func signAWSV4(req *http.Request, auth AuthConfig, body []byte) {
	accessKey := strVal(auth["accessKey"])
	secretKey := strVal(auth["secretKey"])
	region := strVal(auth["region"])
	service := strVal(auth["service"])
	sessionToken := strVal(auth["sessionToken"])
	if accessKey == "" || secretKey == "" {
		return
	}
	if region == "" {
		region = "us-east-1"
	}
	if service == "" {
		service = "execute-api"
	}

	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	payloadHash := sha256Hex(body)

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", sessionToken)
	}

	host := req.URL.Host
	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalQuery := req.URL.Query().Encode()
	canonicalHeaders := fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n", host, payloadHash, amzDate)
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalRequest := strings.Join([]string{
		req.Method, canonicalURI, canonicalQuery, canonicalHeaders, signedHeaders, payloadHash,
	}, "\n")

	scope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256", amzDate, scope, sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	authHeader := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKey, scope, signedHeaders, signature)
	req.Header.Set("Authorization", authHeader)
}

func sha256Hex(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

func hmacSHA256(key []byte, msg string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(msg))
	return m.Sum(nil)
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func computeDigestHeader(wwwAuth, method, uri, username, password string) string {
	params := make(map[string]string)
	re := regexp.MustCompile(`(\w+)=(?:"([^"]+)"|([^,\s]+))`)
	for _, m := range re.FindAllStringSubmatch(wwwAuth, -1) {
		if m[2] != "" {
			params[m[1]] = m[2]
		} else {
			params[m[1]] = m[3]
		}
	}
	realm := params["realm"]
	nonce := params["nonce"]
	qop := params["qop"]
	if realm == "" || nonce == "" {
		return ""
	}
	ha1 := md5Hex(username + ":" + realm + ":" + password)
	ha2 := md5Hex(method + ":" + uri)
	if strings.Contains(qop, "auth") {
		nc := "00000001"
		cnonce := strings.ReplaceAll(newUUID(), "-", "")[:16]
		resp := md5Hex(ha1 + ":" + nonce + ":" + nc + ":" + cnonce + ":auth:" + ha2)
		return fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", qop=auth, nc=%s, cnonce="%s", response="%s"`,
			username, realm, nonce, uri, nc, cnonce, resp)
	}
	resp := md5Hex(ha1 + ":" + nonce + ":" + ha2)
	return fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%s"`,
		username, realm, nonce, uri, resp)
}

func classifyHTTPError(err error) HttpError {
	msg := err.Error()
	lower := strings.ToLower(msg)
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return HttpError{
			ErrorType:  "timeout",
			Message:    msg,
			Suggestion: strPtr("Increase request timeout in Settings or check server availability"),
		}
	}
	switch {
	case strings.Contains(lower, "no such host") || strings.Contains(lower, "dns"):
		return HttpError{ErrorType: "dns_error", Message: msg, Suggestion: strPtr("Check the hostname spelling and DNS connection")}
	case strings.Contains(lower, "connection refused"):
		return HttpError{ErrorType: "connection_refused", Message: msg, Suggestion: strPtr("Ensure the target server is running on the specified host and port")}
	case strings.Contains(lower, "x509") || strings.Contains(lower, "tls") || strings.Contains(lower, "certificate"):
		return HttpError{ErrorType: "tls_error", Message: msg, Suggestion: strPtr("Check TLS certificates or disable SSL verification in Settings for local dev")}
	default:
		return HttpError{ErrorType: "network_error", Message: msg}
	}
}

func strVal(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func firstNonEmpty(ptrs ...*string) string {
	for _, p := range ptrs {
		if p != nil && strings.TrimSpace(*p) != "" {
			return strings.TrimSpace(*p)
		}
	}
	return ""
}

// ── JS Plugin Hook Execution (Goja) ──

func (b *MigratedBackend) runPluginHooks(
	hookName string,
	params *SendRequestParams,
	resp *ResponseData,
	consoleOut *[]ConsoleEntry,
) {
	plugins := b.enabledPluginsForHook(hookName)
	if len(plugins) == 0 {
		return
	}

	hdrMap := make(map[string]string, len(params.Headers))
	for _, h := range params.Headers {
		if h.Enabled && h.Key != "" {
			hdrMap[h.Key] = h.Value
		}
	}
	var bodyVal any
	if params.Body != nil {
		bodyVal = params.Body.Content
	}
	ctxObj := map[string]any{
		"request": map[string]any{
			"method":  params.Method,
			"url":     params.URL,
			"headers": hdrMap,
			"body":    bodyVal,
		},
		"response": nil,
	}
	if resp != nil {
		ctxObj["response"] = map[string]any{
			"status":     resp.Status,
			"statusText": resp.StatusText,
			"body":       resp.Body,
			"timeMs":     resp.TimeMs,
		}
	}
	ctxBytes, _ := json.Marshal(ctxObj)

	for _, p := range plugins {
		entry := strings.TrimSpace(p.Manifest.Entry)
		if entry == "" {
			entry = "index.js"
		}
		entryPath := filepath.Join(p.Path, entry)
		codeBytes, err := os.ReadFile(entryPath)
		if err != nil {
			if consoleOut != nil {
				*consoleOut = append(*consoleOut, ConsoleEntry{
					Level:   "error",
					Message: fmt.Sprintf("[plugin:%s] %s hook failed: %v", p.Manifest.Name, hookName, err),
				})
			}
			continue
		}

		resJSON, hookErr := executeJSPluginHook(string(codeBytes), hookName, string(ctxBytes))
		if hookErr != nil {
			if consoleOut != nil {
				*consoleOut = append(*consoleOut, ConsoleEntry{
					Level:   "error",
					Message: fmt.Sprintf("[plugin:%s] %s hook failed: %v", p.Manifest.Name, hookName, hookErr),
				})
			}
			continue
		}

		if hookName == "preRequest" && resJSON != "" {
			var parsed struct {
				Request *struct {
					Method  *string           `json:"method"`
					URL     *string           `json:"url"`
					Headers map[string]string `json:"headers"`
					Body    *string           `json:"body"`
				} `json:"request"`
			}
			if json.Unmarshal([]byte(resJSON), &parsed) == nil && parsed.Request != nil {
				if parsed.Request.URL != nil && *parsed.Request.URL != "" {
					params.URL = *parsed.Request.URL
				}
				if parsed.Request.Method != nil && *parsed.Request.Method != "" {
					params.Method = strings.ToUpper(*parsed.Request.Method)
				}
				if parsed.Request.Headers != nil {
					keys := make([]string, 0, len(parsed.Request.Headers))
					for k := range parsed.Request.Headers {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					newHeaders := make([]KeyValuePair, 0, len(keys))
					for _, k := range keys {
						newHeaders = append(newHeaders, KeyValuePair{
							ID:      newUUID(),
							Key:     k,
							Value:   parsed.Request.Headers[k],
							Enabled: true,
						})
					}
					params.Headers = newHeaders
				}
				if parsed.Request.Body != nil {
					if params.Body == nil {
						params.Body = &RequestBody{Type: "raw", Content: *parsed.Request.Body}
					} else {
						params.Body.Content = *parsed.Request.Body
					}
				}
			}
		}

		if consoleOut != nil {
			*consoleOut = append(*consoleOut, ConsoleEntry{
				Level:   "info",
				Message: fmt.Sprintf("[plugin:%s] %s hook executed", p.Manifest.Name, hookName),
			})
		}
	}
}

func executeJSPluginHook(pluginCode, hookName, ctxJSON string) (string, error) {
	vm := goja.New()
	_ = vm.Set("module", map[string]any{"exports": map[string]any{}})
	_, _ = vm.RunString("var exports = module.exports;")
	if err := vm.Set("__pluginContextJSON", ctxJSON); err != nil {
		return "", err
	}
	if err := vm.Set("__hookName", hookName); err != nil {
		return "", err
	}
	if _, err := vm.RunString("var __pluginContext = JSON.parse(__pluginContextJSON); var __hookResult = null;"); err != nil {
		return "", err
	}
	if _, err := vm.RunString(pluginCode); err != nil {
		return "", fmt.Errorf("plugin execution error: %w", err)
	}
	callJS := `
(function() {
  var fn = null;
  if (typeof module !== "undefined" && module.exports && typeof module.exports[__hookName] === "function") {
    fn = module.exports[__hookName];
  } else if (typeof exports !== "undefined" && typeof exports[__hookName] === "function") {
    fn = exports[__hookName];
  } else if (typeof globalThis !== "undefined" && typeof globalThis[__hookName] === "function") {
    fn = globalThis[__hookName];
  } else if (typeof this !== "undefined" && typeof this[__hookName] === "function") {
    fn = this[__hookName];
  }
  if (fn) {
    var res = fn(__pluginContext);
    __hookResult = JSON.stringify(res || __pluginContext);
  } else {
    __hookResult = "{}";
  }
})();
`
	if _, err := vm.RunString(callJS); err != nil {
		return "", fmt.Errorf("hook call error: %w", err)
	}
	val := vm.Get("__hookResult")
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		return "{}", nil
	}
	return val.String(), nil
}

// ── Scripting (goja ES6+) & Declarative Assertions ──

func (b *MigratedBackend) SendRequestWithScripts(ctx context.Context, args SendRequestWithScriptsArgs) (ScriptedResponseData, error) {
	vars := make(map[string]string, len(args.Variables))
	for k, v := range args.Variables {
		vars[k] = v
	}
	globals := make(map[string]string)
	b.globalsMu.Lock()
	for k, v := range b.scriptGlobals {
		globals[k] = v
	}
	b.globalsMu.Unlock()
	scriptVars := make(map[string]string)

	envMutations := make(map[string]*string)
	consoleOut := make([]ConsoleEntry, 0)
	testResults := make([]TestResult, 0)
	assertionResults := make([]AssertionResult, 0)

	params := args.Params

	// Pre-request script: aborts HTTP execution on error (matching upstream commands/http.rs)
	if args.PreRequestScript != nil && strings.TrimSpace(*args.PreRequestScript) != "" {
		if err := runArkScript("pre_request", *args.PreRequestScript, &params, nil, vars, globals, scriptVars, envMutations, &consoleOut, &testResults); err != nil {
			return ScriptedResponseData{}, fmt.Errorf("Pre-request script error: %w", err)
		}
	}

	// Execute HTTP request (also runs preRequest/postResponse JS plugin hooks)
	resp, err := b.executeHTTPRequest(ctx, params, vars, args.CollectionPath, args.RequestName, &consoleOut)
	if err != nil {
		return ScriptedResponseData{}, err
	}

	// Post-response script
	if args.PostResponseScript != nil && strings.TrimSpace(*args.PostResponseScript) != "" {
		if sErr := runArkScript("post_response", *args.PostResponseScript, &params, &resp, vars, globals, scriptVars, envMutations, &consoleOut, &testResults); sErr != nil {
			consoleOut = append(consoleOut, ConsoleEntry{Level: "error", Message: "Post-response script error: " + sErr.Error()})
		}
	}

	// Test script
	if args.TestScript != nil && strings.TrimSpace(*args.TestScript) != "" {
		if sErr := runArkScript("post_response", *args.TestScript, &params, &resp, vars, globals, scriptVars, envMutations, &consoleOut, &testResults); sErr != nil {
			errStr := sErr.Error()
			testResults = append(testResults, TestResult{Name: "Test script execution", Passed: false, Error: &errStr})
		}
	}

	// Persist globals updates
	b.globalsMu.Lock()
	b.scriptGlobals = globals
	b.globalsMu.Unlock()

	// Declarative YAML assertions
	if args.AssertionsYaml != nil && strings.TrimSpace(*args.AssertionsYaml) != "" {
		assertionResults = evaluateYAMLAssertions(*args.AssertionsYaml, resp)
	}

	return ScriptedResponseData{
		Status:           resp.Status,
		StatusText:       resp.StatusText,
		Headers:          resp.Headers,
		Cookies:          resp.Cookies,
		Body:             resp.Body,
		TimeMs:           resp.TimeMs,
		SizeBytes:        resp.SizeBytes,
		Truncated:        resp.Truncated,
		FullSize:         resp.FullSize,
		TempPath:         resp.TempPath,
		TestResults:      testResults,
		AssertionResults: assertionResults,
		ConsoleOutput:    consoleOut,
		EnvMutations:     envMutations,
	}, nil
}

func makeGojaStore(data map[string]string, mutations map[string]*string) map[string]any {
	return map[string]any{
		"get": func(k string) any {
			if v, ok := data[k]; ok {
				return v
			}
			return nil
		},
		"set": func(k, v string) {
			data[k] = v
			if mutations != nil {
				valCopy := v
				mutations[k] = &valCopy
			}
		},
		"unset": func(k string) {
			delete(data, k)
			if mutations != nil {
				mutations[k] = nil
			}
		},
		"toObject": func() map[string]string {
			cp := make(map[string]string, len(data))
			for k, v := range data {
				cp[k] = v
			}
			return cp
		},
	}
}

func runArkScript(
	phase string,
	script string,
	params *SendRequestParams,
	resp *ResponseData,
	vars map[string]string,
	globals map[string]string,
	scriptVars map[string]string,
	envMutations map[string]*string,
	consoleOut *[]ConsoleEntry,
	testResults *[]TestResult,
) error {
	vm := goja.New()
	isPre := phase == "pre_request"

	logFn := func(level string) func(goja.FunctionCall) goja.Value {
		return func(call goja.FunctionCall) goja.Value {
			parts := make([]string, len(call.Arguments))
			for i, a := range call.Arguments {
				parts[i] = a.String()
			}
			*consoleOut = append(*consoleOut, ConsoleEntry{
				Level:   level,
				Message: strings.Join(parts, " "),
			})
			return goja.Undefined()
		}
	}
	_ = vm.Set("console", map[string]any{
		"log":   logFn("log"),
		"info":  logFn("info"),
		"warn":  logFn("warn"),
		"error": logFn("error"),
	})

	reqHeaders := make(map[string]string)
	for _, h := range params.Headers {
		if h.Enabled && h.Key != "" {
			reqHeaders[h.Key] = h.Value
		}
	}
	var reqBodyVal any
	if params.Body != nil {
		reqBodyVal = params.Body.Content
	}

	reqState := map[string]any{
		"method":  params.Method,
		"url":     params.URL,
		"headers": reqHeaders,
		"body":    reqBodyVal,
	}
	reqStateBytes, _ := json.Marshal(reqState)
	_ = vm.Set("__reqStateJSON", string(reqStateBytes))
	_ = vm.Set("__phase", phase)

	// Host mutator callbacks synced with Go params
	_ = vm.Set("__hostSetUrl", func(u string) {
		if !isPre {
			panic(vm.NewGoError(fmt.Errorf("Cannot modify request in post-response phase")))
		}
		params.URL = u
	})
	_ = vm.Set("__hostSetMethod", func(m string) {
		if !isPre {
			panic(vm.NewGoError(fmt.Errorf("Cannot modify request in post-response phase")))
		}
		params.Method = strings.ToUpper(m)
	})
	_ = vm.Set("__hostSetHeader", func(k, v string) {
		if !isPre {
			panic(vm.NewGoError(fmt.Errorf("Cannot modify request in post-response phase")))
		}
		for i := range params.Headers {
			if strings.EqualFold(params.Headers[i].Key, k) {
				params.Headers[i].Value = v
				params.Headers[i].Enabled = true
				return
			}
		}
		params.Headers = append(params.Headers, KeyValuePair{ID: newUUID(), Key: k, Value: v, Enabled: true})
	})
	_ = vm.Set("__hostRemoveHeader", func(k string) {
		if !isPre {
			panic(vm.NewGoError(fmt.Errorf("Cannot modify request in post-response phase")))
		}
		filtered := make([]KeyValuePair, 0, len(params.Headers))
		for _, h := range params.Headers {
			if !strings.EqualFold(h.Key, k) {
				filtered = append(filtered, h)
			}
		}
		params.Headers = filtered
	})
	_ = vm.Set("__hostSetBody", func(val goja.Value) {
		if !isPre {
			panic(vm.NewGoError(fmt.Errorf("Cannot modify request in post-response phase")))
		}
		if val == nil || goja.IsNull(val) || goja.IsUndefined(val) {
			params.Body = nil
			return
		}
		bodyStr := val.String()
		if params.Body == nil {
			params.Body = &RequestBody{Type: "raw", Content: bodyStr}
		} else {
			params.Body.Content = bodyStr
		}
	})

	// Response object
	var respObj map[string]any
	if resp != nil {
		rHeaders := make(map[string]string, len(resp.Headers))
		for _, h := range resp.Headers {
			rHeaders[strings.ToLower(h.Key)] = h.Value
			rHeaders[h.Key] = h.Value
		}
		respObj = map[string]any{
			"status":     int(resp.Status),
			"statusText": resp.StatusText,
			"headers":    rHeaders,
			"body":       resp.Body,
			"time":       int64(resp.TimeMs),
			"timeMs":     int64(resp.TimeMs),
			"size":       int64(resp.SizeBytes),
			"text": func() string {
				return resp.Body
			},
			"json": func() any {
				var v any
				if err := json.Unmarshal([]byte(resp.Body), &v); err != nil {
					panic(vm.NewTypeError("response body is not valid JSON: %v", err))
				}
				return v
			},
		}
	}

	arkObj := map[string]any{
		"env":       makeGojaStore(vars, envMutations),
		"globals":   makeGojaStore(globals, nil),
		"variables": makeGojaStore(scriptVars, nil),
		"response":  respObj,
		"test": func(name string, fn goja.Callable) {
			if fn == nil {
				return
			}
			_, callErr := fn(goja.Undefined())
			if callErr != nil {
				eStr := callErr.Error()
				*testResults = append(*testResults, TestResult{Name: name, Passed: false, Error: &eStr})
			} else {
				*testResults = append(*testResults, TestResult{Name: name, Passed: true})
			}
		},
	}
	_ = vm.Set("ark", arkObj)

	const arkBootstrap = `
(function() {
  var reqState = JSON.parse(__reqStateJSON);
  function guardPre() {
    if (__phase !== "pre_request") {
      throw new Error("Cannot modify request in post-response phase");
    }
  }
  ark.request = {
    get url() { return reqState.url; },
    get method() { return reqState.method; },
    get headers() { return Object.assign({}, reqState.headers); },
    get body() { return reqState.body; },
    setUrl: function(u) {
      guardPre();
      reqState.url = String(u);
      __hostSetUrl(reqState.url);
    },
    setMethod: function(m) {
      guardPre();
      reqState.method = String(m).toUpperCase();
      __hostSetMethod(reqState.method);
    },
    setHeader: function(k, v) {
      guardPre();
      reqState.headers[k] = String(v);
      __hostSetHeader(String(k), String(v));
    },
    removeHeader: function(k) {
      guardPre();
      var lower = String(k).toLowerCase();
      Object.keys(reqState.headers).forEach(function(hk) {
        if (hk.toLowerCase() === lower) delete reqState.headers[hk];
      });
      __hostRemoveHeader(String(k));
    },
    setBody: function(b) {
      guardPre();
      reqState.body = (b === null || b === undefined) ? null : String(b);
      __hostSetBody(reqState.body);
    }
  };
})();

ark.expect = function(actual) {
  function makeChain(negate) {
    function assert(cond, msg) {
      if (negate ? cond : !cond) {
        throw new Error(msg);
      }
    }
    var chain = {
      equal: function(exp) { assert(actual === exp, "Expected " + JSON.stringify(actual) + (negate ? " not" : "") + " to equal " + JSON.stringify(exp)); return chain; },
      eql: function(exp) { assert(JSON.stringify(actual) === JSON.stringify(exp), "Expected " + JSON.stringify(actual) + (negate ? " not" : "") + " to deeply equal " + JSON.stringify(exp)); return chain; },
      include: function(val) {
        var ok = typeof actual === "string" ? actual.indexOf(val) !== -1 : Array.isArray(actual) ? actual.indexOf(val) !== -1 : (actual && typeof actual === "object" && Object.prototype.hasOwnProperty.call(actual, val));
        assert(ok, "Expected " + JSON.stringify(actual) + (negate ? " not" : "") + " to include " + JSON.stringify(val));
        return chain;
      },
      contain: function(val) { return chain.include(val); },
      above: function(n) { assert(actual > n, "Expected " + actual + (negate ? " not" : "") + " to be above " + n); return chain; },
      greaterThan: function(n) { return chain.above(n); },
      below: function(n) { assert(actual < n, "Expected " + actual + (negate ? " not" : "") + " to be below " + n); return chain; },
      lessThan: function(n) { return chain.below(n); },
      least: function(n) { assert(actual >= n, "Expected " + actual + (negate ? " not" : "") + " to be at least " + n); return chain; },
      most: function(n) { assert(actual <= n, "Expected " + actual + (negate ? " not" : "") + " to be at most " + n); return chain; },
      oneOf: function(list) {
        assert(Array.isArray(list) && list.indexOf(actual) !== -1, "Expected " + JSON.stringify(actual) + (negate ? " not" : "") + " to be one of " + JSON.stringify(list));
        return chain;
      },
      a: function(t) {
        var actualType = Array.isArray(actual) ? "array" : (actual === null ? "null" : typeof actual);
        assert(actualType === String(t).toLowerCase(), "Expected type " + actualType + (negate ? " not" : "") + " to be " + t);
        return chain;
      },
      an: function(t) { return chain.a(t); },
      property: function(prop, val) {
        var has = actual != null && Object.prototype.hasOwnProperty.call(actual, prop);
        assert(has, "Expected object" + (negate ? " not" : "") + " to have property " + prop);
        if (arguments.length > 1 && !negate) {
          assert(actual[prop] === val, "Expected property " + prop + " to equal " + JSON.stringify(val));
        }
        return chain;
      },
      lengthOf: function(n) {
        var len = actual != null ? actual.length : -1;
        assert(len === n, "Expected length " + len + (negate ? " not" : "") + " to be " + n);
        return chain;
      },
      match: function(re) {
        var r = re instanceof RegExp ? re : new RegExp(re);
        assert(r.test(String(actual)), "Expected " + JSON.stringify(actual) + (negate ? " not" : "") + " to match " + r);
        return chain;
      }
    };
    chain.deep = { equal: chain.eql, eq: chain.eql };
    Object.defineProperty(chain, "true", { get: function() { assert(actual === true, "Expected " + actual + " to be true"); return chain; } });
    Object.defineProperty(chain, "false", { get: function() { assert(actual === false, "Expected " + actual + " to be false"); return chain; } });
    Object.defineProperty(chain, "null", { get: function() { assert(actual === null, "Expected " + actual + " to be null"); return chain; } });
    Object.defineProperty(chain, "undefined", { get: function() { assert(actual === undefined, "Expected " + actual + " to be undefined"); return chain; } });
    Object.defineProperty(chain, "ok", { get: function() { assert(Boolean(actual), "Expected " + actual + " to be truthy"); return chain; } });
    Object.defineProperty(chain, "exist", { get: function() { assert(actual !== null && actual !== undefined, "Expected value" + (negate ? " not" : "") + " to exist"); return chain; } });
    Object.defineProperty(chain, "empty", { get: function() {
      var isEmpty = false;
      if (typeof actual === "string" || Array.isArray(actual)) isEmpty = actual.length === 0;
      else if (actual && typeof actual === "object") isEmpty = Object.keys(actual).length === 0;
      else throw new Error("empty not supported for " + typeof actual);
      assert(isEmpty, "Expected " + JSON.stringify(actual) + (negate ? " not" : "") + " to be empty");
      return chain;
    }});
    chain.to = chain;
    chain.be = chain;
    chain.have = chain;
    chain.is = chain;
    chain.that = chain;
    chain.at = chain;
    Object.defineProperty(chain, "not", { get: function() { return makeChain(!negate); } });
    return chain;
  }
  return makeChain(false);
};
`
	if _, err := vm.RunString(arkBootstrap); err != nil {
		return err
	}
	_, err := vm.RunString(script)
	return err
}

func evaluateYAMLAssertions(yamlText string, resp ResponseData) []AssertionResult {
	results := make([]AssertionResult, 0)
	var raw map[string]any
	if err := yaml.Unmarshal([]byte(yamlText), &raw); err != nil || len(raw) == 0 {
		return results
	}
	var parsedBody any
	_ = json.Unmarshal([]byte(resp.Body), &parsedBody)

	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, path := range keys {
		spec := raw[path]
		actual := resolveAssertionPath(path, resp, parsedBody)
		if opMap, ok := spec.(map[string]any); ok {
			for op, expected := range opMap {
				passed := compareAssertion(op, actual, expected)
				results = append(results, AssertionResult{
					Path:     path,
					Operator: op,
					Expected: expected,
					Actual:   actual,
					Passed:   passed,
				})
			}
		} else {
			passed := compareAssertion("eq", actual, spec)
			results = append(results, AssertionResult{
				Path:     path,
				Operator: "eq",
				Expected: spec,
				Actual:   actual,
				Passed:   passed,
			})
		}
	}
	return results
}

func resolveAssertionPath(path string, resp ResponseData, parsedBody any) any {
	switch {
	case path == "status":
		return int(resp.Status)
	case path == "timeMs" || path == "time":
		return int64(resp.TimeMs)
	case path == "sizeBytes" || path == "size":
		return int64(resp.SizeBytes)
	case path == "body":
		if parsedBody != nil {
			return parsedBody
		}
		return resp.Body
	case strings.HasPrefix(path, "headers."):
		hName := strings.TrimPrefix(path, "headers.")
		for _, h := range resp.Headers {
			if strings.EqualFold(h.Key, hName) {
				return h.Value
			}
		}
		return nil
	case strings.HasPrefix(path, "body."):
		return walkJSONPath(parsedBody, strings.TrimPrefix(path, "body."))
	default:
		return walkJSONPath(parsedBody, path)
	}
}

func walkJSONPath(root any, path string) any {
	cur := root
	for _, seg := range strings.Split(path, ".") {
		if cur == nil {
			return nil
		}
		switch typed := cur.(type) {
		case map[string]any:
			cur = typed[seg]
		case []any:
			if idx, err := strconv.Atoi(seg); err == nil && idx >= 0 && idx < len(typed) {
				cur = typed[idx]
			} else {
				return nil
			}
		default:
			return nil
		}
	}
	return cur
}

func compareAssertion(op string, actual, expected any) bool {
	switch op {
	case "exists":
		want, _ := expected.(bool)
		return (actual != nil) == want
	case "eq", "equals":
		if aNum, okA := toFloat(actual); okA {
			if eNum, okE := toFloat(expected); okE {
				return math.Abs(aNum-eNum) < 1e-9
			}
		}
		return reflect.DeepEqual(actual, expected) || fmt.Sprint(actual) == fmt.Sprint(expected)
	case "neq", "notEquals":
		return !compareAssertion("eq", actual, expected)
	case "gt":
		a, okA := toFloat(actual)
		e, okE := toFloat(expected)
		return okA && okE && a > e
	case "gte":
		a, okA := toFloat(actual)
		e, okE := toFloat(expected)
		return okA && okE && a >= e
	case "lt":
		a, okA := toFloat(actual)
		e, okE := toFloat(expected)
		return okA && okE && a < e
	case "lte":
		a, okA := toFloat(actual)
		e, okE := toFloat(expected)
		return okA && okE && a <= e
	case "contains":
		return strings.Contains(fmt.Sprint(actual), fmt.Sprint(expected))
	case "matches":
		re, err := regexp.Compile(fmt.Sprint(expected))
		return err == nil && re.MatchString(fmt.Sprint(actual))
	case "type":
		want := strings.ToLower(fmt.Sprint(expected))
		switch actual.(type) {
		case nil:
			return want == "null"
		case string:
			return want == "string"
		case bool:
			return want == "boolean" || want == "bool"
		case int, int64, float64:
			return want == "number"
		case []any:
			return want == "array"
		case map[string]any:
			return want == "object"
		}
	}
	return false
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

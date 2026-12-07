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

	"github.com/dop251/goja"
	"gopkg.in/yaml.v3"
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

func (b *MigratedBackend) SendRequest(ctx context.Context, args SendRequestArgs) (ResponseData, error) {
	return b.executeHTTPRequest(ctx, args.Params, args.Variables, args.CollectionPath, args.RequestName)
}

func (b *MigratedBackend) ReadFullResponse(_ context.Context, args ReadFullResponseArgs) (string, error) {
	data, err := os.ReadFile(args.Path)
	if err != nil {
		return "", fmt.Errorf("failed to read response file: %w", err)
	}
	return string(data), nil
}

func (b *MigratedBackend) executeHTTPRequest(
	ctx context.Context,
	rawParams SendRequestParams,
	variables map[string]string,
	collectionPath *string,
	requestName *string,
) (ResponseData, error) {
	params := interpolateParams(rawParams, variables)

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
	if certPath != "" && keyPath != "" {
		if cert, cErr := tls.LoadX509KeyPair(certPath, keyPath); cErr == nil {
			tlsCfg.Certificates = []tls.Certificate{cert}
		}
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

		// Attach cookies from collection jar + per-request overrides
		cookiePairs := make([]string, 0)
		if collectionPath != nil && *collectionPath != "" {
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

		if collectionPath != nil && *collectionPath != "" {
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
			})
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
		tmpFile := filepath.Join(os.TempDir(), fmt.Sprintf("apiark-resp-%s.txt", newUUID()))
		if wErr := os.WriteFile(tmpFile, respBytes, 0o600); wErr == nil {
			tempPathPtr = &tmpFile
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

	// Persist to history
	reqJSONBytes, _ := json.Marshal(params)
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
		RequestJSON:    string(reqJSONBytes),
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
		u, p, dom := strVal(auth["username"]), strVal(auth["password"]), strVal(auth["domain"])
		if dom != "" {
			u = dom + `\` + u
		}
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(u+":"+p)))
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

// ── Scripting (goja ES6+) & Declarative Assertions ──

func (b *MigratedBackend) SendRequestWithScripts(ctx context.Context, args SendRequestWithScriptsArgs) (ScriptedResponseData, error) {
	vars := make(map[string]string, len(args.Variables))
	for k, v := range args.Variables {
		vars[k] = v
	}
	envMutations := make(map[string]*string)
	consoleOut := make([]ConsoleEntry, 0)
	testResults := make([]TestResult, 0)
	assertionResults := make([]AssertionResult, 0)

	params := args.Params

	// Pre-request script
	if args.PreRequestScript != nil && strings.TrimSpace(*args.PreRequestScript) != "" {
		if err := runArkScript(*args.PreRequestScript, &params, nil, vars, envMutations, &consoleOut, &testResults); err != nil {
			consoleOut = append(consoleOut, ConsoleEntry{Level: "error", Message: "Pre-request script error: " + err.Error()})
		}
	}

	// Execute HTTP request
	resp, err := b.executeHTTPRequest(ctx, params, vars, args.CollectionPath, args.RequestName)
	if err != nil {
		return ScriptedResponseData{}, err
	}

	// Post-response script
	if args.PostResponseScript != nil && strings.TrimSpace(*args.PostResponseScript) != "" {
		if sErr := runArkScript(*args.PostResponseScript, &params, &resp, vars, envMutations, &consoleOut, &testResults); sErr != nil {
			consoleOut = append(consoleOut, ConsoleEntry{Level: "error", Message: "Post-response script error: " + sErr.Error()})
		}
	}

	// Test script
	if args.TestScript != nil && strings.TrimSpace(*args.TestScript) != "" {
		if sErr := runArkScript(*args.TestScript, &params, &resp, vars, envMutations, &consoleOut, &testResults); sErr != nil {
			errStr := sErr.Error()
			testResults = append(testResults, TestResult{Name: "Test script execution", Passed: false, Error: &errStr})
		}
	}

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

func runArkScript(
	script string,
	params *SendRequestParams,
	resp *ResponseData,
	vars map[string]string,
	envMutations map[string]*string,
	consoleOut *[]ConsoleEntry,
	testResults *[]TestResult,
) error {
	vm := goja.New()

	// Console object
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

	// Env object
	envObj := map[string]any{
		"get": func(k string) any {
			if v, ok := vars[k]; ok {
				return v
			}
			return nil
		},
		"set": func(k, v string) {
			vars[k] = v
			valCopy := v
			envMutations[k] = &valCopy
		},
		"unset": func(k string) {
			delete(vars, k)
			envMutations[k] = nil
		},
	}

	// Request object
	reqHeaders := make(map[string]string)
	for _, h := range params.Headers {
		if h.Enabled {
			reqHeaders[h.Key] = h.Value
		}
	}
	reqObj := map[string]any{
		"method":  params.Method,
		"url":     params.URL,
		"headers": reqHeaders,
		"setHeader": func(k, v string) {
			reqHeaders[k] = v
			for i := range params.Headers {
				if strings.EqualFold(params.Headers[i].Key, k) {
					params.Headers[i].Value = v
					params.Headers[i].Enabled = true
					return
				}
			}
			params.Headers = append(params.Headers, KeyValuePair{ID: newUUID(), Key: k, Value: v, Enabled: true})
		},
	}
	if params.Body != nil {
		reqObj["body"] = params.Body.Content
	}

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
		"env":      envObj,
		"request":  reqObj,
		"response": respObj,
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

	// Install ark.expect assertion helper in JS for full Chai-like chaining parity
	const expectBootstrap = `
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
    Object.defineProperty(chain, "true", { get: function() { assert(actual === true, "Expected " + actual + " to be true"); return chain; } });
    Object.defineProperty(chain, "false", { get: function() { assert(actual === false, "Expected " + actual + " to be false"); return chain; } });
    Object.defineProperty(chain, "null", { get: function() { assert(actual === null, "Expected " + actual + " to be null"); return chain; } });
    Object.defineProperty(chain, "undefined", { get: function() { assert(actual === undefined, "Expected " + actual + " to be undefined"); return chain; } });
    Object.defineProperty(chain, "ok", { get: function() { assert(Boolean(actual), "Expected " + actual + " to be truthy"); return chain; } });
    chain.to = chain;
    chain.be = chain;
    chain.have = chain;
    chain.is = chain;
    chain.that = chain;
    Object.defineProperty(chain, "not", { get: function() { return makeChain(!negate); } });
    return chain;
  }
  return makeChain(false);
};
`
	if _, err := vm.RunString(expectBootstrap); err != nil {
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

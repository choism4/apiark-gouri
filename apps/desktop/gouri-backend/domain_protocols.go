package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/tls"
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
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ── Pure Go RFC 6455 WebSocket Client (zero external deps!) ──

type wsConnHandle struct {
	conn net.Conn
	mu   sync.Mutex
}

func (w *wsConnHandle) writeFrame(opcode byte, payload []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	var hdr []byte
	hdr = append(hdr, 0x80|opcode)
	l := len(payload)
	switch {
	case l < 126:
		hdr = append(hdr, 0x80|byte(l))
	case l < 65536:
		hdr = append(hdr, 0x80|126, byte(l>>8), byte(l))
	default:
		var b8 [8]byte
		binary.BigEndian.PutUint64(b8[:], uint64(l))
		hdr = append(hdr, 0x80|127)
		hdr = append(hdr, b8[:]...)
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, l)
	for i := 0; i < l; i++ {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := w.conn.Write(hdr); err != nil {
		return err
	}
	_, err := w.conn.Write(masked)
	return err
}

func readWSFrame(r *bufio.Reader) (byte, []byte, error) {
	b0, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	b1, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	opcode := b0 & 0x0f
	masked := (b1 & 0x80) != 0
	length := uint64(b1 & 0x7f)
	if length == 126 {
		var b2 [2]byte
		if _, err := io.ReadFull(r, b2[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(b2[:]))
	} else if length == 127 {
		var b8 [8]byte
		if _, err := io.ReadFull(r, b8[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(b8[:])
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return opcode, payload, nil
}

type WsConnectArgs struct {
	ConnectionID string          `json:"connectionId"`
	Params       WsConnectParams `json:"params"`
}

type WsSendArgs struct {
	ConnectionID string `json:"connectionId"`
	Message      string `json:"message"`
}

type WsDisconnectArgs struct {
	ConnectionID string `json:"connectionId"`
}

func (b *MigratedBackend) WsConnect(_ context.Context, args WsConnectArgs) error {
	b.emit("ws:status", WsStatus{ConnectionID: args.ConnectionID, State: "connecting"})
	go func() {
		u, err := url.Parse(args.Params.URL)
		if err != nil {
			e := err.Error()
			b.emit("ws:status", WsStatus{ConnectionID: args.ConnectionID, State: "disconnected", Error: &e})
			return
		}
		host := u.Host
		if !strings.Contains(host, ":") {
			if u.Scheme == "wss" {
				host += ":443"
			} else {
				host += ":80"
			}
		}
		var conn net.Conn
		if u.Scheme == "wss" {
			conn, err = tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", host, &tls.Config{})
		} else {
			conn, err = net.DialTimeout("tcp", host, 10*time.Second)
		}
		if err != nil {
			e := err.Error()
			b.emit("ws:status", WsStatus{ConnectionID: args.ConnectionID, State: "disconnected", Error: &e})
			return
		}

		var keyBytes [16]byte
		_, _ = rand.Read(keyBytes[:])
		wsKey := base64.StdEncoding.EncodeToString(keyBytes[:])
		path := u.RequestURI()
		if path == "" {
			path = "/"
		}
		var reqBuf strings.Builder
		fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n",
			path, u.Host, wsKey)
		if len(args.Params.Protocols) > 0 {
			fmt.Fprintf(&reqBuf, "Sec-WebSocket-Protocol: %s\r\n", strings.Join(args.Params.Protocols, ", "))
		}
		for _, h := range args.Params.Headers {
			if h.Enabled && h.Key != "" {
				fmt.Fprintf(&reqBuf, "%s: %s\r\n", h.Key, h.Value)
			}
		}
		reqBuf.WriteString("\r\n")
		if _, err := conn.Write([]byte(reqBuf.String())); err != nil {
			_ = conn.Close()
			e := err.Error()
			b.emit("ws:status", WsStatus{ConnectionID: args.ConnectionID, State: "disconnected", Error: &e})
			return
		}

		br := bufio.NewReader(conn)
		statusLine, err := br.ReadString('\n')
		if err != nil || !strings.Contains(statusLine, "101") {
			_ = conn.Close()
			e := fmt.Sprintf("WebSocket handshake failed: %s", strings.TrimSpace(statusLine))
			b.emit("ws:status", WsStatus{ConnectionID: args.ConnectionID, State: "disconnected", Error: &e})
			return
		}
		// Consume headers
		expectedAccept := sha1.Sum([]byte(wsKey + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		_ = expectedAccept
		for {
			line, lErr := br.ReadString('\n')
			if lErr != nil || strings.TrimSpace(line) == "" {
				break
			}
		}

		handle := &wsConnHandle{conn: conn}
		b.wsMu.Lock()
		b.wsConns[args.ConnectionID] = handle
		b.wsMu.Unlock()
		b.emit("ws:status", WsStatus{ConnectionID: args.ConnectionID, State: "connected"})

		for {
			op, payload, rErr := readWSFrame(br)
			if rErr != nil {
				break
			}
			switch op {
			case 0x1: // text
				b.emit("ws:message", WsMessage{
					ConnectionID: args.ConnectionID,
					Direction:    "received",
					Content:      string(payload),
					MessageType:  "text",
					Timestamp:    utcNowRFC3339(),
					SizeBytes:    uint64(len(payload)),
				})
			case 0x2: // binary
				b.emit("ws:message", WsMessage{
					ConnectionID: args.ConnectionID,
					Direction:    "received",
					Content:      base64.StdEncoding.EncodeToString(payload),
					MessageType:  "binary",
					Timestamp:    utcNowRFC3339(),
					SizeBytes:    uint64(len(payload)),
				})
			case 0x9: // ping -> pong
				_ = handle.writeFrame(0xA, payload)
			case 0x8: // close
				_ = handle.writeFrame(0x8, nil)
				goto done
			}
		}
	done:
		_ = conn.Close()
		b.wsMu.Lock()
		delete(b.wsConns, args.ConnectionID)
		b.wsMu.Unlock()
		b.emit("ws:status", WsStatus{ConnectionID: args.ConnectionID, State: "disconnected"})
	}()
	return nil
}

func (b *MigratedBackend) WsSend(_ context.Context, args WsSendArgs) error {
	b.wsMu.Lock()
	h, ok := b.wsConns[args.ConnectionID]
	b.wsMu.Unlock()
	if !ok {
		return fmt.Errorf("WebSocket connection %q not found", args.ConnectionID)
	}
	if err := h.writeFrame(0x1, []byte(args.Message)); err != nil {
		return err
	}
	b.emit("ws:message", WsMessage{
		ConnectionID: args.ConnectionID,
		Direction:    "sent",
		Content:      args.Message,
		MessageType:  "text",
		Timestamp:    utcNowRFC3339(),
		SizeBytes:    uint64(len(args.Message)),
	})
	return nil
}

func (b *MigratedBackend) WsDisconnect(_ context.Context, args WsDisconnectArgs) error {
	b.wsMu.Lock()
	h, ok := b.wsConns[args.ConnectionID]
	delete(b.wsConns, args.ConnectionID)
	b.wsMu.Unlock()
	if ok && h != nil {
		_ = h.writeFrame(0x8, nil)
		_ = h.conn.Close()
	}
	return nil
}

// ── SSE Client ──

type SseConnectArgs struct {
	ConnectionID string           `json:"connectionId"`
	Params       SseConnectParams `json:"params"`
}

type SseDisconnectArgs struct {
	ConnectionID string `json:"connectionId"`
}

func (b *MigratedBackend) SseConnect(_ context.Context, args SseConnectArgs) error {
	ctx, cancel := context.WithCancel(context.Background())
	b.sseMu.Lock()
	if old, ok := b.sseConns[args.ConnectionID]; ok {
		old()
	}
	b.sseConns[args.ConnectionID] = cancel
	b.sseMu.Unlock()

	b.emit("sse:status", SseStatus{ConnectionID: args.ConnectionID, State: "connecting"})

	go func() {
		defer func() {
			b.sseMu.Lock()
			delete(b.sseConns, args.ConnectionID)
			b.sseMu.Unlock()
			b.emit("sse:status", SseStatus{ConnectionID: args.ConnectionID, State: "disconnected"})
		}()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, args.Params.URL, nil)
		if err != nil {
			e := err.Error()
			b.emit("sse:status", SseStatus{ConnectionID: args.ConnectionID, State: "disconnected", Error: &e})
			return
		}
		req.Header.Set("Accept", "text/event-stream")
		for _, h := range args.Params.Headers {
			if h.Enabled && h.Key != "" {
				req.Header.Add(h.Key, h.Value)
			}
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			e := err.Error()
			b.emit("sse:status", SseStatus{ConnectionID: args.ConnectionID, State: "disconnected", Error: &e})
			return
		}
		defer resp.Body.Close()
		b.emit("sse:status", SseStatus{ConnectionID: args.ConnectionID, State: "connected"})

		scanner := bufio.NewScanner(resp.Body)
		eventType := "message"
		var dataLines []string
		var eventID *string
		flush := func() {
			if len(dataLines) == 0 {
				return
			}
			b.emit("sse:event", SseEvent{
				ConnectionID: args.ConnectionID,
				EventType:    eventType,
				Data:         strings.Join(dataLines, "\n"),
				ID:           eventID,
				Timestamp:    utcNowRFC3339(),
			})
			eventType = "message"
			dataLines = nil
			eventID = nil
		}
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				flush()
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			if strings.HasPrefix(line, "event:") {
				eventType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			} else if strings.HasPrefix(line, "id:") {
				id := strings.TrimSpace(strings.TrimPrefix(line, "id:"))
				eventID = &id
			}
		}
		flush()
	}()
	return nil
}

func (b *MigratedBackend) SseDisconnect(_ context.Context, args SseDisconnectArgs) error {
	b.sseMu.Lock()
	cancel, ok := b.sseConns[args.ConnectionID]
	delete(b.sseConns, args.ConnectionID)
	b.sseMu.Unlock()
	if ok && cancel != nil {
		cancel()
	}
	return nil
}

// ── Socket.IO URL Builder ──

type SocketioBuildURLArgs struct {
	URL       string `json:"url"`
	Namespace string `json:"namespace"`
}

func (b *MigratedBackend) SocketioBuildURL(_ context.Context, args SocketioBuildURLArgs) (string, error) {
	base := strings.TrimSpace(args.URL)
	base = strings.Replace(base, "http://", "ws://", 1)
	base = strings.Replace(base, "https://", "wss://", 1)
	if !strings.HasPrefix(base, "ws://") && !strings.HasPrefix(base, "wss://") {
		base = "ws://" + base
	}
	base = strings.TrimRight(base, "/")
	out := base + "/socket.io/?EIO=4&transport=websocket"
	if ns := strings.TrimSpace(args.Namespace); ns != "" && ns != "/" {
		out += "&namespace=" + url.QueryEscape(ns)
	}
	return out, nil
}

// ── OAuth2 Flow & Token Store ──

type OauthStartFlowArgs struct {
	AuthConfig AuthConfig `json:"authConfig"`
}

type OauthGetTokenStatusArgs struct {
	Key string `json:"key"`
}

type OauthClearTokenArgs struct {
	Key string `json:"key"`
}

func oauthStoreKey(auth AuthConfig) string {
	return strVal(auth["tokenUrl"]) + "::" + strVal(auth["clientId"])
}

func (b *MigratedBackend) OauthStartFlow(ctx context.Context, args OauthStartFlowArgs) (string, error) {
	auth := args.AuthConfig
	grant := strVal(auth["grantType"])
	tokenURL := strVal(auth["tokenUrl"])
	clientID := strVal(auth["clientId"])
	clientSecret := strVal(auth["clientSecret"])
	scope := strVal(auth["scope"])

	form := url.Values{}
	switch grant {
	case "client_credentials":
		form.Set("grant_type", "client_credentials")
		form.Set("client_id", clientID)
		if clientSecret != "" {
			form.Set("client_secret", clientSecret)
		}
		if scope != "" {
			form.Set("scope", scope)
		}
	case "password":
		form.Set("grant_type", "password")
		form.Set("username", strVal(auth["username"]))
		form.Set("password", strVal(auth["password"]))
		form.Set("client_id", clientID)
		if clientSecret != "" {
			form.Set("client_secret", clientSecret)
		}
		if scope != "" {
			form.Set("scope", scope)
		}
	default: // authorization_code / implicit via local loopback callback
		callbackURL := strVal(auth["callbackUrl"])
		if callbackURL == "" {
			callbackURL = "http://127.0.0.1:0/callback"
		}
		cu, err := url.Parse(callbackURL)
		if err != nil {
			return "", fmt.Errorf("invalid callbackUrl: %w", err)
		}
		ln, err := net.Listen("tcp", cu.Host)
		if err != nil {
			ln, err = net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return "", err
			}
		}
		defer ln.Close()
		actualCallback := fmt.Sprintf("http://%s%s", ln.Addr().String(), cu.Path)
		if cu.Path == "" {
			actualCallback = fmt.Sprintf("http://%s/callback", ln.Addr().String())
		}

		var verifierBytes [32]byte
		_, _ = rand.Read(verifierBytes[:])
		verifier := base64.RawURLEncoding.EncodeToString(verifierBytes[:])
		chalSum := sha256.Sum256([]byte(verifier))
		challenge := base64.RawURLEncoding.EncodeToString(chalSum[:])
		state := newUUID()

		au, err := url.Parse(strVal(auth["authUrl"]))
		if err != nil {
			return "", fmt.Errorf("invalid authUrl: %w", err)
		}
		q := au.Query()
		q.Set("response_type", "code")
		q.Set("client_id", clientID)
		q.Set("redirect_uri", actualCallback)
		q.Set("state", state)
		if scope != "" {
			q.Set("scope", scope)
		}
		if usePkce, ok := auth["usePkce"].(bool); ok && usePkce {
			q.Set("code_challenge", challenge)
			q.Set("code_challenge_method", "S256")
		}
		au.RawQuery = q.Encode()

		codeCh := make(chan string, 1)
		errCh := make(chan error, 1)
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if e := r.URL.Query().Get("error"); e != "" {
				w.WriteHeader(400)
				_, _ = w.Write([]byte("OAuth failed: " + e))
				errCh <- fmt.Errorf("oauth error: %s", e)
				return
			}
			code := r.URL.Query().Get("code")
			_, _ = w.Write([]byte("<html><body><h3>Authorization complete. You may close this window.</h3></body></html>"))
			codeCh <- code
		})}
		go func() { _ = srv.Serve(ln) }()
		defer func() {
			sCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = srv.Shutdown(sCtx)
		}()

		openBrowserURL(au.String())

		var code string
		select {
		case code = <-codeCh:
		case err := <-errCh:
			return "", err
		case <-time.After(2 * time.Minute):
			return "", fmt.Errorf("oauth flow timed out waiting for callback")
		case <-ctx.Done():
			return "", ctx.Err()
		}

		form.Set("grant_type", "authorization_code")
		form.Set("code", code)
		form.Set("redirect_uri", actualCallback)
		form.Set("client_id", clientID)
		if clientSecret != "" {
			form.Set("client_secret", clientSecret)
		}
		if usePkce, ok := auth["usePkce"].(bool); ok && usePkce {
			form.Set("code_verifier", verifier)
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var tokResp struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int64  `json:"expires_in"`
		Error       string `json:"error"`
	}
	if err := json.Unmarshal(raw, &tokResp); err != nil || tokResp.AccessToken == "" {
		return "", fmt.Errorf("oauth token exchange failed (%d): %s", resp.StatusCode, string(raw))
	}
	var exp *int64
	if tokResp.ExpiresIn > 0 {
		v := time.Now().Unix() + tokResp.ExpiresIn
		exp = &v
	}
	tt := tokResp.TokenType
	if tt == "" {
		tt = "Bearer"
	}
	key := oauthStoreKey(auth)
	b.oauthMu.Lock()
	b.oauthTokens[key] = &oauthTokenRecord{AccessToken: tokResp.AccessToken, TokenType: tt, ExpiresAt: exp}
	b.oauthMu.Unlock()
	return tokResp.AccessToken, nil
}

func openBrowserURL(u string) {
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("open", u).Start()
	case "linux":
		_ = exec.Command("xdg-open", u).Start()
	case "windows":
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
	}
}

func (b *MigratedBackend) OauthGetTokenStatus(_ context.Context, args OauthGetTokenStatusArgs) (OAuthTokenStatus, error) {
	b.oauthMu.Lock()
	rec := b.oauthTokens[args.Key]
	b.oauthMu.Unlock()
	if rec == nil {
		return OAuthTokenStatus{HasToken: false}, nil
	}
	expired := rec.ExpiresAt != nil && time.Now().Unix() > *rec.ExpiresAt
	tt := rec.TokenType
	return OAuthTokenStatus{
		HasToken:  true,
		IsExpired: expired,
		ExpiresAt: rec.ExpiresAt,
		TokenType: &tt,
	}, nil
}

func (b *MigratedBackend) OauthClearToken(_ context.Context, args OauthClearTokenArgs) error {
	b.oauthMu.Lock()
	delete(b.oauthTokens, args.Key)
	b.oauthMu.Unlock()
	return nil
}

// ── Pure Go MQTT 3.1.1 Client (zero external deps!) ──

type mqttClientHandle struct {
	conn     net.Conn
	mu       sync.Mutex
	packetID uint16
}

func encodeMQTTRemainingLen(n int) []byte {
	var out []byte
	for {
		b := byte(n % 128)
		n /= 128
		if n > 0 {
			b |= 0x80
		}
		out = append(out, b)
		if n == 0 {
			break
		}
	}
	return out
}

func encodeMQTTString(s string) []byte {
	out := make([]byte, 2+len(s))
	binary.BigEndian.PutUint16(out[0:2], uint16(len(s)))
	copy(out[2:], s)
	return out
}

func (m *mqttClientHandle) writePacket(pktType byte, body []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var buf bytes.Buffer
	buf.WriteByte(pktType)
	buf.Write(encodeMQTTRemainingLen(len(body)))
	buf.Write(body)
	_, err := m.conn.Write(buf.Bytes())
	return err
}

type MqttConnectArgs struct {
	ConnectionID string            `json:"connectionId"`
	Params       MqttConnectParams `json:"params"`
}

type MqttSubscribeArgs struct {
	ConnectionID string `json:"connectionId"`
	Topic        string `json:"topic"`
	Qos          uint8  `json:"qos"`
}

type MqttPublishArgs struct {
	ConnectionID string `json:"connectionId"`
	Topic        string `json:"topic"`
	Payload      string `json:"payload"`
	Qos          uint8  `json:"qos"`
	Retain       bool   `json:"retain"`
}

type MqttDisconnectArgs struct {
	ConnectionID string `json:"connectionId"`
}

func (b *MigratedBackend) MqttConnect(_ context.Context, args MqttConnectArgs) error {
	host := strings.TrimPrefix(strings.TrimPrefix(args.Params.BrokerURL, "mqtt://"), "mqtts://")
	port := args.Params.Port
	if port == 0 {
		port = 1883
	}
	addr := net.JoinHostPort(host, strconv.Itoa(int(port)))
	var conn net.Conn
	var err error
	if strings.HasPrefix(args.Params.BrokerURL, "mqtts://") {
		conn, err = tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", addr, &tls.Config{})
	} else {
		conn, err = net.DialTimeout("tcp", addr, 10*time.Second)
	}
	if err != nil {
		return fmt.Errorf("MQTT connect failed: %w", err)
	}

	h := &mqttClientHandle{conn: conn}
	keepAlive := uint16(60)
	if args.Params.KeepAliveSecs != nil && *args.Params.KeepAliveSecs > 0 {
		keepAlive = *args.Params.KeepAliveSecs
	}
	var connectBody bytes.Buffer
	connectBody.Write(encodeMQTTString("MQTT"))
	connectBody.WriteByte(4) // 3.1.1
	var flags byte = 0x02    // clean session
	if args.Params.Username != nil && *args.Params.Username != "" {
		flags |= 0x80
	}
	if args.Params.Password != nil && *args.Params.Password != "" {
		flags |= 0x40
	}
	connectBody.WriteByte(flags)
	connectBody.WriteByte(byte(keepAlive >> 8))
	connectBody.WriteByte(byte(keepAlive))
	clientID := args.Params.ClientID
	if clientID == "" {
		clientID = "apiark-" + newUUID()[:8]
	}
	connectBody.Write(encodeMQTTString(clientID))
	if args.Params.Username != nil && *args.Params.Username != "" {
		connectBody.Write(encodeMQTTString(*args.Params.Username))
	}
	if args.Params.Password != nil && *args.Params.Password != "" {
		connectBody.Write(encodeMQTTString(*args.Params.Password))
	}
	if err := h.writePacket(0x10, connectBody.Bytes()); err != nil {
		_ = conn.Close()
		return err
	}

	b.mqttMu.Lock()
	b.mqttConns[args.ConnectionID] = h
	b.mqttMu.Unlock()

	go func() {
		defer func() {
			_ = conn.Close()
			b.mqttMu.Lock()
			delete(b.mqttConns, args.ConnectionID)
			b.mqttMu.Unlock()
		}()
		br := bufio.NewReader(conn)
		for {
			hdr, rErr := br.ReadByte()
			if rErr != nil {
				b.emit("mqtt:error:"+args.ConnectionID, rErr.Error())
				return
			}
			// Decode remaining length
			mult := 1
			remLen := 0
			for {
				eb, eErr := br.ReadByte()
				if eErr != nil {
					return
				}
				remLen += int(eb&0x7f) * mult
				if eb&0x80 == 0 {
					break
				}
				mult *= 128
			}
			body := make([]byte, remLen)
			if _, fErr := io.ReadFull(br, body); fErr != nil {
				return
			}
			switch hdr >> 4 {
			case 2: // CONNACK
				b.emit("mqtt:connected:"+args.ConnectionID, nil)
			case 3: // PUBLISH
				if len(body) >= 2 {
					tLen := int(binary.BigEndian.Uint16(body[0:2]))
					if 2+tLen <= len(body) {
						topic := string(body[2 : 2+tLen])
						pos := 2 + tLen
						qos := (hdr >> 1) & 0x03
						if qos > 0 && pos+2 <= len(body) {
							pos += 2
						}
						b.emit("mqtt:message:"+args.ConnectionID, MqttMessage{
							Topic:     topic,
							Payload:   string(body[pos:]),
							Qos:       qos,
							Retain:    (hdr & 0x01) != 0,
							Timestamp: utcNowRFC3339(),
						})
					}
				}
			}
		}
	}()
	return nil
}

func (b *MigratedBackend) MqttSubscribe(_ context.Context, args MqttSubscribeArgs) error {
	b.mqttMu.Lock()
	h, ok := b.mqttConns[args.ConnectionID]
	b.mqttMu.Unlock()
	if !ok {
		return fmt.Errorf("MQTT connection %q not found", args.ConnectionID)
	}
	h.mu.Lock()
	h.packetID++
	pid := h.packetID
	h.mu.Unlock()
	var body bytes.Buffer
	body.WriteByte(byte(pid >> 8))
	body.WriteByte(byte(pid))
	body.Write(encodeMQTTString(args.Topic))
	body.WriteByte(args.Qos & 0x03)
	return h.writePacket(0x82, body.Bytes())
}

func (b *MigratedBackend) MqttPublish(_ context.Context, args MqttPublishArgs) error {
	b.mqttMu.Lock()
	h, ok := b.mqttConns[args.ConnectionID]
	b.mqttMu.Unlock()
	if !ok {
		return fmt.Errorf("MQTT connection %q not found", args.ConnectionID)
	}
	var hdr byte = 0x30 | ((args.Qos & 0x03) << 1)
	if args.Retain {
		hdr |= 0x01
	}
	var body bytes.Buffer
	body.Write(encodeMQTTString(args.Topic))
	if args.Qos > 0 {
		h.mu.Lock()
		h.packetID++
		pid := h.packetID
		h.mu.Unlock()
		body.WriteByte(byte(pid >> 8))
		body.WriteByte(byte(pid))
	}
	body.WriteString(args.Payload)
	return h.writePacket(hdr, body.Bytes())
}

func (b *MigratedBackend) MqttDisconnect(_ context.Context, args MqttDisconnectArgs) error {
	b.mqttMu.Lock()
	h, ok := b.mqttConns[args.ConnectionID]
	delete(b.mqttConns, args.ConnectionID)
	b.mqttMu.Unlock()
	if ok && h != nil {
		_ = h.writePacket(0xE0, nil)
		_ = h.conn.Close()
	}
	return nil
}

// ── gRPC (.proto parser + dynamic HTTP/2 gRPC framed client) ──

type parsedProtoSchema struct {
	Package  string
	Services []GrpcServiceInfo
}

type GrpcLoadProtoArgs struct {
	ConnectionID string `json:"connectionId"`
	ProtoPath    string `json:"protoPath"`
}

type GrpcCallUnaryArgs struct {
	ConnectionID string              `json:"connectionId"`
	Address      string              `json:"address"`
	ServiceName  string              `json:"serviceName"`
	MethodName   string              `json:"methodName"`
	RequestJSON  string              `json:"requestJson"`
	Metadata     []GrpcMetadataEntry `json:"metadata"`
}

type GrpcCallStreamArgs struct {
	ConnectionID string              `json:"connectionId"`
	Address      string              `json:"address"`
	ServiceName  string              `json:"serviceName"`
	MethodName   string              `json:"methodName"`
	MessagesJSON []string            `json:"messagesJson"`
	Metadata     []GrpcMetadataEntry `json:"metadata"`
}

type GrpcDisconnectArgs struct {
	Address string `json:"address"`
}

var (
	protoPkgRe = regexp.MustCompile(`(?m)^\s*package\s+([a-zA-Z0-9_.]+)\s*;`)
	protoSvcRe = regexp.MustCompile(`(?s)service\s+([a-zA-Z0-9_]+)\s*\{([^}]*)\}`)
	protoRpcRe = regexp.MustCompile(`rpc\s+([a-zA-Z0-9_]+)\s*\(\s*(stream\s+)?([a-zA-Z0-9_.]+)\s*\)\s*returns\s*\(\s*(stream\s+)?([a-zA-Z0-9_.]+)\s*\)`)
)

func (b *MigratedBackend) GrpcLoadProto(_ context.Context, args GrpcLoadProtoArgs) ([]GrpcServiceInfo, error) {
	data, err := os.ReadFile(args.ProtoPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read proto file: %w", err)
	}
	src := string(data)
	pkg := ""
	if m := protoPkgRe.FindStringSubmatch(src); len(m) > 1 {
		pkg = m[1]
	}
	services := make([]GrpcServiceInfo, 0)
	for _, sm := range protoSvcRe.FindAllStringSubmatch(src, -1) {
		svcName := sm[1]
		fullSvc := svcName
		if pkg != "" {
			fullSvc = pkg + "." + svcName
		}
		methods := make([]GrpcMethodInfo, 0)
		for _, rm := range protoRpcRe.FindAllStringSubmatch(sm[2], -1) {
			inStream := strings.TrimSpace(rm[2]) != ""
			outStream := strings.TrimSpace(rm[4]) != ""
			callType := "unary"
			switch {
			case inStream && outStream:
				callType = "bidiStreaming"
			case inStream:
				callType = "clientStreaming"
			case outStream:
				callType = "serverStreaming"
			}
			methods = append(methods, GrpcMethodInfo{
				Name:       rm[1],
				FullName:   "/" + fullSvc + "/" + rm[1],
				InputType:  rm[3],
				OutputType: rm[5],
				CallType:   callType,
			})
		}
		services = append(services, GrpcServiceInfo{
			Name:     svcName,
			FullName: fullSvc,
			Methods:  methods,
		})
	}
	b.grpcMu.Lock()
	b.grpcProtos[args.ConnectionID] = &parsedProtoSchema{Package: pkg, Services: services}
	b.grpcMu.Unlock()
	return services, nil
}

func frameGRPC(payload []byte) []byte {
	out := make([]byte, 5+len(payload))
	out[0] = 0 // uncompressed
	binary.BigEndian.PutUint32(out[1:5], uint32(len(payload)))
	copy(out[5:], payload)
	return out
}

func doGRPCRequest(ctx context.Context, address, serviceName, methodName string, payloads [][]byte, metadata []GrpcMetadataEntry) (GrpcResponse, error) {
	target := strings.TrimSpace(address)
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		target = "http://" + target
	}
	endpoint := fmt.Sprintf("%s/%s/%s", strings.TrimRight(target, "/"), strings.TrimPrefix(serviceName, "/"), methodName)

	var body bytes.Buffer
	for _, p := range payloads {
		body.Write(frameGRPC(p))
	}

	tr := &http.Transport{
		Protocols: new(http.Protocols),
	}
	tr.Protocols.SetHTTP2(true)
	tr.Protocols.SetUnencryptedHTTP2(true)
	client := &http.Client{Transport: tr, Timeout: 30 * time.Second}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return GrpcResponse{}, err
	}
	req.Header.Set("Content-Type", "application/grpc+json")
	req.Header.Set("TE", "trailers")
	for _, md := range metadata {
		if md.Key != "" {
			req.Header.Add(md.Key, md.Value)
		}
	}

	t0 := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return GrpcResponse{}, fmt.Errorf("gRPC call failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	elapsed := uint64(time.Since(t0).Milliseconds())

	var decoded []byte
	if len(raw) >= 5 {
		msgLen := binary.BigEndian.Uint32(raw[1:5])
		if int(5+msgLen) <= len(raw) {
			decoded = raw[5 : 5+msgLen]
		} else {
			decoded = raw[5:]
		}
	} else {
		decoded = raw
	}
	statusCode := int32(0)
	statusMsg := "OK"
	if sc := resp.Trailer.Get("Grpc-Status"); sc != "" {
		if n, pErr := strconv.Atoi(sc); pErr == nil {
			statusCode = int32(n)
		}
	} else if sc := resp.Header.Get("Grpc-Status"); sc != "" {
		if n, pErr := strconv.Atoi(sc); pErr == nil {
			statusCode = int32(n)
		}
	}
	if sm := resp.Trailer.Get("Grpc-Message"); sm != "" {
		statusMsg = sm
	} else if sm := resp.Header.Get("Grpc-Message"); sm != "" {
		statusMsg = sm
	}
	outMeta := make([]GrpcMetadataEntry, 0, len(resp.Header))
	for k, vals := range resp.Header {
		for _, v := range vals {
			outMeta = append(outMeta, GrpcMetadataEntry{Key: k, Value: v})
		}
	}
	return GrpcResponse{
		StatusCode:    statusCode,
		StatusMessage: statusMsg,
		Body:          string(decoded),
		TimeMs:        elapsed,
		Metadata:      outMeta,
	}, nil
}

func (b *MigratedBackend) GrpcCallUnary(ctx context.Context, args GrpcCallUnaryArgs) (GrpcResponse, error) {
	return doGRPCRequest(ctx, args.Address, args.ServiceName, args.MethodName, [][]byte{[]byte(args.RequestJSON)}, args.Metadata)
}

func (b *MigratedBackend) GrpcCallServerStream(ctx context.Context, args GrpcCallUnaryArgs) error {
	eventName := "grpc:stream:" + args.ConnectionID
	go func() {
		resp, err := doGRPCRequest(ctx, args.Address, args.ServiceName, args.MethodName, [][]byte{[]byte(args.RequestJSON)}, args.Metadata)
		if err != nil {
			b.emit(eventName, map[string]any{"type": "error", "error": err.Error()})
			return
		}
		b.emit(eventName, map[string]any{"type": "message", "data": resp.Body})
		b.emit(eventName, map[string]any{"type": "end", "statusCode": resp.StatusCode, "timeMs": resp.TimeMs})
	}()
	return nil
}

func (b *MigratedBackend) GrpcCallClientStream(ctx context.Context, args GrpcCallStreamArgs) (GrpcResponse, error) {
	payloads := make([][]byte, len(args.MessagesJSON))
	for i, m := range args.MessagesJSON {
		payloads[i] = []byte(m)
	}
	return doGRPCRequest(ctx, args.Address, args.ServiceName, args.MethodName, payloads, args.Metadata)
}

func (b *MigratedBackend) GrpcCallBidiStream(ctx context.Context, args GrpcCallStreamArgs) (GrpcResponse, error) {
	return b.GrpcCallClientStream(ctx, args)
}

func (b *MigratedBackend) GrpcDisconnect(_ context.Context, _ GrpcDisconnectArgs) error {
	return nil
}

// ── HTTP Proxy Capture & X.509 CA Generation ──

type ProxyStartArgs struct {
	Port uint16 `json:"port"`
}

type ProxySetPassthroughArgs struct {
	Domains []string `json:"domains"`
}

func (b *MigratedBackend) proxyCAPaths() (certPath, keyPath string) {
	dir := filepath.Join(b.apiarkDir, "proxy-ca")
	return filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
}

func (b *MigratedBackend) ProxyCaExists(_ context.Context) (bool, error) {
	certPath, keyPath := b.proxyCAPaths()
	_, errC := os.Stat(certPath)
	_, errK := os.Stat(keyPath)
	return errC == nil && errK == nil, nil
}

func (b *MigratedBackend) ProxyGenerateCa(_ context.Context) (string, error) {
	certPath, keyPath := b.proxyCAPaths()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "ApiArk Local Proxy CA",
			Organization: []string{"ApiArk"},
		},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return "", err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return "", err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := atomicWriteFile(certPath, certPEM, 0o644); err != nil {
		return "", err
	}
	if err := atomicWriteFile(keyPath, keyPEM, 0o600); err != nil {
		return "", err
	}
	return certPath, nil
}

func (b *MigratedBackend) ProxyGetCaCert(_ context.Context) (string, error) {
	certPath, _ := b.proxyCAPaths()
	data, err := os.ReadFile(certPath)
	if err != nil {
		return "", fmt.Errorf("CA certificate not generated yet: %w", err)
	}
	return string(data), nil
}

func (b *MigratedBackend) ProxyStart(_ context.Context, args ProxyStartArgs) (ProxyStatus, error) {
	b.proxyMu.Lock()
	if b.proxyRunning {
		st := ProxyStatus{Running: true, Port: b.proxyPort, CaptureCount: len(b.proxyCaptures)}
		b.proxyMu.Unlock()
		return st, nil
	}
	b.proxyMu.Unlock()

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", args.Port))
	if err != nil {
		return ProxyStatus{}, fmt.Errorf("failed to start proxy on port %d: %w", args.Port, err)
	}
	actualPort := uint16(ln.Addr().(*net.TCPAddr).Port)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				dst, dErr := net.DialTimeout("tcp", r.Host, 10*time.Second)
				if dErr != nil {
					http.Error(w, dErr.Error(), http.StatusBadGateway)
					return
				}
				hj, ok := w.(http.Hijacker)
				if !ok {
					_ = dst.Close()
					return
				}
				src, _, hErr := hj.Hijack()
				if hErr != nil {
					_ = dst.Close()
					return
				}
				_, _ = src.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
				go func() { _, _ = io.Copy(dst, src); _ = dst.Close() }()
				go func() { _, _ = io.Copy(src, dst); _ = src.Close() }()
				return
			}
			t0 := time.Now()
			reqBody, _ := io.ReadAll(r.Body)
			outReq, _ := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), bytes.NewReader(reqBody))
			outReq.Header = r.Header.Clone()
			resp, dErr := http.DefaultTransport.RoundTrip(outReq)
			if dErr != nil {
				http.Error(w, dErr.Error(), http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			respBody, _ := io.ReadAll(resp.Body)
			for k, vals := range resp.Header {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(respBody)

			reqHdrs := make(map[string]string, len(r.Header))
			for k, v := range r.Header {
				reqHdrs[k] = strings.Join(v, ", ")
			}
			respHdrs := make(map[string]string, len(resp.Header))
			for k, v := range resp.Header {
				respHdrs[k] = strings.Join(v, ", ")
			}
			st := uint16(resp.StatusCode)
			var reqBodyPtr, respBodyPtr *string
			if len(reqBody) > 0 {
				s := string(reqBody)
				reqBodyPtr = &s
			}
			if len(respBody) > 0 {
				s := string(respBody)
				respBodyPtr = &s
			}
			capItem := CapturedRequest{
				ID:              newUUID(),
				Method:          r.Method,
				URL:             r.URL.String(),
				RequestHeaders:  reqHdrs,
				RequestBody:     reqBodyPtr,
				Status:          &st,
				ResponseHeaders: respHdrs,
				ResponseBody:    respBodyPtr,
				TimeMs:          uint64(time.Since(t0).Milliseconds()),
				Timestamp:       utcNowRFC3339(),
			}
			b.proxyMu.Lock()
			b.proxyCaptures = append([]CapturedRequest{capItem}, b.proxyCaptures...)
			if len(b.proxyCaptures) > 500 {
				b.proxyCaptures = b.proxyCaptures[:500]
			}
			b.proxyMu.Unlock()
			b.emit("proxy:capture", capItem)
		}),
	}

	b.proxyMu.Lock()
	b.proxyServer = srv
	b.proxyListener = ln
	b.proxyPort = actualPort
	b.proxyRunning = true
	count := len(b.proxyCaptures)
	b.proxyMu.Unlock()

	go func() { _ = srv.Serve(ln) }()
	return ProxyStatus{Running: true, Port: actualPort, CaptureCount: count}, nil
}

func (b *MigratedBackend) ProxyStop(_ context.Context) (ProxyStatus, error) {
	b.proxyMu.Lock()
	srv := b.proxyServer
	b.proxyServer = nil
	b.proxyListener = nil
	b.proxyRunning = false
	count := len(b.proxyCaptures)
	b.proxyMu.Unlock()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
	return ProxyStatus{Running: false, Port: 0, CaptureCount: count}, nil
}

func (b *MigratedBackend) ProxyStatus(_ context.Context) (ProxyStatus, error) {
	b.proxyMu.Lock()
	defer b.proxyMu.Unlock()
	return ProxyStatus{Running: b.proxyRunning, Port: b.proxyPort, CaptureCount: len(b.proxyCaptures)}, nil
}

func (b *MigratedBackend) ProxyGetCaptures(_ context.Context) ([]CapturedRequest, error) {
	b.proxyMu.Lock()
	defer b.proxyMu.Unlock()
	out := make([]CapturedRequest, len(b.proxyCaptures))
	copy(out, b.proxyCaptures)
	return out, nil
}

func (b *MigratedBackend) ProxyClearCaptures(_ context.Context) error {
	b.proxyMu.Lock()
	b.proxyCaptures = make([]CapturedRequest, 0)
	b.proxyMu.Unlock()
	return nil
}

func (b *MigratedBackend) ProxySetPassthrough(_ context.Context, args ProxySetPassthroughArgs) error {
	b.proxyMu.Lock()
	b.proxyPass = append([]string(nil), args.Domains...)
	b.proxyMu.Unlock()
	return nil
}

package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"html"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ── cURL Parser & Exporter ──

type ParseCurlCommandArgs struct {
	Input string `json:"input"`
}

type ExportCurlCommandArgs struct {
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers"`
	Body      *string           `json:"body"`
	AuthBasic *[2]string        `json:"authBasic"`
}

func tokenizeShellArgs(input string) []string {
	// Normalize line continuations
	s := strings.ReplaceAll(input, "\\\r\n", " ")
	s = strings.ReplaceAll(s, "\\\n", " ")
	var tokens []string
	var cur strings.Builder
	inSingle, inDouble, escaped := false, false, false
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if c == '\\' && !inSingle {
			escaped = true
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if !inSingle && !inDouble && (c == ' ' || c == '\t' || c == '\n' || c == '\r') {
			flush()
			continue
		}
		cur.WriteByte(c)
	}
	flush()
	return tokens
}

func (b *MigratedBackend) ParseCurlCommand(_ context.Context, args ParseCurlCommandArgs) (ParsedCurlRequest, error) {
	tokens := tokenizeShellArgs(args.Input)
	if len(tokens) == 0 {
		return ParsedCurlRequest{}, fmt.Errorf("empty cURL command")
	}
	if strings.EqualFold(tokens[0], "curl") {
		tokens = tokens[1:]
	}
	res := ParsedCurlRequest{
		Method:          "",
		Headers:         make(map[string]string),
		VerifySSL:       true,
		FollowRedirects: false,
	}
	var dataParts []string
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		next := func() string {
			if i+1 < len(tokens) {
				i++
				return tokens[i]
			}
			return ""
		}
		switch tok {
		case "-X", "--request":
			res.Method = strings.ToUpper(next())
		case "-H", "--header":
			hdr := next()
			if idx := strings.IndexByte(hdr, ':'); idx > 0 {
				res.Headers[strings.TrimSpace(hdr[:idx])] = strings.TrimSpace(hdr[idx+1:])
			}
		case "-d", "--data", "--data-raw", "--data-binary", "--data-urlencode":
			dataParts = append(dataParts, next())
		case "-u", "--user":
			cred := next()
			parts := strings.SplitN(cred, ":", 2)
			pair := [2]string{parts[0], ""}
			if len(parts) > 1 {
				pair[1] = parts[1]
			}
			res.AuthBasic = &pair
		case "-k", "--insecure":
			res.VerifySSL = false
		case "-L", "--location":
			res.FollowRedirects = true
		case "-A", "--user-agent":
			res.Headers["User-Agent"] = next()
		case "-e", "--referer":
			res.Headers["Referer"] = next()
		case "-b", "--cookie":
			res.Headers["Cookie"] = next()
		case "--url":
			res.URL = next()
		default:
			if !strings.HasPrefix(tok, "-") && res.URL == "" {
				res.URL = tok
			}
		}
	}
	if len(dataParts) > 0 {
		joined := strings.Join(dataParts, "&")
		res.Body = &joined
		if res.Method == "" {
			res.Method = "POST"
		}
		bt := "raw"
		for k, v := range res.Headers {
			if strings.EqualFold(k, "Content-Type") {
				lv := strings.ToLower(v)
				switch {
				case strings.Contains(lv, "json"):
					bt = "json"
				case strings.Contains(lv, "xml"):
					bt = "xml"
				case strings.Contains(lv, "x-www-form-urlencoded"):
					bt = "urlencoded"
				}
			}
		}
		if bt == "raw" && (strings.HasPrefix(strings.TrimSpace(joined), "{") || strings.HasPrefix(strings.TrimSpace(joined), "[")) {
			bt = "json"
		}
		res.BodyType = &bt
	}
	if res.Method == "" {
		res.Method = "GET"
	}
	if res.URL == "" {
		return ParsedCurlRequest{}, fmt.Errorf("no URL found in cURL command")
	}
	return res, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (b *MigratedBackend) ExportCurlCommand(_ context.Context, args ExportCurlCommandArgs) (string, error) {
	parts := []string{"curl"}
	method := strings.ToUpper(strings.TrimSpace(args.Method))
	if method != "" && method != "GET" {
		parts = append(parts, "-X", method)
	}
	parts = append(parts, shellQuote(args.URL))

	keys := make([]string, 0, len(args.Headers))
	for k := range args.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts = append(parts, "-H", shellQuote(fmt.Sprintf("%s: %s", k, args.Headers[k])))
	}
	if args.AuthBasic != nil {
		parts = append(parts, "-u", shellQuote(args.AuthBasic[0]+":"+args.AuthBasic[1]))
	}
	if args.Body != nil && *args.Body != "" {
		parts = append(parts, "-d", shellQuote(*args.Body))
	}
	return strings.Join(parts, " \\\n  "), nil
}

// ── Import / Export ──

type DetectImportFormatArgs struct {
	FilePath string `json:"filePath"`
}

type ImportPreviewArgs struct {
	FilePath string `json:"filePath"`
	Format   string `json:"format"`
}

type ImportCollectionArgs struct {
	FilePath  string `json:"filePath"`
	Format    string `json:"format"`
	TargetDir string `json:"targetDir"`
}

type ImportEnvironmentArgs struct {
	FilePath       string `json:"filePath"`
	CollectionPath string `json:"collectionPath"`
}

type ExportCollectionArgs struct {
	CollectionPath string `json:"collectionPath"`
	Format         string `json:"format"`
}

type parsedImportCollection struct {
	Name         string
	Requests     []importedReq
	Folders      int
	Environments []EnvironmentData
	Warnings     []ImportWarning
}

type importedReq struct {
	Folder string
	File   RequestFile
}

func (b *MigratedBackend) DetectImportFormat(_ context.Context, args DetectImportFormatArgs) (string, error) {
	info, err := os.Stat(args.FilePath)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		if _, err := os.Stat(filepath.Join(args.FilePath, "bruno.json")); err == nil {
			return "bruno", nil
		}
		return "bruno", nil
	}
	data, err := os.ReadFile(args.FilePath)
	if err != nil {
		return "", err
	}
	text := string(data)
	var m map[string]any
	if json.Unmarshal(data, &m) == nil {
		if _, ok := m["openapi"]; ok {
			return "openapi", nil
		}
		if _, ok := m["swagger"]; ok {
			return "openapi", nil
		}
		if _, ok := m["log"]; ok {
			return "har", nil
		}
		if _, ok := m["_type"]; ok {
			return "insomnia", nil
		}
		if _, ok := m["v"]; ok {
			if _, hasReqs := m["requests"]; hasReqs {
				return "hoppscotch", nil
			}
		}
		if infoMap, ok := m["info"].(map[string]any); ok {
			if schema, ok := infoMap["schema"].(string); ok && strings.Contains(schema, "postman") {
				return "postman", nil
			}
		}
		if _, ok := m["item"]; ok {
			return "postman", nil
		}
	}
	if strings.Contains(text, "openapi:") || strings.Contains(text, "swagger:") {
		return "openapi", nil
	}
	return "postman", nil
}

func parseImportedCollection(filePath, format string) (*parsedImportCollection, error) {
	col := &parsedImportCollection{
		Name:     strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath)),
		Requests: make([]importedReq, 0),
		Warnings: make([]ImportWarning, 0),
	}
	if format == "bruno" {
		_ = filepath.WalkDir(filePath, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".bru") {
				return nil
			}
			raw, rErr := os.ReadFile(p)
			if rErr != nil {
				return nil
			}
			rf := parseBruFile(string(raw), strings.TrimSuffix(d.Name(), ".bru"))
			rel, _ := filepath.Rel(filePath, filepath.Dir(p))
			if rel == "." {
				rel = ""
			}
			col.Requests = append(col.Requests, importedReq{Folder: rel, File: rf})
			return nil
		})
		return col, nil
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		if yErr := yaml.Unmarshal(data, &root); yErr != nil {
			return nil, fmt.Errorf("failed to parse %s file: %w", format, err)
		}
	}
	switch format {
	case "postman":
		if info, ok := root["info"].(map[string]any); ok {
			if n := strVal(info["name"]); n != "" {
				col.Name = n
			}
		}
		var walkPostman func(items []any, folder string)
		walkPostman = func(items []any, folder string) {
			for _, it := range items {
				m, ok := it.(map[string]any)
				if !ok {
					continue
				}
				name := strVal(m["name"])
				if sub, ok := m["item"].([]any); ok {
					col.Folders++
					subFolder := name
					if folder != "" {
						subFolder = filepath.Join(folder, sanitizeSlug(name))
					} else {
						subFolder = sanitizeSlug(name)
					}
					walkPostman(sub, subFolder)
					continue
				}
				reqMap, _ := m["request"].(map[string]any)
				if reqMap == nil {
					continue
				}
				method := strings.ToUpper(strVal(reqMap["method"]))
				if method == "" {
					method = "GET"
				}
				rawURL := ""
				switch u := reqMap["url"].(type) {
				case string:
					rawURL = u
				case map[string]any:
					rawURL = strVal(u["raw"])
				}
				headers := make(map[string]string)
				if hdrs, ok := reqMap["header"].([]any); ok {
					for _, h := range hdrs {
						if hm, ok := h.(map[string]any); ok {
							if k := strVal(hm["key"]); k != "" {
								headers[k] = strVal(hm["value"])
							}
						}
					}
				}
				var body *RequestBodyFile
				if bm, ok := reqMap["body"].(map[string]any); ok {
					mode := strVal(bm["mode"])
					if mode == "raw" {
						body = &RequestBodyFile{Type: "json", Content: strVal(bm["raw"])}
					}
				}
				col.Requests = append(col.Requests, importedReq{
					Folder: folder,
					File: RequestFile{
						Name:    name,
						Method:  method,
						URL:     rawURL,
						Headers: headers,
						Body:    body,
					},
				})
			}
		}
		if items, ok := root["item"].([]any); ok {
			walkPostman(items, "")
		}
	case "openapi":
		if info, ok := root["info"].(map[string]any); ok {
			if t := strVal(info["title"]); t != "" {
				col.Name = t
			}
		}
		baseURL := "https://api.example.com"
		if servers, ok := root["servers"].([]any); ok && len(servers) > 0 {
			if sm, ok := servers[0].(map[string]any); ok && strVal(sm["url"]) != "" {
				baseURL = strings.TrimRight(strVal(sm["url"]), "/")
			}
		}
		if paths, ok := root["paths"].(map[string]any); ok {
			for pKey, pVal := range paths {
				pm, ok := pVal.(map[string]any)
				if !ok {
					continue
				}
				for method, opVal := range pm {
					lm := strings.ToUpper(method)
					if lm != "GET" && lm != "POST" && lm != "PUT" && lm != "PATCH" && lm != "DELETE" && lm != "HEAD" && lm != "OPTIONS" {
						continue
					}
					op, _ := opVal.(map[string]any)
					name := strVal(op["summary"])
					if name == "" {
						name = strVal(op["operationId"])
					}
					if name == "" {
						name = lm + " " + pKey
					}
					desc := strVal(op["description"])
					var descPtr *string
					if desc != "" {
						descPtr = &desc
					}
					col.Requests = append(col.Requests, importedReq{
						File: RequestFile{
							Name:        name,
							Method:      lm,
							URL:         baseURL + pKey,
							Description: descPtr,
							Headers:     make(map[string]string),
						},
					})
				}
			}
		}
	case "insomnia":
		if resources, ok := root["resources"].([]any); ok {
			for _, r := range resources {
				rm, ok := r.(map[string]any)
				if !ok {
					continue
				}
				switch strVal(rm["_type"]) {
				case "workspace":
					if n := strVal(rm["name"]); n != "" {
						col.Name = n
					}
				case "request_group":
					col.Folders++
				case "request":
					headers := make(map[string]string)
					if hs, ok := rm["headers"].([]any); ok {
						for _, h := range hs {
							if hm, ok := h.(map[string]any); ok && strVal(hm["name"]) != "" {
								headers[strVal(hm["name"])] = strVal(hm["value"])
							}
						}
					}
					var body *RequestBodyFile
					if bm, ok := rm["body"].(map[string]any); ok && strVal(bm["text"]) != "" {
						body = &RequestBodyFile{Type: "json", Content: strVal(bm["text"])}
					}
					col.Requests = append(col.Requests, importedReq{
						File: RequestFile{
							Name:    strVal(rm["name"]),
							Method:  strings.ToUpper(strVal(rm["method"])),
							URL:     strVal(rm["url"]),
							Headers: headers,
							Body:    body,
						},
					})
				}
			}
		}
	case "har":
		if logObj, ok := root["log"].(map[string]any); ok {
			if entries, ok := logObj["entries"].([]any); ok {
				for idx, e := range entries {
					em, ok := e.(map[string]any)
					if !ok {
						continue
					}
					rm, _ := em["request"].(map[string]any)
					if rm == nil {
						continue
					}
					headers := make(map[string]string)
					if hs, ok := rm["headers"].([]any); ok {
						for _, h := range hs {
							if hm, ok := h.(map[string]any); ok {
								k := strVal(hm["name"])
								if k != "" && !strings.HasPrefix(k, ":") {
									headers[k] = strVal(hm["value"])
								}
							}
						}
					}
					col.Requests = append(col.Requests, importedReq{
						File: RequestFile{
							Name:    fmt.Sprintf("Request %d", idx+1),
							Method:  strings.ToUpper(strVal(rm["method"])),
							URL:     strVal(rm["url"]),
							Headers: headers,
						},
					})
				}
			}
		}
	case "hoppscotch":
		if n := strVal(root["name"]); n != "" {
			col.Name = n
		}
		if reqs, ok := root["requests"].([]any); ok {
			for _, r := range reqs {
				rm, ok := r.(map[string]any)
				if !ok {
					continue
				}
				col.Requests = append(col.Requests, importedReq{
					File: RequestFile{
						Name:    strVal(rm["name"]),
						Method:  strings.ToUpper(strVal(rm["method"])),
						URL:     strVal(rm["endpoint"]),
						Headers: make(map[string]string),
					},
				})
			}
		}
	}
	return col, nil
}

func parseBruFile(content, fallbackName string) RequestFile {
	rf := RequestFile{Name: fallbackName, Method: "GET", Headers: make(map[string]string)}
	for _, line := range strings.Split(content, "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "name:") {
			rf.Name = strings.TrimSpace(strings.TrimPrefix(l, "name:"))
		} else if strings.HasPrefix(l, "url:") {
			rf.URL = strings.TrimSpace(strings.TrimPrefix(l, "url:"))
		} else if l == "post {" || l == "put {" || l == "patch {" || l == "delete {" {
			rf.Method = strings.ToUpper(strings.TrimSuffix(l, " {"))
		}
	}
	return rf
}

func (b *MigratedBackend) ImportPreview(_ context.Context, args ImportPreviewArgs) (ImportPreview, error) {
	parsed, err := parseImportedCollection(args.FilePath, args.Format)
	if err != nil {
		return ImportPreview{}, err
	}
	return ImportPreview{
		CollectionName:   parsed.Name,
		RequestCount:     len(parsed.Requests),
		FolderCount:      parsed.Folders,
		EnvironmentCount: len(parsed.Environments),
		Warnings:         parsed.Warnings,
	}, nil
}

func (b *MigratedBackend) ImportCollection(ctx context.Context, args ImportCollectionArgs) (string, error) {
	parsed, err := parseImportedCollection(args.FilePath, args.Format)
	if err != nil {
		return "", err
	}
	colPath, err := b.CreateCollection(ctx, CreateCollectionArgs{
		ParentDir: args.TargetDir,
		Name:      parsed.Name,
	})
	if err != nil {
		colPath = filepath.Join(args.TargetDir, sanitizeSlug(parsed.Name))
		_ = os.MkdirAll(filepath.Join(colPath, ".apiark", "environments"), 0o755)
	}
	for idx, r := range parsed.Requests {
		dir := colPath
		if r.Folder != "" {
			dir = filepath.Join(colPath, r.Folder)
			_ = os.MkdirAll(dir, 0o755)
		}
		slug := sanitizeSlug(r.File.Name)
		if slug == "" {
			slug = fmt.Sprintf("request-%d", idx+1)
		}
		_ = writeRequestToDisk(filepath.Join(dir, slug+".yaml"), r.File)
	}
	return colPath, nil
}

func (b *MigratedBackend) ImportEnvironment(ctx context.Context, args ImportEnvironmentArgs) (string, error) {
	data, err := os.ReadFile(args.FilePath)
	if err != nil {
		return "", err
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return "", fmt.Errorf("failed to parse environment JSON: %w", err)
	}
	name := strVal(raw["name"])
	if name == "" {
		name = strings.TrimSuffix(filepath.Base(args.FilePath), filepath.Ext(args.FilePath))
	}
	vars := make(map[string]string)
	if vals, ok := raw["values"].([]any); ok {
		for _, v := range vals {
			if vm, ok := v.(map[string]any); ok {
				if k := strVal(vm["key"]); k != "" {
					vars[k] = strVal(vm["value"])
				}
			}
		}
	} else if vm, ok := raw["variables"].(map[string]any); ok {
		for k, v := range vm {
			vars[k] = fmt.Sprint(v)
		}
	}
	if err := b.SaveEnvironment(ctx, SaveEnvironmentArgs{
		CollectionPath: args.CollectionPath,
		Env: EnvironmentData{
			Name:      name,
			Variables: vars,
			Secrets:   make([]string, 0),
		},
	}); err != nil {
		return "", err
	}
	return name, nil
}

func collectAllRequests(colPath string) ([]RequestFile, error) {
	out := make([]RequestFile, 0)
	err := filepath.WalkDir(colPath, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && strings.HasPrefix(d.Name(), ".") && p != colPath {
			return filepath.SkipDir
		}
		if !d.IsDir() && (strings.HasSuffix(d.Name(), ".yaml") || strings.HasSuffix(d.Name(), ".yml")) && d.Name() != "_folder.yaml" {
			if rf, rErr := readRequestFromDisk(p); rErr == nil {
				out = append(out, rf)
			}
		}
		return nil
	})
	return out, err
}

func (b *MigratedBackend) ExportCollection(_ context.Context, args ExportCollectionArgs) (string, error) {
	cfg, err := loadCollectionConfigFile(args.CollectionPath)
	if err != nil {
		return "", err
	}
	reqs, err := collectAllRequests(args.CollectionPath)
	if err != nil {
		return "", err
	}
	switch args.Format {
	case "openapi":
		paths := make(map[string]any)
		for _, r := range reqs {
			u, _ := url.Parse(r.URL)
			p := "/"
			if u != nil && u.Path != "" {
				p = u.Path
			}
			mMap, ok := paths[p].(map[string]any)
			if !ok {
				mMap = make(map[string]any)
				paths[p] = mMap
			}
			mMap[strings.ToLower(r.Method)] = map[string]any{
				"summary":   r.Name,
				"responses": map[string]any{"200": map[string]any{"description": "OK"}},
			}
		}
		spec := map[string]any{
			"openapi": "3.0.3",
			"info":    map[string]any{"title": cfg.Name, "version": "1.0.0"},
			"paths":   paths,
		}
		out, _ := jsonMarshalPretty(spec)
		return string(out), nil
	case "insomnia":
		resources := make([]any, 0, len(reqs)+1)
		wsID := "wrk_" + strings.ReplaceAll(newUUID(), "-", "")[:12]
		resources = append(resources, map[string]any{"_id": wsID, "_type": "workspace", "name": cfg.Name})
		for _, r := range reqs {
			resources = append(resources, map[string]any{
				"_id":      "req_" + strings.ReplaceAll(newUUID(), "-", "")[:12],
				"_type":    "request",
				"parentId": wsID,
				"name":     r.Name,
				"method":   r.Method,
				"url":      r.URL,
			})
		}
		out, _ := jsonMarshalPretty(map[string]any{
			"_type":         "export",
			"__export_format": 4,
			"resources":     resources,
		})
		return string(out), nil
	case "bruno":
		var sb strings.Builder
		for _, r := range reqs {
			fmt.Fprintf(&sb, "meta {\n  name: %s\n  type: http\n}\n%s {\n  url: %s\n}\n\n", r.Name, strings.ToLower(r.Method), r.URL)
		}
		return sb.String(), nil
	case "apiark":
		out, _ := jsonMarshalPretty(map[string]any{"collection": cfg, "requests": reqs})
		return string(out), nil
	default: // postman
		items := make([]any, 0, len(reqs))
		for _, r := range reqs {
			hdrs := make([]map[string]string, 0, len(r.Headers))
			for k, v := range r.Headers {
				hdrs = append(hdrs, map[string]string{"key": k, "value": v})
			}
			reqObj := map[string]any{
				"method": r.Method,
				"header": hdrs,
				"url":    map[string]any{"raw": r.URL},
			}
			if r.Body != nil {
				reqObj["body"] = map[string]any{"mode": "raw", "raw": r.Body.Content}
			}
			items = append(items, map[string]any{"name": r.Name, "request": reqObj})
		}
		doc := map[string]any{
			"info": map[string]any{
				"name":   cfg.Name,
				"schema": "https://schema.getpostman.com/json/collection/v2.1.0/collection.json",
			},
			"item": items,
		}
		out, _ := jsonMarshalPretty(doc)
		return string(out), nil
	}
}

// ── Docs Generator ──

type GenerateDocsArgs struct {
	CollectionPath string  `json:"collectionPath"`
	Format         string  `json:"format"`
	OutputPath     *string `json:"outputPath"`
}

type PreviewDocsArgs struct {
	CollectionPath string `json:"collectionPath"`
}

func renderCollectionDocs(collectionPath, format string) (string, error) {
	cfg, err := loadCollectionConfigFile(collectionPath)
	if err != nil {
		return "", err
	}
	reqs, err := collectAllRequests(collectionPath)
	if err != nil {
		return "", err
	}
	if format == "markdown" {
		var sb strings.Builder
		fmt.Fprintf(&sb, "# %s\n\n", cfg.Name)
		for _, r := range reqs {
			fmt.Fprintf(&sb, "## %s\n\n`%s %s`\n\n", r.Name, r.Method, r.URL)
			if r.Description != nil && *r.Description != "" {
				fmt.Fprintf(&sb, "%s\n\n", *r.Description)
			}
			if len(r.Headers) > 0 {
				sb.WriteString("### Headers\n\n| Key | Value |\n| --- | --- |\n")
				for k, v := range r.Headers {
					fmt.Fprintf(&sb, "| `%s` | `%s` |\n", k, v)
				}
				sb.WriteString("\n")
			}
			if r.Body != nil && r.Body.Content != "" {
				fmt.Fprintf(&sb, "### Body (%s)\n\n```%s\n%s\n```\n\n", r.Body.Type, r.Body.Type, r.Body.Content)
			}
		}
		return sb.String(), nil
	}
	// HTML
	var sb strings.Builder
	fmt.Fprintf(&sb, "<!doctype html><html><head><meta charset='utf-8'><title>%s API Docs</title><style>body{font-family:system-ui,sans-serif;max-width:900px;margin:2rem auto;padding:0 1rem;background:#0f172a;color:#e2e8f0}code,pre{background:#1e293b;padding:.2rem .4rem;border-radius:4px}pre{padding:1rem;overflow:auto}.card{border:1px solid #334155;border-radius:8px;padding:1rem;margin:1rem 0}.badge{font-weight:700;padding:.15rem .5rem;border-radius:4px;background:#4f46e5;color:#fff;margin-right:.5rem}</style></head><body><h1>%s</h1>",
		html.EscapeString(cfg.Name), html.EscapeString(cfg.Name))
	for _, r := range reqs {
		fmt.Fprintf(&sb, "<div class='card'><h2><span class='badge'>%s</span>%s</h2><p><code>%s</code></p>",
			html.EscapeString(r.Method), html.EscapeString(r.Name), html.EscapeString(r.URL))
		if r.Description != nil && *r.Description != "" {
			fmt.Fprintf(&sb, "<p>%s</p>", html.EscapeString(*r.Description))
		}
		if r.Body != nil && r.Body.Content != "" {
			fmt.Fprintf(&sb, "<pre>%s</pre>", html.EscapeString(r.Body.Content))
		}
		sb.WriteString("</div>")
	}
	sb.WriteString("</body></html>")
	return sb.String(), nil
}

func (b *MigratedBackend) GenerateDocs(_ context.Context, args GenerateDocsArgs) (string, error) {
	content, err := renderCollectionDocs(args.CollectionPath, args.Format)
	if err != nil {
		return "", err
	}
	if args.OutputPath != nil && *args.OutputPath != "" {
		if err := atomicWriteFile(*args.OutputPath, []byte(content), 0o644); err != nil {
			return "", err
		}
		return *args.OutputPath, nil
	}
	return content, nil
}

func (b *MigratedBackend) PreviewDocs(_ context.Context, args PreviewDocsArgs) (string, error) {
	return renderCollectionDocs(args.CollectionPath, "html")
}

// ── Collection Runner ──

type RunCollectionCommandArgs struct {
	Config RunConfig `json:"config"`
}

func loadRunnerDataFile(path string) ([]map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(strings.ToLower(path), ".json") {
		var rows []map[string]any
		if err := json.Unmarshal(data, &rows); err != nil {
			return nil, err
		}
		out := make([]map[string]string, len(rows))
		for i, r := range rows {
			m := make(map[string]string, len(r))
			for k, v := range r {
				m[k] = fmt.Sprint(v)
			}
			out[i] = m
		}
		return out, nil
	}
	r := csv.NewReader(strings.NewReader(string(data)))
	records, err := r.ReadAll()
	if err != nil || len(records) < 2 {
		return nil, err
	}
	headers := records[0]
	out := make([]map[string]string, 0, len(records)-1)
	for _, row := range records[1:] {
		m := make(map[string]string, len(headers))
		for i, h := range headers {
			if i < len(row) {
				m[h] = row[i]
			}
		}
		out = append(out, m)
	}
	return out, nil
}

func (b *MigratedBackend) RunCollectionCommand(ctx context.Context, args RunCollectionCommandArgs) (RunSummary, error) {
	cfg := args.Config
	scanDir := cfg.CollectionPath
	if cfg.FolderPath != nil && *cfg.FolderPath != "" {
		scanDir = *cfg.FolderPath
	}
	reqs, err := collectAllRequests(scanDir)
	if err != nil {
		return RunSummary{}, err
	}
	baseVars := make(map[string]string)
	if cfg.EnvironmentName != nil && *cfg.EnvironmentName != "" {
		baseVars, _ = b.GetResolvedVariables(ctx, GetResolvedVariablesArgs{
			CollectionPath:  cfg.CollectionPath,
			EnvironmentName: *cfg.EnvironmentName,
		})
	}
	var dataRows []map[string]string
	if cfg.DataFile != nil && *cfg.DataFile != "" {
		dataRows, _ = loadRunnerDataFile(*cfg.DataFile)
	}
	iters := cfg.Iterations
	if iters == 0 {
		iters = 1
	}
	if len(dataRows) > int(iters) {
		iters = uint32(len(dataRows))
	}

	runID := newUUID()
	start := time.Now()
	summary := RunSummary{
		Iterations: make([]IterationResult, 0, iters),
	}

	for iter := uint32(1); iter <= iters; iter++ {
		vars := make(map[string]string, len(baseVars))
		for k, v := range baseVars {
			vars[k] = v
		}
		if int(iter-1) < len(dataRows) {
			for k, v := range dataRows[iter-1] {
				vars[k] = v
			}
		}
		iterRes := IterationResult{
			Iteration: iter,
			Results:   make([]RequestRunResult, 0, len(reqs)),
		}
		stopped := false
		for idx, rf := range reqs {
			hdrs := make([]KeyValuePair, 0, len(rf.Headers))
			for k, v := range rf.Headers {
				hdrs = append(hdrs, KeyValuePair{ID: newUUID(), Key: k, Value: v, Enabled: true})
			}
			params := make([]KeyValuePair, 0, len(rf.Params))
			for k, v := range rf.Params {
				params = append(params, KeyValuePair{ID: newUUID(), Key: k, Value: v, Enabled: true})
			}
			var body *RequestBody
			if rf.Body != nil {
				body = &RequestBody{Type: rf.Body.Type, Content: rf.Body.Content}
			}
			var assertYaml *string
			if rf.Assert != nil {
				if yb, mErr := yaml.Marshal(rf.Assert); mErr == nil {
					s := string(yb)
					assertYaml = &s
				}
			}
			colPath := cfg.CollectionPath
			reqName := rf.Name
			sr, rErr := b.SendRequestWithScripts(ctx, SendRequestWithScriptsArgs{
				Params: SendRequestParams{
					Method:  rf.Method,
					URL:     rf.URL,
					Headers: hdrs,
					Params:  params,
					Body:    body,
					Auth:    rf.Auth,
					Cookies: rf.Cookies,
				},
				Variables:          vars,
				CollectionPath:     &colPath,
				RequestName:        &reqName,
				PreRequestScript:   rf.PreRequestScript,
				PostResponseScript: rf.PostResponseScript,
				TestScript:         rf.Tests,
				AssertionsYaml:     assertYaml,
			})
			rr := RequestRunResult{
				Name:   rf.Name,
				Method: rf.Method,
				URL:    interpolateString(rf.URL, vars),
			}
			if rErr != nil {
				errStr := rErr.Error()
				rr.Passed = false
				rr.Error = &errStr
			} else {
				st := sr.Status
				tm := sr.TimeMs
				rr.Status = &st
				rr.TimeMs = &tm
				rr.TestCount = len(sr.TestResults)
				for _, tr := range sr.TestResults {
					if tr.Passed {
						rr.TestPassed++
					}
				}
				rr.AssertionCount = len(sr.AssertionResults)
				for _, ar := range sr.AssertionResults {
					if ar.Passed {
						rr.AssertionPassed++
					}
				}
				rr.Passed = rr.TestPassed == rr.TestCount && rr.AssertionPassed == rr.AssertionCount && sr.Status < 500
				for k, v := range sr.EnvMutations {
					if v == nil {
						delete(vars, k)
					} else {
						vars[k] = *v
					}
				}
			}
			summary.TotalRequests++
			if rr.Passed {
				summary.TotalPassed++
			} else {
				summary.TotalFailed++
			}
			iterRes.Results = append(iterRes.Results, rr)
			b.emit("runner:progress", RunProgress{
				RunID:         runID,
				Iteration:     iter,
				RequestIndex:  idx,
				TotalRequests: len(reqs),
				Result:        rr,
			})
			if !rr.Passed && cfg.StopOnError {
				stopped = true
				break
			}
			if cfg.DelayMs > 0 && idx+1 < len(reqs) {
				time.Sleep(time.Duration(cfg.DelayMs) * time.Millisecond)
			}
		}
		summary.Iterations = append(summary.Iterations, iterRes)
		if stopped {
			break
		}
	}
	summary.TotalTimeMs = uint64(time.Since(start).Milliseconds())
	b.emit("runner:complete", summary)
	return summary, nil
}

// ── Mock Server ──

type StartMockServerArgs struct {
	Config MockServerConfig `json:"config"`
}

type StopMockServerArgs struct {
	ServerID string `json:"serverId"`
}

func (b *MigratedBackend) StartMockServer(_ context.Context, args StartMockServerArgs) (MockServerStatus, error) {
	cfg, err := loadCollectionConfigFile(args.Config.CollectionPath)
	if err != nil {
		return MockServerStatus{}, err
	}
	reqs, err := collectAllRequests(args.Config.CollectionPath)
	if err != nil {
		return MockServerStatus{}, err
	}
	endpoints := make([]MockEndpoint, 0, len(reqs))
	for _, r := range reqs {
		p := "/"
		if u, uErr := url.Parse(r.URL); uErr == nil && u.Path != "" {
			p = u.Path
		}
		body := fmt.Sprintf(`{"mock":true,"request":%q}`, r.Name)
		ct := "application/json"
		if r.Body != nil && strings.TrimSpace(r.Body.Content) != "" {
			body = r.Body.Content
		}
		endpoints = append(endpoints, MockEndpoint{
			Method:      strings.ToUpper(r.Method),
			Path:        p,
			Status:      200,
			Body:        body,
			ContentType: ct,
		})
	}

	serverID := newUUID()
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", args.Config.Port))
	if err != nil {
		return MockServerStatus{}, fmt.Errorf("failed to bind mock server port %d: %w", args.Config.Port, err)
	}
	actualPort := uint16(ln.Addr().(*net.TCPAddr).Port)
	latency := time.Duration(args.Config.LatencyMs) * time.Millisecond
	errRate := args.Config.ErrorRate

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t0 := time.Now()
		if latency > 0 {
			time.Sleep(latency)
		}
		status := uint16(404)
		body := `{"error":"No matching mock endpoint"}`
		ct := "application/json"
		if errRate > 0 && rand.Float64() < errRate {
			status = 500
			body = `{"error":"Simulated mock error"}`
		} else {
			for _, ep := range endpoints {
				if ep.Method == r.Method && ep.Path == r.URL.Path {
					status = ep.Status
					body = ep.Body
					ct = ep.ContentType
					break
				}
			}
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(int(status))
		_, _ = w.Write([]byte(body))
		b.emit("mock:request:"+serverID, MockRequestLog{
			Method:    r.Method,
			Path:      r.URL.Path,
			Status:    status,
			TimeMs:    uint64(time.Since(t0).Milliseconds()),
			Timestamp: utcNowRFC3339(),
		})
	})

	srv := &http.Server{Handler: mux}
	status := MockServerStatus{
		ID:             serverID,
		CollectionName: cfg.Name,
		Port:           actualPort,
		Endpoints:      endpoints,
		Running:        true,
	}
	b.mockMu.Lock()
	b.mockServers[serverID] = &mockServerHandle{status: status, server: srv, listener: ln}
	b.mockMu.Unlock()

	go func() { _ = srv.Serve(ln) }()
	return status, nil
}

func (b *MigratedBackend) StopMockServer(_ context.Context, args StopMockServerArgs) error {
	b.mockMu.Lock()
	h, ok := b.mockServers[args.ServerID]
	if ok {
		delete(b.mockServers, args.ServerID)
	}
	b.mockMu.Unlock()
	if ok && h.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = h.server.Shutdown(ctx)
	}
	return nil
}

func (b *MigratedBackend) ListMockServers(_ context.Context) ([]MockServerStatus, error) {
	b.mockMu.Lock()
	defer b.mockMu.Unlock()
	out := make([]MockServerStatus, 0, len(b.mockServers))
	for _, h := range b.mockServers {
		out = append(out, h.status)
	}
	return out, nil
}

// ── Monitors / Scheduler ──

type CreateMonitorArgs struct {
	Config MonitorConfig `json:"config"`
}

type DeleteMonitorArgs struct {
	MonitorID string `json:"monitorId"`
}

type ToggleMonitorArgs struct {
	MonitorID string `json:"monitorId"`
}

type GetMonitorResultsArgs struct {
	MonitorID string `json:"monitorId"`
}

func parseCronInterval(expr string) time.Duration {
	fields := strings.Fields(expr)
	if len(fields) > 0 && strings.HasPrefix(fields[0], "*/") {
		if n, err := strconv.Atoi(strings.TrimPrefix(fields[0], "*/")); err == nil && n > 0 {
			return time.Duration(n) * time.Minute
		}
	}
	return 5 * time.Minute
}

func (b *MigratedBackend) startMonitorLoop(h *monitorHandle) {
	stopCh := make(chan struct{})
	h.stopCh = stopCh
	interval := parseCronInterval(h.config.CronExpression)
	id := h.status.ID
	cfg := h.config

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				summary, err := b.RunCollectionCommand(context.Background(), RunCollectionCommandArgs{
					Config: RunConfig{
						CollectionPath:  cfg.CollectionPath,
						FolderPath:      cfg.FolderPath,
						EnvironmentName: cfg.EnvironmentName,
						Iterations:      1,
					},
				})
				statusStr := "pass"
				var errPtr *string
				if err != nil {
					statusStr = "fail"
					s := err.Error()
					errPtr = &s
				} else if summary.TotalFailed > 0 {
					statusStr = "fail"
				}
				now := utcNowRFC3339()
				b.monitorMu.Lock()
				b.nextMonResID++
				res := MonitorResult{
					ID:            b.nextMonResID,
					MonitorID:     id,
					Timestamp:     now,
					TotalRequests: summary.TotalRequests,
					TotalPassed:   summary.TotalPassed,
					TotalFailed:   summary.TotalFailed,
					TotalTimeMs:   summary.TotalTimeMs,
					Status:        statusStr,
					Error:         errPtr,
				}
				b.monitorRes[id] = append([]MonitorResult{res}, b.monitorRes[id]...)
				if cur, ok := b.monitors[id]; ok {
					cur.status.RunCount++
					cur.status.LastRun = &now
					cur.status.LastStatus = &statusStr
				}
				b.monitorMu.Unlock()

				b.emit("monitor:result:"+id, res)
				if statusStr == "fail" && cfg.NotifyOnFailure {
					b.emit("monitor:failure", map[string]any{
						"monitorId": id,
						"name":      cfg.Name,
						"failed":    summary.TotalFailed,
					})
				}
			}
		}
	}()
}

func (b *MigratedBackend) CreateMonitor(_ context.Context, args CreateMonitorArgs) (MonitorStatus, error) {
	id := newUUID()
	st := MonitorStatus{
		ID:             id,
		Name:           args.Config.Name,
		CollectionPath: args.Config.CollectionPath,
		CronExpression: args.Config.CronExpression,
		Enabled:        true,
	}
	h := &monitorHandle{config: args.Config, status: st}
	b.monitorMu.Lock()
	b.monitors[id] = h
	b.monitorRes[id] = make([]MonitorResult, 0)
	b.monitorMu.Unlock()
	b.startMonitorLoop(h)
	return st, nil
}

func (b *MigratedBackend) DeleteMonitor(_ context.Context, args DeleteMonitorArgs) error {
	b.monitorMu.Lock()
	h, ok := b.monitors[args.MonitorID]
	if ok {
		if h.stopCh != nil {
			close(h.stopCh)
			h.stopCh = nil
		}
		delete(b.monitors, args.MonitorID)
		delete(b.monitorRes, args.MonitorID)
	}
	b.monitorMu.Unlock()
	return nil
}

func (b *MigratedBackend) ToggleMonitor(_ context.Context, args ToggleMonitorArgs) (MonitorStatus, error) {
	b.monitorMu.Lock()
	h, ok := b.monitors[args.MonitorID]
	if !ok {
		b.monitorMu.Unlock()
		return MonitorStatus{}, fmt.Errorf("monitor not found: %s", args.MonitorID)
	}
	if h.status.Enabled {
		h.status.Enabled = false
		if h.stopCh != nil {
			close(h.stopCh)
			h.stopCh = nil
		}
	} else {
		h.status.Enabled = true
		b.startMonitorLoop(h)
	}
	st := h.status
	b.monitorMu.Unlock()
	return st, nil
}

func (b *MigratedBackend) ListMonitors(_ context.Context) ([]MonitorStatus, error) {
	b.monitorMu.Lock()
	defer b.monitorMu.Unlock()
	out := make([]MonitorStatus, 0, len(b.monitors))
	for _, h := range b.monitors {
		out = append(out, h.status)
	}
	return out, nil
}

func (b *MigratedBackend) GetMonitorResults(_ context.Context, args GetMonitorResultsArgs) ([]MonitorResult, error) {
	b.monitorMu.Lock()
	defer b.monitorMu.Unlock()
	list := b.monitorRes[args.MonitorID]
	out := make([]MonitorResult, len(list))
	copy(out, list)
	return out, nil
}

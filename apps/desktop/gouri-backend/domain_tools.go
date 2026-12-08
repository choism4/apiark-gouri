package main

import (
	"bytes"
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
	"strings"
	"time"

	"github.com/robfig/cron/v3"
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
		Name:         strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath)),
		Requests:     make([]importedReq, 0),
		Environments: make([]EnvironmentData, 0),
		Warnings:     make([]ImportWarning, 0),
	}
	if format == "bruno" {
		if bData, bErr := os.ReadFile(filepath.Join(filePath, "bruno.json")); bErr == nil {
			var bm map[string]any
			if json.Unmarshal(bData, &bm) == nil && strVal(bm["name"]) != "" {
				col.Name = strVal(bm["name"])
			}
		} else if cData, cErr := os.ReadFile(filepath.Join(filePath, "collection.bru")); cErr == nil {
			blocks := parseBruBlocks(string(cData))
			if meta := blocks["meta"]; meta != "" {
				if n := extractBruField(meta, "name"); n != "" {
					col.Name = n
				}
			}
		}
		seenFolders := make(map[string]bool)
		_ = filepath.WalkDir(filePath, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			base := d.Name()
			if d.IsDir() {
				if base == "environments" || base == ".git" || base == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(base, ".bru") || base == "collection.bru" {
				return nil
			}
			raw, rErr := os.ReadFile(p)
			if rErr != nil {
				return nil
			}
			rf := parseBruFile(string(raw), strings.TrimSuffix(base, ".bru"))
			rel, _ := filepath.Rel(filePath, filepath.Dir(p))
			if rel == "." {
				rel = ""
			} else if !seenFolders[rel] {
				seenFolders[rel] = true
				col.Folders++
			}
			col.Requests = append(col.Requests, importedReq{Folder: rel, File: rf})
			return nil
		})
		if envEntries, eErr := os.ReadDir(filepath.Join(filePath, "environments")); eErr == nil {
			for _, ee := range envEntries {
				if ee.IsDir() || !strings.HasSuffix(ee.Name(), ".bru") {
					continue
				}
				if raw, rErr := os.ReadFile(filepath.Join(filePath, "environments", ee.Name())); rErr == nil {
					if env := parseBruEnvironment(string(raw), strings.TrimSuffix(ee.Name(), ".bru")); env != nil {
						col.Environments = append(col.Environments, *env)
					}
				}
			}
		}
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
		if vars, ok := root["variable"].([]any); ok {
			envVars := make(map[string]string)
			for _, v := range vars {
				if vm, ok := v.(map[string]any); ok {
					if k := strVal(vm["key"]); k != "" {
						envVars[k] = fmt.Sprint(vm["value"])
					}
				}
			}
			if len(envVars) > 0 {
				col.Environments = append(col.Environments, EnvironmentData{
					Name:      "Collection Variables",
					Variables: envVars,
					Secrets:   make([]string, 0),
				})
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
				if name == "" {
					name = "Untitled"
				}
				if sub, ok := m["item"].([]any); ok {
					col.Folders++
					subFolder := sanitizeSlug(name)
					if folder != "" {
						subFolder = filepath.Join(folder, subFolder)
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
				rawURL, reqParams := parsePostmanURL(reqMap["url"])
				headers := make(map[string]string)
				if hdrs, ok := reqMap["header"].([]any); ok {
					for _, h := range hdrs {
						if hm, ok := h.(map[string]any); ok {
							if dis, _ := hm["disabled"].(bool); dis {
								continue
							}
							if k := strVal(hm["key"]); k != "" {
								headers[k] = strVal(hm["value"])
							}
						}
					}
				}
				body := parsePostmanBody(reqMap["body"])
				auth := parsePostmanAuth(reqMap["auth"])
				var preScript, testScript *string
				if evs, ok := m["event"].([]any); ok {
					for _, ev := range evs {
						em, ok := ev.(map[string]any)
						if !ok {
							continue
						}
						listen := strVal(em["listen"])
						sc, _ := em["script"].(map[string]any)
						if sc == nil {
							continue
						}
						var src string
						switch ex := sc["exec"].(type) {
						case []any:
							lines := make([]string, 0, len(ex))
							for _, l := range ex {
								if s, ok := l.(string); ok {
									lines = append(lines, s)
								}
							}
							src = strings.Join(lines, "\n")
						case string:
							src = ex
						}
						if strings.TrimSpace(src) == "" {
							continue
						}
						if strings.Contains(src, "pm.") {
							col.Warnings = append(col.Warnings, ImportWarning{
								ItemName: name,
								Message:  "Script uses Postman pm.* API. Replace with ark.* equivalents.",
							})
						}
						switch listen {
						case "prerequest":
							s := src
							preScript = &s
						case "test":
							s := src
							testScript = &s
						}
					}
				}
				var descPtr *string
				if desc := strVal(reqMap["description"]); desc != "" {
					descPtr = &desc
				}
				col.Requests = append(col.Requests, importedReq{
					Folder: folder,
					File: RequestFile{
						Name:             name,
						Method:           method,
						URL:              rawURL,
						Description:      descPtr,
						Headers:          headers,
						Params:           reqParams,
						Body:             body,
						Auth:             auth,
						PreRequestScript: preScript,
						Tests:            testScript,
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
		baseURL := "{{baseUrl}}"
		if servers, ok := root["servers"].([]any); ok && len(servers) > 0 {
			if sm, ok := servers[0].(map[string]any); ok && strVal(sm["url"]) != "" {
				baseURL = strings.TrimRight(strVal(sm["url"]), "/")
				col.Environments = append(col.Environments, EnvironmentData{
					Name:      "Default",
					Variables: map[string]string{"baseUrl": baseURL},
					Secrets:   make([]string, 0),
				})
			}
		}
		secSchemes := extractOpenAPISecuritySchemes(root)
		tagFolders := make(map[string]bool)
		if paths, ok := root["paths"].(map[string]any); ok {
			pathKeys := make([]string, 0, len(paths))
			for pk := range paths {
				pathKeys = append(pathKeys, pk)
			}
			sort.Strings(pathKeys)
			for _, pKey := range pathKeys {
				pm, ok := paths[pKey].(map[string]any)
				if !ok {
					continue
				}
				pathParams, _ := pm["parameters"].([]any)
				for method, opVal := range pm {
					lm := strings.ToUpper(method)
					if lm != "GET" && lm != "POST" && lm != "PUT" && lm != "PATCH" && lm != "DELETE" && lm != "HEAD" && lm != "OPTIONS" {
						continue
					}
					op, _ := opVal.(map[string]any)
					if op == nil {
						continue
					}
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

					headers := make(map[string]string)
					qParams := make(map[string]string)
					var allParams []any
					allParams = append(allParams, pathParams...)
					if opParams, ok := op["parameters"].([]any); ok {
						allParams = append(allParams, opParams...)
					}
					for _, rawP := range allParams {
						pmap, _ := rawP.(map[string]any)
						if ref := strVal(pmap["$ref"]); ref != "" {
							if res := resolveOpenAPIRef(ref, root); res != nil {
								pmap = res
							}
						}
						pName := strVal(pmap["name"])
						pIn := strVal(pmap["in"])
						if pName == "" {
							continue
						}
						exVal := extractOpenAPIParamValue(pmap)
						switch pIn {
						case "header":
							headers[pName] = exVal
						case "query":
							qParams[pName] = exVal
						}
					}

					var paramsMap map[string]string
					if len(qParams) > 0 {
						paramsMap = qParams
					}
					body := parseOpenAPIRequestBody(op["requestBody"], root)
					auth := parseOpenAPIOpAuth(op["security"], root["security"], secSchemes)
					folder := ""
					if tags, ok := op["tags"].([]any); ok && len(tags) > 0 {
						if tagStr := strVal(tags[0]); tagStr != "" {
							folder = sanitizeSlug(tagStr)
							if !tagFolders[folder] {
								tagFolders[folder] = true
								col.Folders++
							}
						}
					}
					col.Requests = append(col.Requests, importedReq{
						Folder: folder,
						File: RequestFile{
							Name:        name,
							Method:      lm,
							URL:         strings.TrimRight(baseURL, "/") + pKey,
							Description: descPtr,
							Headers:     headers,
							Params:      paramsMap,
							Body:        body,
							Auth:        auth,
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

func parsePostmanURL(urlVal any) (string, map[string]string) {
	switch u := urlVal.(type) {
	case string:
		return u, nil
	case map[string]any:
		params := make(map[string]string)
		if vars, ok := u["variable"].([]any); ok {
			for _, v := range vars {
				if vm, ok := v.(map[string]any); ok {
					if k := strVal(vm["key"]); k != "" {
						params[k] = strVal(vm["value"])
					}
				}
			}
		}
		if queries, ok := u["query"].([]any); ok {
			for _, q := range queries {
				if qm, ok := q.(map[string]any); ok {
					if dis, _ := qm["disabled"].(bool); dis {
						continue
					}
					if k := strVal(qm["key"]); k != "" {
						params[k] = strVal(qm["value"])
					}
				}
			}
		}
		raw := strVal(u["raw"])
		if raw == "" {
			proto := strVal(u["protocol"])
			if proto == "" {
				proto = "https"
			}
			var hostParts []string
			if hs, ok := u["host"].([]any); ok {
				for _, h := range hs {
					if s, ok := h.(string); ok {
						hostParts = append(hostParts, s)
					}
				}
			}
			var pathParts []string
			if ps, ok := u["path"].([]any); ok {
				for _, p := range ps {
					if s, ok := p.(string); ok {
						pathParts = append(pathParts, s)
					}
				}
			}
			raw = fmt.Sprintf("%s://%s/%s", proto, strings.Join(hostParts, "."), strings.Join(pathParts, "/"))
		}
		if len(params) == 0 {
			params = nil
		}
		return raw, params
	}
	return "", nil
}

func parsePostmanBody(bodyVal any) *RequestBodyFile {
	bm, ok := bodyVal.(map[string]any)
	if !ok {
		return nil
	}
	mode := strVal(bm["mode"])
	switch mode {
	case "raw":
		lang := "json"
		if opts, ok := bm["options"].(map[string]any); ok {
			if rawOpts, ok := opts["raw"].(map[string]any); ok {
				if l := strVal(rawOpts["language"]); l != "" {
					lang = l
				}
			}
		}
		bType := "raw"
		switch lang {
		case "json":
			bType = "json"
		case "xml":
			bType = "xml"
		}
		return &RequestBodyFile{Type: bType, Content: strVal(bm["raw"])}
	case "urlencoded":
		var parts []string
		if arr, ok := bm["urlencoded"].([]any); ok {
			for _, p := range arr {
				if pm, ok := p.(map[string]any); ok {
					if k := strVal(pm["key"]); k != "" {
						parts = append(parts, k+"="+strVal(pm["value"]))
					}
				}
			}
		}
		return &RequestBodyFile{Type: "urlencoded", Content: strings.Join(parts, "&")}
	case "formdata":
		var items []map[string]string
		if arr, ok := bm["formdata"].([]any); ok {
			for _, p := range arr {
				if pm, ok := p.(map[string]any); ok {
					k := strVal(pm["key"])
					if k == "" {
						continue
					}
					v := strVal(pm["value"])
					if strVal(pm["type"]) == "file" {
						if src := strVal(pm["src"]); src != "" {
							v = src
						}
					}
					items = append(items, map[string]string{"key": k, "value": v})
				}
			}
		}
		b, _ := json.MarshalIndent(items, "", "  ")
		return &RequestBodyFile{Type: "form-data", Content: string(b)}
	case "graphql":
		if gql, ok := bm["graphql"].(map[string]any); ok {
			payload := map[string]any{
				"query": strVal(gql["query"]),
			}
			if vars := strVal(gql["variables"]); vars != "" {
				var parsed any
				if json.Unmarshal([]byte(vars), &parsed) == nil {
					payload["variables"] = parsed
				} else {
					payload["variables"] = vars
				}
			}
			b, _ := json.MarshalIndent(payload, "", "  ")
			return &RequestBodyFile{Type: "json", Content: string(b)}
		}
	case "file":
		if fMap, ok := bm["file"].(map[string]any); ok {
			return &RequestBodyFile{Type: "binary", Content: strVal(fMap["src"])}
		}
	}
	return nil
}

func parsePostmanAuth(authVal any) AuthConfig {
	am, ok := authVal.(map[string]any)
	if !ok {
		return nil
	}
	aType := strVal(am["type"])
	getField := func(listKey, field string) string {
		if arr, ok := am[listKey].([]any); ok {
			for _, it := range arr {
				if im, ok := it.(map[string]any); ok && strVal(im["key"]) == field {
					return strVal(im["value"])
				}
			}
		}
		return ""
	}
	switch aType {
	case "bearer":
		return AuthConfig{"type": "bearer", "token": getField("bearer", "token")}
	case "basic":
		return AuthConfig{"type": "basic", "username": getField("basic", "username"), "password": getField("basic", "password")}
	case "apikey":
		addTo := "header"
		if strings.EqualFold(getField("apikey", "in"), "query") {
			addTo = "query"
		}
		return AuthConfig{"type": "api-key", "key": getField("apikey", "key"), "value": getField("apikey", "value"), "addTo": addTo}
	case "noauth":
		return AuthConfig{"type": "none"}
	}
	return nil
}

func resolveOpenAPIRef(ref string, root map[string]any) map[string]any {
	if !strings.HasPrefix(ref, "#/") {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
	var cur any = root
	for _, part := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[part]
	}
	res, _ := cur.(map[string]any)
	return res
}

func extractOpenAPIParamValue(pmap map[string]any) string {
	if pmap == nil {
		return ""
	}
	if v, ok := pmap["example"]; ok && v != nil {
		return fmt.Sprint(v)
	}
	if sc, ok := pmap["schema"].(map[string]any); ok {
		if v, ok := sc["example"]; ok && v != nil {
			return fmt.Sprint(v)
		}
		if v, ok := sc["default"]; ok && v != nil {
			return fmt.Sprint(v)
		}
	}
	return ""
}

func parseOpenAPIRequestBody(rbVal any, root map[string]any) *RequestBodyFile {
	rb, ok := rbVal.(map[string]any)
	if !ok {
		return nil
	}
	if ref := strVal(rb["$ref"]); ref != "" {
		if resolved := resolveOpenAPIRef(ref, root); resolved != nil {
			rb = resolved
		}
	}
	content, ok := rb["content"].(map[string]any)
	if !ok {
		return nil
	}
	if mt, ok := content["application/json"].(map[string]any); ok {
		ex := extractOpenAPIExample(mt, root)
		if ex == "" {
			if sc, ok := mt["schema"].(map[string]any); ok {
				val := openAPISchemaExample(sc, root, 0)
				if b, err := json.MarshalIndent(val, "", "  "); err == nil {
					ex = string(b)
				}
			}
		}
		if ex != "" {
			return &RequestBodyFile{Type: "json", Content: ex}
		}
	}
	if mt, ok := content["application/xml"].(map[string]any); ok {
		if ex := extractOpenAPIExample(mt, root); ex != "" {
			return &RequestBodyFile{Type: "xml", Content: ex}
		}
	}
	if mt, ok := content["application/x-www-form-urlencoded"].(map[string]any); ok {
		if ex := extractOpenAPIExample(mt, root); ex != "" {
			return &RequestBodyFile{Type: "urlencoded", Content: ex}
		}
	}
	return nil
}

func extractOpenAPIExample(mt, root map[string]any) string {
	if ex, ok := mt["example"]; ok && ex != nil {
		if s, ok := ex.(string); ok {
			return s
		}
		if b, err := json.MarshalIndent(ex, "", "  "); err == nil {
			return string(b)
		}
	}
	if exs, ok := mt["examples"].(map[string]any); ok {
		for _, v := range exs {
			if em, ok := v.(map[string]any); ok {
				if ref := strVal(em["$ref"]); ref != "" {
					if res := resolveOpenAPIRef(ref, root); res != nil {
						em = res
					}
				}
				if val, ok := em["value"]; ok && val != nil {
					if s, ok := val.(string); ok {
						return s
					}
					if b, err := json.MarshalIndent(val, "", "  "); err == nil {
						return string(b)
					}
				}
			}
		}
	}
	return ""
}

func openAPISchemaExample(schema, root map[string]any, depth int) any {
	if depth > 5 || schema == nil {
		return nil
	}
	if ref := strVal(schema["$ref"]); ref != "" {
		if resolved := resolveOpenAPIRef(ref, root); resolved != nil {
			return openAPISchemaExample(resolved, root, depth+1)
		}
		return nil
	}
	if ex, ok := schema["example"]; ok {
		return ex
	}
	if def, ok := schema["default"]; ok {
		return def
	}
	switch strVal(schema["type"]) {
	case "object":
		obj := make(map[string]any)
		if props, ok := schema["properties"].(map[string]any); ok {
			for k, ps := range props {
				if psm, ok := ps.(map[string]any); ok {
					obj[k] = openAPISchemaExample(psm, root, depth+1)
				}
			}
		}
		return obj
	case "array":
		if items, ok := schema["items"].(map[string]any); ok {
			return []any{openAPISchemaExample(items, root, depth+1)}
		}
		return []any{}
	case "string":
		switch strVal(schema["format"]) {
		case "email":
			return "user@example.com"
		case "date-time":
			return "2024-01-01T00:00:00Z"
		case "date":
			return "2024-01-01"
		case "uri", "url":
			return "https://example.com"
		case "uuid":
			return "550e8400-e29b-41d4-a716-446655440000"
		}
		return "string"
	case "integer":
		return 0
	case "number":
		return 0.0
	case "boolean":
		return false
	}
	return nil
}

func extractOpenAPISecuritySchemes(root map[string]any) map[string]AuthConfig {
	out := make(map[string]AuthConfig)
	comp, ok := root["components"].(map[string]any)
	if !ok {
		return out
	}
	schemes, ok := comp["securitySchemes"].(map[string]any)
	if !ok {
		return out
	}
	for name, raw := range schemes {
		sm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch strings.ToLower(strVal(sm["type"])) {
		case "http":
			switch strings.ToLower(strVal(sm["scheme"])) {
			case "bearer":
				out[name] = AuthConfig{"type": "bearer", "token": "{{bearerToken}}"}
			case "basic":
				out[name] = AuthConfig{"type": "basic", "username": "{{username}}", "password": "{{password}}"}
			}
		case "apikey":
			addTo := "header"
			if strings.EqualFold(strVal(sm["in"]), "query") {
				addTo = "query"
			}
			out[name] = AuthConfig{"type": "api-key", "key": strVal(sm["name"]), "value": "{{apiKey}}", "addTo": addTo}
		}
	}
	return out
}

func parseOpenAPIOpAuth(opSec, rootSec any, schemes map[string]AuthConfig) AuthConfig {
	secVal := opSec
	if secVal == nil {
		secVal = rootSec
	}
	arr, ok := secVal.([]any)
	if !ok || len(arr) == 0 {
		return nil
	}
	for _, entry := range arr {
		if em, ok := entry.(map[string]any); ok {
			for k := range em {
				if auth, exists := schemes[k]; exists {
					return auth
				}
			}
		}
	}
	return nil
}

func parseBruBlocks(content string) map[string]string {
	blocks := make(map[string]string)
	var curName string
	var curBuf strings.Builder
	depth := 0
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if curName != "" {
			if trimmed == "}" && depth == 1 {
				blocks[curName] = strings.TrimSpace(curBuf.String())
				curName = ""
				curBuf.Reset()
				depth = 0
				continue
			}
			for _, ch := range trimmed {
				switch ch {
				case '{':
					depth++
				case '}':
					depth--
				}
			}
			curBuf.WriteString(line)
			curBuf.WriteByte('\n')
		} else if strings.HasSuffix(trimmed, "{") {
			name := strings.TrimSpace(strings.TrimSuffix(trimmed, "{"))
			if name != "" {
				curName = name
				curBuf.Reset()
				depth = 1
			}
		}
	}
	return blocks
}

func extractBruField(blockContent, field string) string {
	for _, line := range strings.Split(blockContent, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, field) {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, field))
			if strings.HasPrefix(rest, ":") {
				return strings.TrimSpace(strings.TrimPrefix(rest, ":"))
			}
		}
	}
	return ""
}

func parseBruEnvironment(content, fallbackName string) *EnvironmentData {
	blocks := parseBruBlocks(content)
	name := extractBruField(blocks["meta"], "name")
	if name == "" {
		name = fallbackName
	}
	vars := make(map[string]string)
	for _, line := range strings.Split(blocks["vars"], "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "~") {
			continue
		}
		if k, v, ok := strings.Cut(trimmed, ":"); ok {
			vars[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if len(vars) == 0 {
		return nil
	}
	return &EnvironmentData{Name: name, Variables: vars, Secrets: make([]string, 0)}
}

func parseBruFile(content, fallbackName string) RequestFile {
	blocks := parseBruBlocks(content)
	rf := RequestFile{
		Name:    fallbackName,
		Method:  "GET",
		Headers: make(map[string]string),
	}
	if n := extractBruField(blocks["meta"], "name"); n != "" {
		rf.Name = n
	}
	for _, m := range []string{"get", "post", "put", "patch", "delete", "head", "options"} {
		if blk, ok := blocks[m]; ok {
			rf.Method = strings.ToUpper(m)
			if u := extractBruField(blk, "url"); u != "" {
				rf.URL = u
			} else {
				for _, line := range strings.Split(blk, "\n") {
					t := strings.TrimSpace(line)
					if t != "" && !strings.Contains(t, ":") {
						rf.URL = t
						break
					}
				}
			}
			break
		}
	}
	if hdrBlk, ok := blocks["headers"]; ok {
		for _, line := range strings.Split(hdrBlk, "\n") {
			t := strings.TrimSpace(line)
			if t == "" || strings.HasPrefix(t, "~") {
				continue
			}
			if k, v, ok := strings.Cut(t, ":"); ok {
				rf.Headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
	}
	for _, pKey := range []string{"params:query", "query"} {
		if qBlk, ok := blocks[pKey]; ok {
			qMap := make(map[string]string)
			for _, line := range strings.Split(qBlk, "\n") {
				t := strings.TrimSpace(line)
				if t == "" || strings.HasPrefix(t, "~") {
					continue
				}
				if k, v, ok := strings.Cut(t, ":"); ok {
					qMap[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
			}
			if len(qMap) > 0 {
				rf.Params = qMap
			}
			break
		}
	}
	for _, spec := range []struct{ blk, bType string }{
		{"body:json", "json"},
		{"body:xml", "xml"},
		{"body:text", "raw"},
		{"body:form-urlencoded", "urlencoded"},
	} {
		if c := strings.TrimSpace(blocks[spec.blk]); c != "" {
			rf.Body = &RequestBodyFile{Type: spec.bType, Content: c}
			break
		}
	}
	if bBlk, ok := blocks["auth:bearer"]; ok {
		rf.Auth = AuthConfig{"type": "bearer", "token": extractBruField(bBlk, "token")}
	} else if bBlk, ok := blocks["auth:basic"]; ok {
		rf.Auth = AuthConfig{
			"type":     "basic",
			"username": extractBruField(bBlk, "username"),
			"password": extractBruField(bBlk, "password"),
		}
	}
	if s := strings.TrimSpace(blocks["script:pre-request"]); s != "" {
		rf.PreRequestScript = &s
	}
	if s := strings.TrimSpace(blocks["script:post-response"]); s != "" {
		rf.PostResponseScript = &s
	}
	if s := strings.TrimSpace(blocks["tests"]); s != "" {
		rf.Tests = &s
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
	for _, env := range parsed.Environments {
		_ = b.SaveEnvironment(ctx, SaveEnvironmentArgs{
			CollectionPath: colPath,
			Env:            env,
		})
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

var apiarkCronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
var apiarkCron6Parser = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

func parseCronSchedule(expr string) (cron.Schedule, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, fmt.Errorf("cron expression is empty")
	}
	if sched, err := apiarkCronParser.Parse(trimmed); err == nil {
		return sched, nil
	}
	return apiarkCron6Parser.Parse(trimmed)
}

func (b *MigratedBackend) startMonitorLoop(h *monitorHandle, sched cron.Schedule) {
	stopCh := make(chan struct{})
	h.stopCh = stopCh
	id := h.status.ID
	cfg := h.config

	go func() {
		for {
			now := time.Now().UTC()
			next := sched.Next(now)
			wait := next.Sub(now)
			if wait < time.Second {
				wait = time.Second
			}
			timer := time.NewTimer(wait)
			select {
			case <-stopCh:
				timer.Stop()
				return
			case <-timer.C:
			}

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
			ts := utcNowRFC3339()
			res := MonitorResult{
				MonitorID:     id,
				Timestamp:     ts,
				TotalRequests: summary.TotalRequests,
				TotalPassed:   summary.TotalPassed,
				TotalFailed:   summary.TotalFailed,
				TotalTimeMs:   summary.TotalTimeMs,
				Status:        statusStr,
				Error:         errPtr,
			}
			if b.historyDB != nil {
				if rowID, dbErr := b.historyDB.InsertMonitorResult(res); dbErr == nil {
					res.ID = rowID
				}
			}

			b.monitorMu.Lock()
			if res.ID == 0 {
				b.nextMonResID++
				res.ID = b.nextMonResID
			}
			b.monitorRes[id] = append([]MonitorResult{res}, b.monitorRes[id]...)
			if cur, ok := b.monitors[id]; ok {
				cur.status.RunCount++
				cur.status.LastRun = &ts
				cur.status.LastStatus = &statusStr
			}
			b.monitorMu.Unlock()

			b.emit("monitor:result:"+id, res)
			if statusStr == "fail" {
				if cfg.NotifyOnFailure {
					b.emit("monitor:failure", map[string]any{
						"monitorId": id,
						"name":      cfg.Name,
						"failed":    summary.TotalFailed,
						"timestamp": ts,
					})
				}
				if cfg.WebhookURL != nil && strings.TrimSpace(*cfg.WebhookURL) != "" {
					webhookURL := strings.TrimSpace(*cfg.WebhookURL)
					payload, _ := json.Marshal(map[string]any{
						"monitor":       cfg.Name,
						"monitorId":     id,
						"status":        "fail",
						"timestamp":     ts,
						"totalRequests": res.TotalRequests,
						"totalFailed":   res.TotalFailed,
					})
					go func(u string, body []byte) {
						client := &http.Client{Timeout: 10 * time.Second}
						resp, wErr := client.Post(u, "application/json", bytes.NewReader(body))
						if wErr == nil {
							_ = resp.Body.Close()
						}
					}(webhookURL, payload)
				}
			}
		}
	}()
}

func (b *MigratedBackend) CreateMonitor(_ context.Context, args CreateMonitorArgs) (MonitorStatus, error) {
	sched, err := parseCronSchedule(args.Config.CronExpression)
	if err != nil {
		return MonitorStatus{}, fmt.Errorf("invalid cron expression %q: %w", args.Config.CronExpression, err)
	}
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
	b.startMonitorLoop(h, sched)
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
		sched, err := parseCronSchedule(h.config.CronExpression)
		if err != nil {
			b.monitorMu.Unlock()
			return MonitorStatus{}, err
		}
		h.status.Enabled = true
		b.startMonitorLoop(h, sched)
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
	if b.historyDB != nil {
		if list, err := b.historyDB.ListMonitorResults(args.MonitorID, 100); err == nil && len(list) > 0 {
			return list, nil
		}
	}
	b.monitorMu.Lock()
	defer b.monitorMu.Unlock()
	list := b.monitorRes[args.MonitorID]
	out := make([]MonitorResult, len(list))
	copy(out, list)
	return out, nil
}

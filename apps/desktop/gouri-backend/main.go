package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/ipc"
	"github.com/choism4/gouri/pkg/plugin"
	"github.com/choism4/gouri/pkg/plugin/deep_link"
	"github.com/choism4/gouri/pkg/plugin/notification"
	"github.com/choism4/gouri/pkg/plugin/updater"
	"github.com/choism4/gouri/pkg/plugin/window_state"
	"github.com/choism4/gouri/pkg/protocol"
	gourirt "github.com/choism4/gouri/pkg/runtime"
)

//go:embed all:dist
var embeddedDist embed.FS

//go:embed gouri.conf.json
var embeddedConfig []byte

const smokeProbeScript = `(function () {
  var proto = window.location && window.location.protocol;
  if (proto !== "gouri:" && proto !== "http:" && proto !== "https:") {
    return;
  }
  if (window.__GOURI_SMOKE_PROBE_INSTALLED__) {
    return;
  }
  window.__GOURI_SMOKE_PROBE_INSTALLED__ = true;
  var sent = false;
  function sendSmokeResult() {
    if (sent) {
      return;
    }
    sent = true;
    Promise.resolve()
      .then(function () {
        if (!window.__GOURI__ || typeof window.__GOURI__.invoke !== "function") {
          throw new Error("window.__GOURI__.invoke is not available");
        }
        return window.__GOURI__.invoke("plugin:app|version");
      })
      .then(function (version) {
        return window.__GOURI__.invoke("__gouri_smoke_done", {
          ok: true,
          readyState: String(document.readyState || ""),
          version: String(version || ""),
          title: String(document.title || "")
        });
      })
      .catch(function (err) {
        if (window.__GOURI__ && typeof window.__GOURI__.invoke === "function") {
          window.__GOURI__.invoke("__gouri_smoke_done", {
            ok: false,
            readyState: String(document.readyState || ""),
            error: String(err && err.message ? err.message : err)
          });
        }
      });
  }
  if (document.readyState === "complete") {
    sendSmokeResult();
  } else {
    window.addEventListener("load", sendSmokeResult, { once: true });
  }
})();`

// liveVerifyScript runs when GOURI_VERIFY_PROBE=1 to audit live DOM, images, console errors,
// and execute a real HTTP request through the Gouri IPC bridge end-to-end inside WKWebView.
const liveVerifyScript = `(function () {
  if (window.__GOURI_VERIFY_INSTALLED__) return;
  window.__GOURI_VERIFY_INSTALLED__ = true;
  var st = { jsErrors: [], consoleErrors: [], consoleWarnings: [] };
  window.addEventListener("error", function (e) {
    st.jsErrors.push(e.message || String(e.error || "error"));
  });
  window.addEventListener("unhandledrejection", function (e) {
    st.jsErrors.push(String(e.reason || "unhandledrejection"));
  });
  var origErr = console.error.bind(console);
  console.error = function () {
    st.consoleErrors.push(Array.prototype.slice.call(arguments).map(String).join(" "));
    origErr.apply(console, arguments);
  };
  var origWarn = console.warn.bind(console);
  console.warn = function () {
    st.consoleWarnings.push(Array.prototype.slice.call(arguments).map(String).join(" "));
    origWarn.apply(console, arguments);
  };
  function collect() {
    var vis = function (el) {
      var cs = getComputedStyle(el), r = el.getBoundingClientRect();
      return cs.display !== "none" && cs.visibility !== "hidden" && r.width > 0 && r.height > 0;
    };
    var ren = function (el) {
      var cs = getComputedStyle(el);
      return cs.display !== "none" && cs.visibility !== "hidden" && el.getClientRects().length > 0;
    };
    var root = document.getElementById("root");
    var imgs = Array.prototype.slice.call(document.querySelectorAll("img"));
    var brokenImages = imgs.filter(function (i) { return ren(i) && !(i.complete && i.naturalWidth > 0); }).length;
    var errorBoundaries = Array.prototype.slice.call(document.querySelectorAll('[data-error-boundary], .error-boundary, [data-testid*="error-boundary"]')).filter(vis).length;
    var buttons = Array.prototype.slice.call(document.querySelectorAll("button")).filter(vis).length;
    var textLen = (document.body && document.body.innerText ? document.body.innerText.trim().length : 0);
    return {
      title: document.title,
      rootChildren: root ? root.children.length : 0,
      visibleButtons: buttons,
      textLen: textLen,
      totalImages: imgs.length,
      brokenImages: brokenImages,
      errorBoundaries: errorBoundaries,
      jsErrors: st.jsErrors,
      consoleErrors: st.consoleErrors,
      consoleWarnings: st.consoleWarnings
    };
  }
  window.addEventListener("load", function () {
    setTimeout(async function () {
      try {
        var sleep = function (ms) { return new Promise(function (r) { setTimeout(r, ms); }); };
        // Step 1: If on welcome screen, click "Start from scratch"
        var findBtn = function (substr) {
          return Array.prototype.slice.call(document.querySelectorAll("button")).find(function (b) {
            return b.innerText && b.innerText.indexOf(substr) !== -1;
          });
        };
        var startBtn = findBtn("Start from scratch");
        if (startBtn) {
          startBtn.click();
          await sleep(1000);
        }
        // Step 1b: Dismiss guided tour & crash-report banner if present
        var skipTour = findBtn("Skip tour");
        if (skipTour) {
          skipTour.click();
          await sleep(400);
        }
        var noThanks = findBtn("No thanks");
        if (noThanks) {
          noThanks.click();
          await sleep(300);
        }
        // Step 1c: Click Environments icon (2nd activity bar button) so ApiArk loads Default environment (baseUrl), then switch back to Collections
        var envTabBtn = Array.prototype.slice.call(document.querySelectorAll("button")).find(function (b) {
          var t = (b.getAttribute("title") || b.getAttribute("aria-label") || "").toLowerCase();
          return t.indexOf("environment") !== -1;
        });
        var colTabBtn = Array.prototype.slice.call(document.querySelectorAll("button")).find(function (b) {
          var t = (b.getAttribute("title") || b.getAttribute("aria-label") || "").toLowerCase();
          return t.indexOf("collection") !== -1;
        });
        if (envTabBtn) {
          envTabBtn.click();
          await sleep(600);
        }
        if (colTabBtn) {
          colTabBtn.click();
          await sleep(400);
        }
        // Dismiss any floating tip tooltips ("×") for a clean screenshot
        Array.prototype.slice.call(document.querySelectorAll("button")).forEach(function (b) {
          if ((b.getAttribute("aria-label") || "").toLowerCase().indexOf("dismiss") !== -1) {
            b.click();
          }
        });
        await sleep(200);
        // Step 2: Expand "basics" folder & click "Simple GET" request in collection sidebar
        for (var attempt = 0; attempt < 5; attempt++) {
          var clickables = Array.prototype.slice.call(document.querySelectorAll("button, [role='treeitem'], span, div"));
          var reqEl = clickables.find(function (el) {
            return el.children.length === 0 && el.innerText && el.innerText.trim() === "Simple GET";
          });
          if (reqEl) {
            reqEl.click();
            await sleep(900);
            break;
          }
          var basicsEl = clickables.find(function (el) {
            return el.children.length === 0 && el.innerText && el.innerText.trim() === "basics";
          });
          if (basicsEl) {
            basicsEl.click();
          }
          await sleep(500);
        }
        // Step 3: Click real "Send" button in ApiArk UI to fire real HTTP request
        var sendBtn = Array.prototype.slice.call(document.querySelectorAll("button")).find(function (b) {
          return b.innerText && b.innerText.trim() === "Send";
        });
        var clickedSend = false;
        if (sendBtn && !sendBtn.disabled) {
          sendBtn.click();
          clickedSend = true;
          await sleep(3200);
        }

        var dom = collect();
        var version = await window.__TAURI_INTERNALS__.invoke("plugin:app|version");
        var settings = await window.__TAURI_INTERNALS__.invoke("get_settings", {});
        var verifyUrl = await window.__TAURI_INTERNALS__.invoke("__gouri_verify_url", {});
        var httpResp = null;
        if (verifyUrl) {
          httpResp = await window.__TAURI_INTERNALS__.invoke("send_request_with_scripts", {
            params: {
              method: "GET",
              url: verifyUrl,
              headers: [{ id: "1", key: "X-ApiArk-Client", value: "Gouri-PureGo", enabled: true }],
              params: [{ id: "2", key: "showcase", value: "gouri", enabled: true }],
              followRedirects: true,
              verifySsl: true
            },
            testScript: 'ark.test("status is 200", () => { ark.expect(ark.response.status).to.equal(200); }); ark.test("json echoed header", () => { ark.expect(ark.response.json().client).to.equal("Gouri-PureGo"); });',
            assertionsYaml: "status: 200\nbody.ok: true\n"
          });
        }
        await window.__TAURI_INTERNALS__.invoke("__gouri_verify_report", {
          dom: dom,
          clickedSend: clickedSend,
          version: version,
          settingsTheme: settings && settings.theme,
          httpStatus: httpResp ? httpResp.status : 0,
          httpBody: httpResp ? httpResp.body : "",
          testsPassed: httpResp ? httpResp.testResults.filter(function(t){return t.passed;}).length : 0,
          testsTotal: httpResp ? httpResp.testResults.length : 0,
          assertionsPassed: httpResp ? httpResp.assertionResults.filter(function(a){return a.passed;}).length : 0,
          assertionsTotal: httpResp ? httpResp.assertionResults.length : 0
        });
      } catch (err) {
        await window.__TAURI_INTERNALS__.invoke("__gouri_verify_report", {
          error: String(err && err.message ? err.message : err),
          dom: collect()
        });
      }
    }, 1500);
  });
})();`

func main() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	smokeMode := hasSmokeTestArg(os.Args[1:]) || isEnvTruthy(os.Getenv("GOURI_SMOKE_TEST"))
	verifyMode := isEnvTruthy(os.Getenv("GOURI_VERIFY_PROBE"))

	homeDir, _ := os.UserHomeDir()
	apiarkDir := filepath.Join(homeDir, ".apiark")
	var logOut io.Writer = os.Stderr
	if rotLog, lErr := newRotatingLogWriter(filepath.Join(apiarkDir, "logs"), os.Stderr); lErr == nil {
		logOut = rotLog
		defer rotLog.Close()
	}
	logger := slog.New(slog.NewJSONHandler(logOut, nil))

	defer func() {
		if rec := recover(); rec != nil {
			writePanicCrashReport(apiarkDir, rec)
			logger.Error("unhandled_panic", "panic", fmt.Sprintf("%v", rec))
			panic(rec)
		}
	}()

	timeout := 5 * time.Second
	if smokeMode {
		if raw := strings.TrimSpace(os.Getenv("GOURI_SMOKE_TIMEOUT")); raw != "" {
			if d, pErr := time.ParseDuration(raw); pErr == nil && d > 0 {
				timeout = d
			}
		}
		failsafeTimeout := timeout + 5*time.Second
		smokeFailsafe := time.AfterFunc(failsafeTimeout, func() {
			logger.Error("smoke_process_timeout",
				"timeout", failsafeTimeout.String(),
				"error", "smoke test process timed out before exit",
			)
			os.Exit(1)
		})
		defer smokeFailsafe.Stop()
	}

	cfg, err := core.ParseConfig(embeddedConfig)
	if err != nil {
		logger.Error("parse_config_failed", "error", err.Error())
		os.Exit(1)
	}

	distFS, err := fs.Sub(embeddedDist, "dist")
	if err != nil {
		logger.Error("sub_dist_failed", "error", err.Error())
		os.Exit(1)
	}
	cfg.Assets = distFS

	backend := NewMigratedBackend(apiarkDir)
	policy := buildApiArkIPCPolicy(smokeMode || verifyMode)
	router := ipc.NewRouter()
	router.SetPolicy(policy)
	binaries := ipc.NewBinaryRegistry()
	if err := RegisterMigratedCommands(router, backend); err != nil {
		logger.Error("register_migrated_commands_failed", "error", err.Error())
		os.Exit(1)
	}

	var protoOpts []protocol.RouterOption
	var localRoots []string
	if strings.TrimSpace(backend.apiarkDir) != "" {
		localRoots = append(localRoots, backend.apiarkDir)
	}
	if tmpDir := strings.TrimSpace(os.TempDir()); tmpDir != "" {
		localRoots = append(localRoots, tmpDir)
	}
	if len(localRoots) > 0 {
		protoOpts = append(protoOpts, protocol.WithLocalFileRoot(localRoots...))
	}

	protoRouter, err := protocol.NewFromConfig(cfg, false, binaries, protoOpts...)
	if err != nil {
		logger.Error("protocol_router_failed", "error", err.Error())
		os.Exit(1)
	}

	deepLinkPlugin := deep_link.New(
		deep_link.WithIdentifier(cfg.Identifier),
		deep_link.WithAppName(cfg.ProductName),
		deep_link.WithSchemes("apiark"),
		deep_link.WithStartupArgs(os.Args[1:]),
	)

	opts := []gourirt.AppOption{
		gourirt.WithLogger(logger),
		gourirt.WithInitScript(ipc.BridgeScript()),
		gourirt.WithMenu(core.DefaultMenu(cfg.ProductName)),
		gourirt.WithIPCPolicy(policy),
		gourirt.WithOnOpenURLs(deepLinkPlugin.HandleOpenURLs),
		gourirt.WithRouter(func(ctx context.Context, raw []byte) (string, error) {
			resp := router.HandleRaw(ctx, raw)
			return ipc.FormatResolveJS(resp)
		}),
		gourirt.WithProtocolHandler("gouri", func(ctx context.Context, method, rawURL string, headers map[string]string, body []byte) (int, map[string]string, []byte) {
			resp := protoRouter.Handle(ctx, method, rawURL, headers, body)
			return resp.StatusCode, resp.Headers, resp.Data
		}),
	}
	if smokeMode {
		opts = append(opts, gourirt.WithSmokeTest(timeout))
		opts = append(opts, gourirt.WithInitScript(smokeProbeScript))
	}
	if verifyMode {
		opts = append(opts, gourirt.WithInitScript(liveVerifyScript))
	}

	app, err := gourirt.NewApp(opts...)
	if err != nil {
		logger.Error("new_app_failed", "error", err.Error())
		os.Exit(1)
	}
	if err := app.Configure(cfg); err != nil {
		logger.Error("configure_failed", "error", err.Error())
		os.Exit(1)
	}

	// Wire live event emitter and multi-window opener into backend
	backend.setEmitter(func(event string, payload any) {
		_ = app.Emit(event, payload)
	})
	backend.setWindowOpener(func(label string) error {
		if wc, ok := app.(interface {
			CreateWindow(opts core.WindowOptions) (core.Window, error)
		}); ok {
			_, err := wc.CreateWindow(core.WindowOptions{
				Label:     label,
				Title:     "ApiArk",
				Width:     1280,
				Height:    800,
				MinWidth:  800,
				MinHeight: 600,
				Resizable: true,
			})
			return err
		}
		return nil
	})

	allowedDirs := apiarkAllowedDirs(backend.apiarkDir, cfg.Identifier)
	windowController, _ := app.(plugin.WindowController)
	if err := plugin.RegisterAllOnRouter(
		router,
		plugin.WithAppConfig(cfg),
		plugin.WithWindowController(windowController),
		plugin.WithAllowedDirs(allowedDirs...),
		plugin.WithShellAllowFileScheme(false),
		plugin.WithOpenerAllowFileScheme(false),
	); err != nil {
		logger.Error("register_plugins_failed", "error", err.Error())
		os.Exit(1)
	}
	if err := wrapRestrictedOpenHandlers(router, allowedDirs); err != nil {
		logger.Error("wrap_restricted_open_failed", "error", err.Error())
		os.Exit(1)
	}
	if err := notification.New().RegisterOnRouter(router); err != nil {
		logger.Error("register_notification_plugin_failed", "error", err.Error())
		os.Exit(1)
	}

	deepLinkPlugin.SetApp(app)
	if err := deepLinkPlugin.RegisterOnRouter(router); err != nil {
		logger.Error("register_deeplink_plugin_failed", "error", err.Error())
		os.Exit(1)
	}

	if cfg.Plugins != nil && cfg.Plugins.Updater != nil {
		updaterOpts := []updater.Option{
			updater.WithApp(app),
			updater.WithConfig(updater.Config{
				Endpoints:      cfg.Plugins.Updater.Endpoints,
				PublicKey:      cfg.Plugins.Updater.PubKey,
				CurrentVersion: cfg.Version,
			}),
		}
		if bundlePath := updater.CurrentAppBundlePath(); bundlePath != "" {
			updaterOpts = append(updaterOpts, updater.WithInstaller(updater.NewBundleInstaller(bundlePath, true)))
		}
		updaterPlugin := updater.New(updaterOpts...)
		if err := updaterPlugin.RegisterOnRouter(router); err != nil {
			logger.Error("register_updater_plugin_failed", "error", err.Error())
			os.Exit(1)
		}
	}

	wsPlugin := window_state.New(
		window_state.WithAppIdentifier(cfg.Identifier),
		window_state.WithWindowController(windowController),
	)
	if err := wsPlugin.RegisterOnRouter(router); err != nil {
		logger.Error("register_window_state_plugin_failed", "error", err.Error())
		os.Exit(1)
	}
	// Restore persisted maximized window state on startup (matching src-tauri/src/lib.rs)
	if !smokeMode {
		_ = wsPlugin.RestoreState(core.DefaultWindowLabel, window_state.FlagAll)
		if persisted, pErr := backend.LoadPersistedState(context.Background()); pErr == nil && persisted.WindowState != nil && persisted.WindowState.Maximized {
			if stCtrl, ok := app.(plugin.WindowStateController); ok {
				_ = stCtrl.MaximizeWindow(core.DefaultWindowLabel)
			}
		}
	}

	if verifyMode {
		verifyURL := os.Getenv("GOURI_VERIFY_URL")
		verifyReportPath := os.Getenv("GOURI_VERIFY_REPORT")
		router.Bind("__gouri_verify_url", func(_ context.Context, _ json.RawMessage) (any, error) {
			return verifyURL, nil
		})
		router.Bind("__gouri_verify_report", func(_ context.Context, raw json.RawMessage) (any, error) {
			if verifyReportPath != "" {
				_ = os.WriteFile(verifyReportPath, raw, 0o644)
			}
			fmt.Fprintln(os.Stderr, "GOURI_VERIFY_REPORT="+string(raw))
			return map[string]bool{"received": true}, nil
		})
	}

	var smokePassed atomic.Bool
	if smokeMode {
		router.Bind("__gouri_smoke_done", func(_ context.Context, raw json.RawMessage) (any, error) {
			var res struct {
				OK         bool   `json:"ok"`
				ReadyState string `json:"readyState"`
				Version    string `json:"version"`
				Title      string `json:"title"`
				Error      string `json:"error"`
			}
			if err := json.Unmarshal(raw, &res); err != nil {
				logger.Error("smoke_decode_failed", "error", err.Error())
				app.Quit()
				return nil, err
			}
			if res.OK && res.ReadyState == "complete" && res.Version != "" {
				smokePassed.Store(true)
				line, _ := json.Marshal(map[string]any{
					"event":      "smoke.pass",
					"readyState": res.ReadyState,
					"version":    res.Version,
					"title":      res.Title,
				})
				fmt.Fprintln(os.Stderr, string(line))
			} else {
				logger.Error("smoke_failed",
					"ok", res.OK,
					"readyState", res.ReadyState,
					"version", res.Version,
					"error", res.Error,
				)
			}
			app.Quit()
			return map[string]bool{"received": true}, nil
		})
	}

	if err := app.Run(); err != nil {
		logger.Error("app_run_failed", "error", err.Error())
		os.Exit(1)
	}
	if smokeMode && !smokePassed.Load() {
		logger.Error("smoke_failed", "error", "smoke test exited before smoke.pass was recorded")
		os.Exit(1)
	}
}

func hasSmokeTestArg(args []string) bool {
	for _, arg := range args {
		if arg == "--smoke-test" {
			return true
		}
	}
	return false
}

func isEnvTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

# ApiArk (Tauri v2 Rust) → Gouri v0.2.0 Pure Go (`CGO_ENABLED=0`) Showcase

Public, reproducible migration of [`berbicanes/apiark`](https://github.com/berbicanes/apiark) (MIT license, commit `46ba45a` — open-source Postman alternative in Tauri v2 + React 19 + TypeScript + Monaco Editor) from its 16,745-LOC Rust backend (`758` Cargo crates) to **100% Pure Go (`CGO_ENABLED=0`)** on **Gouri v0.2.0**, with **zero edits to `apps/desktop/src/`** and **zero command stubs (`117 / 117` commands ported)**.

![ApiArk running natively in Gouri v0.2.0 Pure Go WKWebView](apiark-gouri-live.png)

*Screenshot path: `apiark-gouri-live.png` — real `ApiArk.app` executing `GET {{baseUrl}}/get` (`https://httpbin.org/get`) through Gouri's Pure Go `net/http` backend and rendering the live `200 OK` JSON response in Monaco Editor.*

---

## Hardware & Environment

| Component | Spec |
| --- | --- |
| CPU | Apple M4 Pro (12 cores) |
| OS | macOS 27.0.1 (`26A434`, `arm64`) |
| Rust Toolchain | `rustc 1.98.1` / `cargo 1.98.1` (unthrottled `--jobs 12`, `CARGO_INCREMENTAL=1`, isolated `CARGO_TARGET_DIR`) |
| Go Toolchain | `go1.26.0 darwin/arm64` (`CGO_ENABLED=0`, isolated fresh `GOCACHE`) |
| Gouri CLI | `gouri v0.2.0` |
| Frontend | `pnpm 10.34.9`, Vite `6.4.1`, React `19.0.0`, Monaco Editor `0.55.1` |

---

## Before vs After (Measured)

| Metric | Before: Tauri v2 (Rust) | After: Gouri v0.2.0 (Pure Go, `CGO_ENABLED=0`) | Delta |
| --- | --- | --- | --- |
| Backend language & Cgo | Rust + C (`rusqlite`, `rquickjs`) | Pure Go (`CGO_ENABLED=0`, zero `import "C"`) | 0 C toolchains |
| Ported IPC commands | 117 `#[tauri::command]` | 117 / 117 implemented (`0` stubs) | 100% parity |
| Backend LOC | 16,745 LOC (`src-tauri/src/`) | 7,623 LOC (`gouri-backend/*.go`, incl. tests) | **2.2× less code** |
| Frontend `src/` edits | — | **0 files, 0 lines** (`git diff --stat -- apps/desktop/src/`) | **Zero rewrites** |
| External dependency graph | **758** Cargo packages (`Cargo.lock`) | **18** Go modules (3 direct: `gouri`, `yaml.v3`, `goja`) | **42.1× fewer** |
| Clean debug build (cold cache) | **48.02s** (`cargo build --jobs 12`) | **9.79s** (fresh `GOCACHE`, `go build`) | **4.9× faster** |
| 1-line edit incremental build (median of 3) | **4.57s** (`4.57s / 4.15s / 7.06s`) | **1.30s** (`0.92s / 1.30s / 1.46s`) | **3.5× faster** |
| Clean release build (stripped) | **173.88s** (2m 54s, thin LTO + strip) | **10.07s** (fresh `GOCACHE`, `-trimpath -ldflags="-s -w"`) | **17.3× faster** |
| Full `.app` bundle build (warm cache) | `cargo tauri build` | **4.08s** (`gouri build`, dist sync + `.icns`) | — |
| Build cache (1 worktree) | **4.8 GB** debug / **7.4 GB** debug+release (`target/`) | **218 MB** (`GOCACHE`) | **22.5×–34.7× smaller** |
| Build cache across 20 git worktrees | **96.0 GB** debug / **148.0 GB** debug+release (`20 × target/`) | **218 MB** total (shared `GOCACHE`) | **451×–695× less disk** |
| Stripped binary / `.app` bundle | 21.69 MB binary (Brotli-compressed `dist/`) | 49 MB `.app` (`48.37 MB` bin = ~16.4 MB Go + 32 MB uncompressed `dist/` incl. 17 MB Monaco workers) | Transparent tradeoff (no compile-time Brotli) |
| Total end-to-end migration time | — | **~24 min** (incl. baseline builds, 117-cmd port, tests, live E2E) | Single session |

---

## Zero Frontend `src/` Changes

`apps/desktop/src/` is untouched (`git diff --stat -- apps/desktop/src/` produces empty output). Only an opt-in `GOURI=1` Vite alias block was added to `apps/desktop/vite.config.ts`, leaving the original `src-tauri/` build path 100% functional:

```sh
git diff --stat -- apps/desktop/src/
# (empty — 0 files changed, 0 insertions, 0 deletions)
```

---

## Live Verification Results (`ApiArk.app` in macOS `WKWebView`)

1. **Differential & Unit Suite (`CGO_ENABLED=0 go test -v ./...`)**:
   - `TestDifferentialAll117CommandsRegistered`: PASS (verifies all 117 commands bound)
   - `TestDifferentialHTTPAndGojaScripting`: PASS (live HTTP + `goja` pre/post/test scripts + YAML assertions + cookie jar + history)
   - `TestDifferentialCollectionsEnvsCurlMockProxyGit`: PASS (collections CRUD, cURL parse/export, HTML docs, Postman export, live Mock Server, X.509 Proxy CA generation, Git init/status)
   - Total Go test duration: **0.102s** (`go vet ./...` clean)
2. **Headless Smoke Test (`ApiArk --smoke-test`)**:
   - `{"event":"smoke.pass","readyState":"complete","title":"ApiArk","version":"0.4.6"}` (exit `0`)
3. **Populated Live `WKWebView` E2E & Visual Audit (`apiark-gouri-live.png`)**:
   - `uncaughtJsErrors`: **0**
   - `consoleErrors`: **0**
   - `errorBoundaries`: **0**
   - `brokenImages`: **0** (`1/1` visible `<img>` loaded)
   - Interactive UI: created sample collection (`Getting Started`), loaded `Default` environment (`baseUrl=https://httpbin.org`), opened `Simple GET`, clicked **Send**, received live **`200 OK`** (`593ms`, `214 B`, `Headers (7)`) rendered in Monaco Editor
   - End-to-end `send_request_with_scripts` over IPC inside `WKWebView`: `httpStatus=200`, `testsPassed=2/2`, `assertionsPassed=2/2`

---

## Reproducible Commands

```sh
# 1. Clone ApiArk
git clone --depth 1 https://github.com/berbicanes/apiark.git /tmp/apiark-gouri-showcase
cd /tmp/apiark-gouri-showcase

# 2. Measure Rust Tauri v2 baseline (fair, unthrottled, isolated target/)
npx -y pnpm@10 install --frozen-lockfile
npx -y pnpm@10 --filter @apiark/desktop build
(
  cd apps/desktop/src-tauri
  rm -rf target
  CARGO_TARGET_DIR="$PWD/target" CARGO_BUILD_RUSTC_WRAPPER="" CARGO_INCREMENTAL=1 \
    cargo build --jobs "$(sysctl -n hw.ncpu)"
  du -sh target
  CARGO_TARGET_DIR="$PWD/target" CARGO_BUILD_RUSTC_WRAPPER="" \
    cargo build --release --jobs "$(sysctl -n hw.ncpu)"
)

# 3. Build frontend with opt-in GOURI=1 alias (zero src/ edits)
GOURI=1 npx -y pnpm@10 --filter @apiark/desktop build

# 4. Verify Pure Go backend (CGO_ENABLED=0)
(
  cd apps/desktop/gouri-backend
  CGO_ENABLED=0 go vet ./...
  CGO_ENABLED=0 go test -v ./...
)

# 5. Measure fresh GOCACHE clean build & 1-line incremental build
FRESH_CACHE="$(mktemp -d)"
(
  cd apps/desktop/gouri-backend
  GOCACHE="$FRESH_CACHE" CGO_ENABLED=0 time go build -o /tmp/apiark-go-dev .
  du -sh "$FRESH_CACHE"
  GOCACHE="$FRESH_CACHE" CGO_ENABLED=0 time go build -trimpath -ldflags="-s -w" -o /tmp/apiark-go-rel .
)

# 6. Build and launch real ApiArk.app bundle
gouri build --dir apps/desktop/gouri-backend --out /tmp/apiark-gouri-bundle --json
/tmp/apiark-gouri-bundle/ApiArk.app/Contents/MacOS/ApiArk --smoke-test
open -n /tmp/apiark-gouri-bundle/ApiArk.app
```

// Starts the packaged application, waits for the report of its page and fails
// when something in that report is wrong.
//
//   node .github/scripts/start-packaged-app.mjs <build report of "gouri build --json">
import { spawn } from 'node:child_process'
import { existsSync, mkdtempSync, readFileSync } from 'node:fs'
import { createServer } from 'node:http'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'

const { binaryPath } = JSON.parse(readFileSync(process.argv[2], 'utf8'))
const wait = (ms) => new Promise((done) => setTimeout(done, ms))

// The request that the page sends through the application ends here.
const server = createServer((req, res) => {
  res.setHeader('Content-Type', 'application/json')
  res.end(JSON.stringify({ ok: true, client: req.headers['x-apiark-client'] }))
})
await new Promise((done) => server.listen(0, '127.0.0.1', done))

const reportFile = join(mkdtempSync(join(tmpdir(), 'apiark-')), 'report.json')
const app = spawn(binaryPath, [], {
  cwd: dirname(binaryPath),
  stdio: 'inherit',
  env: {
    ...process.env,
    GOURI_VERIFY_PROBE: '1',
    GOURI_VERIFY_URL: `http://127.0.0.1:${server.address().port}/echo`,
    GOURI_VERIFY_REPORT: reportFile
  }
})

let report
for (let i = 0; i < 120 && !report && app.exitCode === null; i++) {
  await wait(1000)
  if (existsSync(reportFile)) {
    try {
      report = JSON.parse(readFileSync(reportFile, 'utf8'))
    } catch {
      // The file is still being written.
    }
  }
}
app.kill()
if (!report) {
  console.error('the page sent no report')
  process.exit(1)
}

const dom = report.dom ?? {}
// Monaco Editor 0.55.1 (BrowserClipboardService.installWebKitWriteTextWorkaround)
// attaches click/keydown listeners on WKWebView and WebKitGTK (not Chromium/WebView2)
// that call navigator.clipboard.write() with a DeferredPromise. Synthetic clicks
// cancel the previous promise ("Canceled: Canceled") and reject immediately without
// a user gesture (logged via Monaco's log.js with the "%c  ERR color: #f33" prefix).
// Every other JS error, console error, and error boundary remains fatal.
const MONACO_WEBKIT_CLIPBOARD_CONSOLE_ERROR =
  '%c  ERR color: #f33 NotAllowedError: The request is not allowed by the user agent or the platform in the current context, possibly because the user denied permission.'
const MONACO_WEBKIT_CLIPBOARD_CANCEL_ERROR = 'Canceled: Canceled'

const jsErrors = dom.jsErrors ?? []
const consoleErrors = dom.consoleErrors ?? []
const ignoredConsoleCount = consoleErrors.filter((e) => e === MONACO_WEBKIT_CLIPBOARD_CONSOLE_ERROR).length
const unexpectedConsoleErrors = consoleErrors.filter((e) => e !== MONACO_WEBKIT_CLIPBOARD_CONSOLE_ERROR)
let remainingIgnoredCancels = ignoredConsoleCount
const unexpectedJsErrors = jsErrors.filter((e) => {
  if (e === MONACO_WEBKIT_CLIPBOARD_CANCEL_ERROR && remainingIgnoredCancels > 0) {
    remainingIgnoredCancels--
    return false
  }
  return true
})
const ignoredJsCount = jsErrors.length - unexpectedJsErrors.length
if (ignoredJsCount > 0 || ignoredConsoleCount > 0) {
  console.log(
    `note  ignored Monaco WebKit clipboard workaround errors (js: ${ignoredJsCount}, console: ${ignoredConsoleCount})`
  )
}

const checks = {
  'the check ran to its end': !report.error,
  'the page is shown': dom.rootChildren > 0 && dom.visibleButtons > 0 && dom.textLen > 0,
  'all pictures are loaded': dom.brokenImages === 0,
  'no error in the page':
    unexpectedJsErrors.length === 0 && unexpectedConsoleErrors.length === 0 && dom.errorBoundaries === 0,
  'the application tells its version': Boolean(report.version),
  'the settings are loaded': Boolean(report.settingsTheme),
  'a request is sent and answered': report.httpStatus === 200,
  'the tests of the request pass': report.testsTotal === 2 && report.testsPassed === 2,
  'the assertions of the request pass': report.assertionsTotal === 2 && report.assertionsPassed === 2
}

const wrong = Object.entries(checks).filter(([, ok]) => !ok).map(([name]) => name)
console.log(JSON.stringify(report, null, 2))
for (const name of Object.keys(checks)) console.log(`${wrong.includes(name) ? 'WRONG' : 'ok   '} ${name}`)
process.exit(wrong.length ? 1 : 0)

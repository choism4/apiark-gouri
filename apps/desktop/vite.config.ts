import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";
import monacoEditorPlugin from "vite-plugin-monaco-editor";
import path from "path";

const host = process.env.TAURI_DEV_HOST;
const gouriCompatRoot = path.resolve(__dirname, ".gouri/tauri-compat");
const gouriAliases =
  process.env.GOURI === "1"
    ? {
        "@tauri-apps/api/core": path.join(gouriCompatRoot, "core.js"),
        "@tauri-apps/api/event": path.join(gouriCompatRoot, "event.js"),
        "@tauri-apps/api/window": path.join(gouriCompatRoot, "window.js"),
        "@tauri-apps/api/webviewWindow": path.join(gouriCompatRoot, "webviewWindow.js"),
        "@tauri-apps/api/webview": path.join(gouriCompatRoot, "webview.js"),
        "@tauri-apps/api/app": path.join(gouriCompatRoot, "app.js"),
        "@tauri-apps/api/path": path.join(gouriCompatRoot, "path.js"),
        "@tauri-apps/api": path.join(gouriCompatRoot, "index.js"),
        "@tauri-apps/plugin-dialog": path.join(gouriCompatRoot, "plugin-dialog.js"),
        "@tauri-apps/plugin-fs": path.join(gouriCompatRoot, "plugin-fs.js"),
        "@tauri-apps/plugin-shell": path.join(gouriCompatRoot, "plugin-shell.js"),
        "@tauri-apps/plugin-notification": path.join(gouriCompatRoot, "plugin-notification.js"),
        "@tauri-apps/plugin-updater": path.join(gouriCompatRoot, "plugin-updater.js"),
        "@tauri-apps/plugin-clipboard-manager": path.join(gouriCompatRoot, "plugin-clipboard.js"),
        "@tauri-apps/plugin-process": path.join(gouriCompatRoot, "plugin-process.js"),
      }
    : {};

export default defineConfig(async () => ({
  plugins: [
    react(),
    tailwindcss(),
    (monacoEditorPlugin as unknown as typeof monacoEditorPlugin.default).default({
      languageWorkers: ["editorWorkerService", "json", "typescript", "html", "css"],
      customWorkers: [],
    }),
  ],
  resolve: {
    alias: {
      "@": path.resolve(__dirname, "./src"),
      ...gouriAliases,
    },
  },
  clearScreen: false,
  server: {
    port: 1420,
    strictPort: true,
    host: host || false,
    hmr: host
      ? {
          protocol: "ws",
          host,
          port: 1421,
        }
      : undefined,
    watch: {
      ignored: ["**/src-tauri/**"],
    },
  },
}));

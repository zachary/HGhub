import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";
import wails from "@wailsio/runtime/plugins/vite";
import { readFileSync } from "node:fs";
import { legacyCss } from "./scripts/legacy-css";

const { version } = JSON.parse(
  readFileSync(new URL("./package.json", import.meta.url), "utf8"),
) as { version: string };

export default defineConfig({
  plugins: [react(), tailwindcss({ optimize: false }), legacyCss(), wails("./bindings")],
  clearScreen: false,
  // 版本号只维护 package.json，界面里的版本由这里注入，避免写死后漂移
  define: {
    __APP_VERSION__: JSON.stringify(version),
  },
  resolve: {
    alias: {
      "@tauri-apps/api/core": new URL("./src/tauri/core.ts", import.meta.url).pathname,
      "@tauri-apps/api/window": new URL("./src/tauri/window.ts", import.meta.url).pathname,
    },
  },
  worker: {
    format: "iife",
  },
  server: {
    host: "127.0.0.1",
    port: Number(process.env.WAILS_VITE_PORT) || 9245,
    strictPort: true,
  },
  envPrefix: ["VITE_"],
  build: {
    target: ["chrome66", "safari14.1"],
    cssTarget: ["chrome66", "safari13"],
    cssCodeSplit: false,
    cssMinify: false,
    minify: "esbuild",
    sourcemap: false,
  },
});

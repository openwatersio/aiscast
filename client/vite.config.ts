import { cloudflare } from "@cloudflare/vite-plugin";
import { reactRouter } from "@react-router/dev/vite";
import tailwindcss from "@tailwindcss/vite";
import { defineConfig } from "vite";

// Builds and the dev server share Vite's cache directory by default, so a build run while the
// dev server is up re-bundles its dependencies under new hashes, and the open page's requests
// for the old ones fail with 504 "Outdated Optimize Dep". The dev server keeps its own.
const cacheDir = process.argv.includes("dev") ? "node_modules/.vite-dev" : undefined;

const e2e = process.env.CLOUDFLARE_ENV === "e2e";
const ogConfig = process.env.OG_WORKER_CONFIG ?? (e2e ? "./e2e/og-worker/wrangler.jsonc" : undefined);
// The browser tests read a fixed station index rather than the one openwaters.io publishes.
const stationsConfig = e2e ? "./e2e/stations-worker/wrangler.jsonc" : undefined;

export default defineConfig({
  cacheDir,
  define: { "import.meta.env.VITE_LOCAL_CONTENT": JSON.stringify(e2e) },
  // Written under ais/ as well as requested from there. The assets binding serves a file at
  // its path in the build, so `base: "/ais/"` alone would link /ais/assets/ and write /assets/.
  build: { assetsDir: "ais/assets" },
  plugins: [
    cloudflare({
      viteEnvironment: { name: "ssr" },
      auxiliaryWorkers: [ogConfig, stationsConfig].flatMap((configPath) => (configPath ? [{ configPath }] : [])),
    }),
    tailwindcss(),
    reactRouter(),
  ],
  // MapLibre's worker is an ES module and imports a shared chunk.
  worker: { format: "es" },
  // Bundled when the dev server starts. Vite's scan misses these, because the app's client
  // entry is generated, so it found them on the first page load, re-bundled, and invalidated
  // that page's copies, which failed with 504 "Outdated Optimize Dep".
  optimizeDeps: {
    include: [
      "react",
      "react-dom",
      "react-dom/client",
      "react-router",
      "react-router/dom",
      "maplibre-gl",
      "@base-ui/react/menu",
      "lucide-react",
      "clsx",
      "tailwind-merge",
    ],
  },
});

// SPDX-License-Identifier: MPL-2.0

import path from "path";
import { defineConfig, type PluginOption } from "vite";
import react from "@vitejs/plugin-react";
import { tanstackRouter } from "@tanstack/router-plugin/vite";
import { visualizer } from "rollup-plugin-visualizer";
import tailwindcss from "tailwindcss";
import autoprefixer from "autoprefixer";

// https://vite.dev/config/
export default defineConfig({
  base: "./",
  resolve: {
    alias: [
      {
        find: /^react-remove-scroll(\/.*)?$/,
        replacement: path.join(import.meta.dirname, "src/lib/noRemoveScroll.tsx"),
      },
    ],
  },
  build: {
    modulePreload: false,
    outDir: path.join(import.meta.dirname, "../dist"),
    emptyOutDir: true,
  },
  plugins: [
    tanstackRouter({
      target: "react",
      autoCodeSplitting: true,
      routesDirectory: path.join(import.meta.dirname, "src/routes"),
      generatedRouteTree: path.join(import.meta.dirname, "src/routeTree.gen.ts"),
    }),
    react(),
    visualizer({
      filename: path.join(import.meta.dirname, "../.vite-stats/stats.html"),
      gzipSize: true,
    }) as PluginOption,
  ],
  css: {
    postcss: {
      plugins: [
        tailwindcss({ config: path.join(import.meta.dirname, "tailwind.config.js") }),
        autoprefixer,
      ],
    },
  },
  server: {
    host: "0.0.0.0",
    port: 5453,
    proxy: {
      "/api": {
        target: "http://localhost:5454",
        changeOrigin: true,
        secure: false,
      },
      "/embed": {
        target: "http://localhost:5454",
        changeOrigin: true,
        secure: false,
      },
      "/view": {
        target: "http://localhost:5454",
        changeOrigin: true,
        secure: false,
      },
    },
  },
});

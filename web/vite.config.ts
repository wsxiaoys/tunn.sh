import preact from "@preact/preset-vite";
import { defineConfig } from "vitest/config";

export default defineConfig({
  plugins: [preact()],
  build: { target: "es2022", sourcemap: true },
  server: { port: 5173 },
  test: { include: ["test/**/*.test.ts"] },
});

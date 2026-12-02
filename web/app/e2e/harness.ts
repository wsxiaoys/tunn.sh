// Starts the e2e webharness (e2e/webharness) for the browser specs.
//
// In CI the workflow builds the harness once with the warm Go module cache and
// pins WEBHARNESS_BIN, so beforeAll spawns a ready binary instead of compiling
// the whole Go dependency graph on a cold cache — a cold build can exceed the
// 90 s hook timeout on a 2-CPU runner. Locally, with no prebuilt binary, it
// falls back to `go run ./e2e/webharness`, so `npm ci && npx playwright test`
// still works off CI.
import { type ChildProcess, spawn } from "node:child_process";
import { createInterface } from "node:readline";

export interface HarnessInfo {
  link: string;
  relay: string;
  room: string;
  node: string;
}

const cwd = new URL("../../..", import.meta.url).pathname;
const ARGS = ["--app-url", "http://localhost:5173"];

/** Spawns the harness and resolves with its one JSON line once it is ready. */
export async function startHarness(
  env?: NodeJS.ProcessEnv,
): Promise<{ harness: ChildProcess; info: HarnessInfo }> {
  const bin = process.env.WEBHARNESS_BIN;
  const harness = bin
    ? spawn(bin, ARGS, { cwd, stdio: ["ignore", "pipe", "inherit"], env })
    : spawn("go", ["run", "./e2e/webharness", ...ARGS], { cwd, stdio: ["ignore", "pipe", "inherit"], env });
  const lines = createInterface({ input: harness.stdout! });
  const info = await new Promise<HarnessInfo>((resolve, reject) => {
    lines.once("line", (l) => resolve(JSON.parse(l)));
    harness.once("exit", (c) => reject(new Error(`webharness exited ${c}`)));
  });
  return { harness, info };
}

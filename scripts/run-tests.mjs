import { readdir } from "node:fs/promises";
import { fileURLToPath, pathToFileURL } from "node:url";
import * as nodeModule from "node:module";
import { spawnSync } from "node:child_process";

async function findTests(directory) {
  const entries = await readdir(directory, { withFileTypes: true });
  const groups = await Promise.all(entries.map((entry) => {
    const path = new URL(entry.name + (entry.isDirectory() ? "/" : ""), directory);
    return entry.isDirectory() ? findTests(path) : /\.test\.tsx?$/.test(entry.name) ? [fileURLToPath(path)] : [];
  }));
  return groups.flat().sort();
}

const tests = await findTests(new URL("../src/", import.meta.url));
if (!tests.length) throw new Error("No frontend tests found");
let failed = false;
for (const test of tests) {
  // An explicit import keeps execution identical on Node versions with and
  // without native TypeScript support. Each file gets isolated globals.
  const loader = new URL("./test-loader.mjs", import.meta.url).href;
  const register = `import {register} from "node:module";register(${JSON.stringify(loader)}, ${JSON.stringify(import.meta.url)});`;
  const loaderArgs = typeof nodeModule.register === "function"
    ? ["--import", `data:text/javascript,${encodeURIComponent(register)}`]
    : ["--loader", loader];
  const result = spawnSync(process.execPath, [
    ...loaderArgs,
    ...process.argv.slice(2), "--input-type=module", "--eval",
    `await import(${JSON.stringify(pathToFileURL(test).href)})`
  ], { stdio: "inherit", timeout: 60_000 });
  if (result.error) throw result.error;
  if (result.status !== 0) failed = true;
}
process.exitCode = failed ? 1 : 0;

import { afterEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import { restoreGlobals, stubGlobal } from "../../tests/helpers";
import { loadCaptchaScript } from "./captcha-script";

afterEach(restoreGlobals);

class Script extends EventTarget {
  dataset: Record<string, string> = {};
  removed = false;
  remove() { this.removed = true; }
}
const installDocument = () => {
  const scripts: Script[] = [];
  const win: Record<string, unknown> = {};
  stubGlobal("window", win);
  stubGlobal("document", {
    querySelector: () => scripts.find((script) => !script.removed) ?? null,
    createElement: () => new Script(),
    head: { appendChild: (script: Script) => scripts.push(script) }
  });
  return { scripts, win };
};

describe("captcha script lifecycle", () => {
  it("shares an in-flight load and evicts a rejected script before retry", async () => {
    const { scripts, win } = installDocument();
    const first = loadCaptchaScript("turnstile");
    assert.strictEqual(loadCaptchaScript("turnstile"), first);
    const rejected = assert.rejects(first, /failed to load/);
    scripts[0].dispatchEvent(new Event("error"));
    await rejected;
    assert.strictEqual(scripts[0].removed, true);
    const second = loadCaptchaScript("turnstile");
    assert.strictEqual(scripts.length, 2);
    win.turnstile = { render() {} };
    scripts[1].dispatchEvent(new Event("load"));
    await second;
    await loadCaptchaScript("turnstile");
    assert.strictEqual(scripts.length, 2);
  });

  it("rejects a loaded script whose API is missing and permits another attempt", async () => {
    const { scripts, win } = installDocument();
    const first = loadCaptchaScript("recaptcha");
    const rejected = assert.rejects(first, /API is unavailable/);
    scripts[0].dispatchEvent(new Event("load"));
    await rejected;
    assert.strictEqual(scripts[0].removed, true);
    const second = loadCaptchaScript("recaptcha");
    win.grecaptcha = { render() {} };
    scripts[1].dispatchEvent(new Event("load"));
    await second;
  });
});

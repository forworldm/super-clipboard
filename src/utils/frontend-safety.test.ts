import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import { deferred, installWebGlobals, makeStorage, restoreGlobals, stubGlobal } from "../../tests/helpers";
import { abortableDelay, withTimeout } from "./async";
import { readPreference, writePreference } from "./preferences";
import { readClipboardSettings, SETTINGS_STORAGE_KEY } from "../store/settings";
import { generateAccessCode, generateToken } from "./generators";
import { writeToClipboard, writeDeferredToClipboard } from "./clipboard";

beforeEach(installWebGlobals);
afterEach(restoreGlobals);

describe("request cancellation", () => {
  it("interrupts backoff immediately", async () => {
    const controller = new AbortController();
    const wait = abortableDelay(60_000, controller.signal);
    controller.abort();
    await assert.rejects(wait, { name: "AbortError" });
  });

  it("marks an internal timeout and clears its parent listener", async () => {
    const parent = new AbortController();
    let add = 0;
    let remove = 0;
    const originalAdd = parent.signal.addEventListener.bind(parent.signal);
    const originalRemove = parent.signal.removeEventListener.bind(parent.signal);
    parent.signal.addEventListener = (...args: Parameters<AbortSignal["addEventListener"]>) => { add++; originalAdd(...args); };
    parent.signal.removeEventListener = (...args: Parameters<AbortSignal["removeEventListener"]>) => { remove++; originalRemove(...args); };
    await assert.rejects(withTimeout((signal) => new Promise((_, reject) => {
      signal.addEventListener("abort", () => reject(new DOMException("timeout", "AbortError")), { once: true });
    }), 10, parent.signal), { timeout: true });
    assert.strictEqual(add, 1);
    assert.strictEqual(remove, 1);
  });
});

describe("settings and preferences", () => {
  it("survives denied storage reads and writes", () => {
    stubGlobal("window", { get localStorage() { throw new Error("denied"); } });
    assert.strictEqual(readPreference("locale"), null);
    assert.strictEqual(writePreference("locale", "en"), false);
    assert.deepStrictEqual(readClipboardSettings("fallback"), {
      environmentId: "fallback", persistentToken: "", tokenUpdatedAt: null, tokenLastUsedAt: null
    });
  });

  it("hydrates the saved environment without writing defaults over it", () => {
    const storage = makeStorage();
    const saved = JSON.stringify({ environmentId: "saved-env", persistentToken: " token ", tokenUpdatedAt: 100, tokenLastUsedAt: 200 });
    storage.setItem(SETTINGS_STORAGE_KEY, saved);
    stubGlobal("window", { localStorage: storage });
    assert.deepStrictEqual(readClipboardSettings("new-env"), {
      environmentId: "saved-env", persistentToken: "token", tokenUpdatedAt: 100, tokenLastUsedAt: 200
    });
    assert.strictEqual(storage.getItem(SETTINGS_STORAGE_KEY), saved);
  });

  it("sanitizes malformed settings and invalid timestamps", () => {
    const storage = makeStorage();
    stubGlobal("window", { localStorage: storage });
    for (const raw of ["null", "[1]", "broken", '{"environmentId":3,"tokenUpdatedAt":"bad"}']) {
      storage.setItem(SETTINGS_STORAGE_KEY, raw);
      assert.strictEqual(readClipboardSettings("fallback").environmentId, "fallback");
    }
    storage.setItem(SETTINGS_STORAGE_KEY, '{"persistentToken":"token","tokenUpdatedAt":-1,"tokenLastUsedAt":1.5}');
    assert.strictEqual(readClipboardSettings("fallback").tokenUpdatedAt, null);
    assert.strictEqual(readClipboardSettings("fallback").tokenLastUsedAt, null);
  });
});

describe("credentials and clipboard", () => {
  it("uses secure random bytes and rejects modulo-biased values", () => {
    let calls = 0;
    stubGlobal("crypto", { getRandomValues: (bytes: Uint8Array) => { bytes.fill(calls++ === 0 ? 255 : 0); return bytes; } });
    assert.strictEqual(generateAccessCode(), "00000");
    assert.strictEqual(calls, 2);
    assert.strictEqual(generateToken(20), "A".repeat(20));
    assert.throws(() => generateToken(0), RangeError);
  });

  it("supports browsers with clipboard write permission but no read API", async () => {
    let written = "";
    stubGlobal("navigator", { clipboard: { writeText: async (value: string) => { written = value; } } });
    assert.strictEqual(await writeToClipboard("payload"), true);
    assert.strictEqual(written, "payload");
  });

  it("cleans up a failed fallback copy and restores focus", async () => {
    let removed = false;
    let focused = false;
    class Element { focus() { focused = true; } }
    stubGlobal("HTMLElement", Element);
    stubGlobal("navigator", {});
    stubGlobal("document", {
      activeElement: new Element(),
      createElement: () => ({ style: {}, focus() {}, select() {}, remove() { removed = true; } }),
      body: { appendChild() {} },
      execCommand: () => false
    });
    assert.strictEqual(await writeToClipboard("payload"), false);
    assert.strictEqual(removed, true);
    assert.strictEqual(focused, true);
  });

  it("starts a clipboard write during user activation while awaiting server authorization", async () => {
    const value = deferred<string>();
    let invoked = false;
    let written = "";
    class Item { constructor(readonly data: Record<string, Promise<Blob>>) {} }
    stubGlobal("ClipboardItem", Item);
    stubGlobal("navigator", { clipboard: { write: async (items: Item[]) => {
      invoked = true;
      written = await (await items[0].data["text/plain"]).text();
    } } });
    const copy = writeDeferredToClipboard(value.promise);
    assert.strictEqual(invoked, true);
    value.resolve("authorized");
    assert.strictEqual(await copy, true);
    assert.strictEqual(written, "authorized");
  });

  it("does not copy content if the server denies the download claim", async () => {
    const failure = new Error("expired");
    stubGlobal("navigator", {});
    await assert.rejects(writeDeferredToClipboard(Promise.reject(failure)), { message: "expired" });
  });
});

it("handles a denied clipboard write followed by a denied server claim", async () => {
  const value = deferred<string>();
  stubGlobal("ClipboardItem", class { constructor(_data: unknown) { throw new Error("not supported"); } });
  stubGlobal("navigator", { clipboard: { write: async () => { throw new Error("denied"); } } });
  const copy = writeDeferredToClipboard(value.promise);
  const rejection = assert.rejects(copy, { message: "claim denied" });
  value.reject(new Error("claim denied"));
  await rejection;
  await new Promise((resolve) => setTimeout(resolve, 0));
});

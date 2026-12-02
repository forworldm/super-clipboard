import { afterEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import { restoreGlobals, stubGlobal } from "../../tests/helpers";
import { abortFileUpload, fetchAppConfig, fetchRemoteClip, getUploadInfo, initFileUpload, uploadChunkBytes } from "./api";

afterEach(restoreGlobals);

describe("HTTP error and upload transport", () => {
  it("preserves HTTP status and a plain-text proxy error without rereading its body", async () => {
    stubGlobal("fetch", async () => new Response("upstream unavailable", { status: 502 }));
    await assert.rejects(getUploadInfo("u"), { status: 502, message: "upstream unavailable" });
    await assert.rejects(fetchRemoteClip("clip", "env"), { status: 502, message: "upstream unavailable" });
  });

  it("handles null and empty error responses", async () => {
    stubGlobal("fetch", async () => new Response("null", { status: 410 }));
    await assert.rejects(getUploadInfo("u"), { status: 410, message: "请求失败" });
    stubGlobal("fetch", async () => new Response("", { status: 403 }));
    await assert.rejects(getUploadInfo("u"), { status: 403, message: "请求失败 (403)" });
  });

  it("retains parameter details while filtering invalid missing indices", async () => {
    stubGlobal("fetch", async () => new Response(JSON.stringify({
      detail: [{ message: "invalid" }], missing: [2, -1, 1.5, "0", 0]
    }), { status: 400 }));
    await assert.rejects(getUploadInfo("u"), {
      status: 400, message: '[{"message":"invalid"}]', missing: [2, 0]
    });
  });

  it("parses numeric and date Retry-After values with a bounded delay", async () => {
    for (const [header, min, max] of [
      ["2", 2000, 2000], ["999999", 60_000, 60_000], [new Date(Date.now() + 5000).toUTCString(), 3000, 5000]
    ] as const) {
      stubGlobal("fetch", async () => new Response("busy", { status: 429, headers: { "Retry-After": header } }));
      await assert.rejects(getUploadInfo("u"), (error: unknown) => {
        const value = error as Error & { retryAfterMs: number; status: number };
        assert.strictEqual(value.status, 429);
        assert.ok(value.retryAfterMs >= min && value.retryAfterMs <= max);
        return true;
      });
    }
  });

  it("supports a bodyless successful DELETE", async () => {
    stubGlobal("fetch", async () => new Response(null, { status: 204 }));
    await abortFileUpload("u");
  });

  it("forwards cancellation through INIT, GET, and DELETE", async () => {
    const controller = new AbortController();
    const methods: string[] = [];
    stubGlobal("fetch", async (_: string, init?: RequestInit) => {
      assert.strictEqual(init?.signal, controller.signal);
      methods.push(init?.method ?? "GET");
      return new Response("{}");
    });
    await initFileUpload({ filename: "a", fileSize: 0, environmentId: "env", expiresAt: Date.now() + 1000 }, { signal: controller.signal });
    await getUploadInfo("u", { signal: controller.signal });
    await abortFileUpload("u", { signal: controller.signal });
    assert.deepStrictEqual(methods, ["POST", "GET", "DELETE"]);
  });

  it("requests summary progress while sending the original Blob and signal", async () => {
    const blob = new Blob(["abcd"]);
    const controller = new AbortController();
    stubGlobal("fetch", async (url: string, init?: RequestInit) => {
      assert.strictEqual(url, "/api/uploads/u%2F1/chunks/2?progress=summary");
      assert.strictEqual(init?.body, blob);
      assert.strictEqual(init?.signal, controller.signal);
      return new Response('{"progress":"summary","index":2}');
    });
    await uploadChunkBytes("u/1", 2, blob, { signal: controller.signal, expectedBytes: 4 });
  });
});

it("rejects malformed config instead of leaving an unusable form or crashing a render", async () => {
  for (const value of [null, [], { captchaProvider: 123 }, { maxFileSizeBytes: -1 }]) {
    stubGlobal("fetch", async () => new Response(JSON.stringify(value)));
    await assert.rejects(fetchAppConfig(), /服务端配置格式无效/);
  }
  stubGlobal("fetch", async () => new Response("{}"));
  assert.deepStrictEqual(await fetchAppConfig(), {});
});

it("rejects malformed clip payloads before they reach rendering", async () => {
  const valid = { id: "c", type: "text", createdAt: 1, expiresAt: 2, maxDownloads: 1, downloadCount: 0, payload: { text: "ok" } };
  for (const payload of [null, { text: { bad: true } }, { file: { name: "bad" } }]) {
    stubGlobal("fetch", async () => new Response(JSON.stringify({ ...valid, payload })));
    await assert.rejects(fetchRemoteClip("c", "env"), /服务端返回的片段格式无效/);
  }
});

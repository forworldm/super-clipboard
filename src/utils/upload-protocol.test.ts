import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import { deferred, installWebGlobals, restoreGlobals, stubGlobal } from "../../tests/helpers";

import type { UploadInfoResponse } from "./api";
import {
  buildResumeKey,
  calcTotalChunks,
  classifyChunkFailure,
  classifyCompleteFailure,
  clearStoredUploadId,
  deriveChunkState,
  expectedChunkSize,
  getChunkOffset,
  getMissingIndices,
  isUnrecoverableCompleteFailure,
  normalizeIndices,
  uploadFileChunked,
  verifyChunkPayload,
  verifyChunkPlan,
  fingerprintFile,
  type ChunkedUploadOptions,
  type UploadProgress
} from "./uploads";

// ---------------------------------------------------------------------------
// The backend no longer stores one file per chunk and no longer merges: INIT
// pre-allocates ONE file (truncate(fileSize)) and every PUT writes its bytes
// into the range [index * chunkSize, +expected), with upload_chunks as the only
// progress record. These tests pin the client half of that contract.
// ---------------------------------------------------------------------------

const makeStorage = (): Storage => {
  const map = new Map<string, string>();
  return {
    get length() {
      return map.size;
    },
    clear: () => map.clear(),
    getItem: (key: string) => map.get(key) ?? null,
    key: (index: number) => [...map.keys()][index] ?? null,
    removeItem: (key: string) => void map.delete(key),
    setItem: (key: string, value: string) => void map.set(key, value)
  } as Storage;
};

let storage: Storage;

beforeEach(() => {
  installWebGlobals();
  stubGlobal("navigator", {});
  storage = makeStorage();
  stubGlobal("window", {
    setTimeout: (callback: (...args: unknown[]) => void, ms?: number) =>
      globalThis.setTimeout(callback, ms),
    clearTimeout: (id: unknown) => globalThis.clearTimeout(id as number),
    localStorage: storage
  });
});

afterEach(() => {
  restoreGlobals();
});

// ---------------------------------------------------------------------------
// Pure protocol helpers
// ---------------------------------------------------------------------------

describe("chunk plan (fileSize + chunkSize are known at init)", () => {
  it("derives total chunks and range sizes, last chunk carrying the remainder", () => {
    assert.strictEqual(calcTotalChunks(10, 4), 3);
    assert.strictEqual(calcTotalChunks(8, 4), 2);
    assert.strictEqual(calcTotalChunks(0, 4), 0);

    assert.strictEqual(getChunkOffset(0, 4), 0);
    assert.strictEqual(getChunkOffset(2, 4), 8);

    assert.strictEqual(expectedChunkSize(0, 4, 10), 4);
    assert.strictEqual(expectedChunkSize(1, 4, 10), 4);
    assert.strictEqual(expectedChunkSize(2, 4, 10), 2);
    // Exactly-divisible sizes keep the last chunk full.
    assert.strictEqual(expectedChunkSize(1, 4, 8), 4);
  });

  it("verifies a server plan against the local file", () => {
    assert.strictEqual(verifyChunkPlan({ fileSize: 10, chunkSize: 4, totalChunks: 3 }), null);
    assert.strictEqual(verifyChunkPlan({ fileSize: 0, chunkSize: 4, totalChunks: 0 }), null);
    assert.match(verifyChunkPlan({ fileSize: 10, chunkSize: 4, totalChunks: 4 }), /分片数量与文件大小不一致/);
    assert.match(verifyChunkPlan({ fileSize: 10, chunkSize: 0, totalChunks: 3 }), /分片大小无效/);
    assert.match(verifyChunkPlan({ fileSize: 0, chunkSize: 4, totalChunks: 1 }), /分片计划与文件大小不一致/);
  });

  it("mirrors the server size contract locally (same wording as the 400 answer)", () => {
    assert.strictEqual(verifyChunkPayload(0, 4, 4, 10), null);
    assert.strictEqual(verifyChunkPayload(2, 2, 4, 10), null);
    assert.strictEqual(verifyChunkPayload(0, 3, 4, 10), "分片大小不匹配：第 0 块应为 4 字节，实际 3 字节");
    assert.strictEqual(verifyChunkPayload(2, 4, 4, 10), "分片大小不匹配：第 2 块应为 2 字节，实际 4 字节");
  });

  it("recomputes the missing set from server-reported progress", () => {
    assert.deepStrictEqual(getMissingIndices(4, [0, 2]), [1, 3]);
    assert.deepStrictEqual(getMissingIndices(0, []), []);
  });

  it("normalises (dedupes, sorts, bounds) chunk index lists", () => {
    assert.deepStrictEqual(normalizeIndices([2, 0, 2, -1, 1.5, "x"], 3), [0, 2]);
    assert.deepStrictEqual(normalizeIndices([3, 4], 3), []);
    assert.deepStrictEqual(normalizeIndices(undefined), []);
  });

  it("projects GET /uploads/{id} into received/missing (DB is the source of truth)", () => {
    const info = {
      uploadId: "u1",
      filename: "a.bin",
      fileSize: 10,
      mimeType: "application/octet-stream",
      chunkSize: 4,
      totalChunks: 3,
      receivedChunks: [0, 2],
      receivedCount: 2,
      missingChunks: [1],
      status: "active",
      createdAt: 1,
      updatedAt: 2,
      expiresAt: 3
    } satisfies UploadInfoResponse;
    assert.deepStrictEqual(deriveChunkState(info), { received: [0, 2], missing: [1] });

    // A replay answer may omit missingChunks: recompute instead of trusting [].
    assert.deepStrictEqual(deriveChunkState({ ...info, missingChunks: [] }).missing, [1]);
    assert.deepStrictEqual(deriveChunkState({ ...info, receivedChunks: [0, 1, 2], missingChunks: [] }).missing, []);
  });

  it("keys the resume slot by access mode (params are frozen at init)", () => {
    const base = {
      environmentId: "env",
      filename: "a.bin",
      fileSize: 10,
      lastModified: 1
    };
    assert.strictEqual(buildResumeKey(base), buildResumeKey({ ...base }));
    assert.notStrictEqual(buildResumeKey({ ...base, accessCode: "12345" }), buildResumeKey({ ...base, accessToken: "abcdefg" }));
  });
});

describe("failure classification", () => {
  const httpError = (status?: number, missing?: number[]): Error => {
    const error = new Error("boom") as Error & { status?: number; missing?: number[] };
    if (status !== undefined) error.status = status;
    if (missing) error.missing = missing;
    return error;
  };

  it("classifies chunk PUT answers", () => {
    assert.strictEqual(classifyChunkFailure(httpError(409, [0, 1])), "reset");
    assert.strictEqual(classifyChunkFailure(httpError(409)), "session");
    assert.strictEqual(classifyChunkFailure(httpError(404)), "gone");
    assert.strictEqual(classifyChunkFailure(httpError(410)), "gone");
    assert.strictEqual(classifyChunkFailure(httpError(400)), "fatal");
    assert.strictEqual(classifyChunkFailure(httpError(413)), "fatal");
    assert.strictEqual(classifyChunkFailure(httpError(422)), "fatal");
    assert.strictEqual(classifyChunkFailure(httpError(429)), "retryable");
    assert.strictEqual(classifyChunkFailure(httpError(500)), "retryable");
    // Typed storage guards (quota / session cap / disk watermark) answer 507.
    assert.strictEqual(classifyChunkFailure(httpError(507)), "retryable");
    assert.strictEqual(classifyChunkFailure(new TypeError("Failed to fetch")), "retryable");
  });

  it("classifies complete answers (no merge step ever fails here)", () => {
    assert.strictEqual(classifyCompleteFailure(httpError(400, [2])), "missing");
    assert.strictEqual(classifyCompleteFailure(httpError(409)), "conflict");
    assert.strictEqual(classifyCompleteFailure(httpError(400)), "unrecoverable");
    assert.strictEqual(classifyCompleteFailure(httpError(403, [1])), "unrecoverable");
    assert.strictEqual(classifyCompleteFailure(httpError(410)), "gone");
    assert.strictEqual(classifyCompleteFailure(httpError(507)), "retryable");

    assert.strictEqual(isUnrecoverableCompleteFailure(httpError(400)), true);
    assert.strictEqual(isUnrecoverableCompleteFailure(httpError(410)), true);
    // A missing-chunk answer and a 409 conflict stay resumable.
    assert.strictEqual(isUnrecoverableCompleteFailure(httpError(400, [1])), false);
    assert.strictEqual(isUnrecoverableCompleteFailure(httpError(409)), false);
  });
});

// ---------------------------------------------------------------------------
// uploadFileChunked against a fake server that implements the NEW protocol
// ---------------------------------------------------------------------------

type ScriptedFailure = { status: number; detail: string; missing?: number[]; markCompleted?: boolean };

type FakeSession = {
  id: string;
  environmentId: string;
  requestId: string;
  filename: string;
  fileSize: number;
  chunkSize: number;
  totalChunks: number;
  status: "active" | "completed";
  received: Set<number>;
  bytes: Uint8Array;
  clipId: string;
};

class FakeServer {
  readonly chunkSize: number;
  readonly sessions = new Map<string, FakeSession>();
  readonly puts: Array<{ index: number; bytes: number }> = [];
  readonly initStatuses: number[] = [];
  readonly initBodies: Array<Record<string, unknown>> = [];
  readonly progressModes: string[] = [];
  chunkFailures = new Map<number, ScriptedFailure[]>();
  completeFailures: ScriptedFailure[] = [];

  constructor(chunkSize = 8) {
    this.chunkSize = chunkSize;
  }

  initCount = 0;
  completeCount = 0;
  deleteCount = 0;

  private clipOf(session: FakeSession): Record<string, unknown> {
    return {
      id: session.clipId,
      type: "file",
      createdAt: 1,
      expiresAt: 2,
      maxDownloads: 10,
      downloadCount: 0,
      accessCode: null,
      accessToken: null,
      payload: {
        text: null,
        file: {
          name: session.filename,
          size: session.fileSize,
          type: "application/octet-stream",
          downloadUrl: `http://localhost/api/clips/${session.clipId}/file`
        }
      },
      directUrl: null
    };
  }

  private infoOf(session: FakeSession): UploadInfoResponse {
    const received = [...session.received].sort((a, b) => a - b);
    const missing = getMissingIndices(session.totalChunks, received);
    return {
      uploadId: session.id,
      filename: session.filename,
      fileSize: session.fileSize,
      mimeType: "application/octet-stream",
      chunkSize: session.chunkSize,
      totalChunks: session.totalChunks,
      receivedChunks: received,
      receivedCount: received.length,
      missingChunks: missing,
      status: session.status,
      createdAt: 1,
      updatedAt: 2,
      expiresAt: Date.now() + 60_000
    };
  }

  private json(payload: unknown, status: number): Response {
    return new Response(JSON.stringify(payload), {
      status,
      headers: { "Content-Type": "application/json" }
    });
  }

  handle = async (input: string, init?: RequestInit): Promise<Response> => {
    const url = new URL(input, "http://localhost");
    const method = (init?.method ?? "GET").toUpperCase();
    const path = url.pathname;

    if (path === "/api/uploads/init" && method === "POST") {
      this.initCount += 1;
      const body = JSON.parse(String(init?.body)) as {
        filename: string;
        fileSize: number;
        environmentId: string;
        requestId: string;
      };
      this.initBodies.push({ ...body });
      const scripted = this.initStatuses.shift();
      if (scripted) {
        return this.json({ detail: "上一个上传会话仍在处理中，请稍后重试" }, scripted);
      }
      const previous = [...this.sessions.values()].find((session) =>
        session.environmentId === body.environmentId && session.requestId === body.requestId);
      if (previous) return this.json(this.infoOf(previous), 200);
      const id = `upload-${this.initCount}`;
      const session: FakeSession = {
        id,
        environmentId: body.environmentId,
        requestId: body.requestId,
        filename: body.filename,
        fileSize: body.fileSize,
        chunkSize: this.chunkSize,
        totalChunks: body.fileSize === 0 ? 0 : Math.ceil(body.fileSize / this.chunkSize),
        status: "active",
        received: new Set(),
        bytes: new Uint8Array(body.fileSize),
        clipId: `clip-${this.initCount}`
      };
      this.sessions.set(id, session);
      return this.json(
        {
          uploadId: id,
          chunkSize: session.chunkSize,
          totalChunks: session.totalChunks,
          fileSize: session.fileSize,
          filename: session.filename,
          mimeType: "application/octet-stream",
          expiresAt: Date.now() + 60_000,
          status: "active",
          receivedChunks: []
        },
        201
      );
    }

    const chunkMatch = /^\/api\/uploads\/([^/]+)\/chunks\/(\d+)$/.exec(path);
    if (chunkMatch && method === "PUT") {
      const session = this.sessions.get(chunkMatch[1]);
      if (!session) return this.json({ detail: "上传会话不存在" }, 404);
      // A completed/completing session refuses further chunk writes.
      if (session.status === "completed") {
        return this.json({ detail: "上传已完成" }, 409);
      }
      this.progressModes.push(url.searchParams.get("progress") ?? "full");
      const index = Number.parseInt(chunkMatch[2], 10);
      const expected = Math.min(
        session.chunkSize,
        session.fileSize - index * session.chunkSize
      );
      const payload = new Uint8Array(await (init?.body as Blob).arrayBuffer());
      this.puts.push({ index, bytes: payload.length });

      const scripted = this.chunkFailures.get(index)?.shift();
      if (scripted) {
        if (scripted.markCompleted) session.status = "completed";
        return this.json(
          { detail: scripted.detail, ...(scripted.missing ? { missing: scripted.missing } : {}) },
          scripted.status
        );
      }

      // The server's size contract: every chunk but the last is exactly
      // chunkSize bytes; anything else is a parameter error.
      if (payload.length !== expected) {
        return this.json(
          {
            detail: `分片大小不匹配：第 ${index} 块应为 ${expected} 字节，实际声明 ${payload.length} 字节`
          },
          400
        );
      }

      session.bytes.set(payload, index * session.chunkSize);
      session.received.add(index);
      const received = [...session.received].sort((a, b) => a - b);
      return this.json(
        {
          uploadId: session.id,
          index,
          receivedCount: received.length,
          totalChunks: session.totalChunks,
          ...(url.searchParams.get("progress") === "summary"
            ? { progress: "summary" } : { receivedChunks: received }),
          complete: received.length >= session.totalChunks
        },
        200
      );
    }

    if (/^\/api\/uploads\/[^/]+$/.test(path) && method === "GET") {
      const session = this.sessions.get(path.split("/").pop() as string);
      if (!session) return this.json({ detail: "上传会话不存在" }, 404);
      return this.json(this.infoOf(session), 200);
    }

    if (/^\/api\/uploads\/[^/]+$/.test(path) && method === "DELETE") {
      this.deleteCount += 1;
      const id = path.split("/").pop() as string;
      if (this.sessions.get(id)?.status === "completed") return this.json({ detail: "already completed" }, 409);
      this.sessions.delete(id);
      return this.json({ ok: true }, 200);
    }

    if (/^\/api\/uploads\/[^/]+\/complete$/.test(path) && method === "POST") {
      const id = path.split("/")[3];
      const session = this.sessions.get(id);
      if (!session) return this.json({ detail: "上传会话不存在" }, 404);
      this.completeCount += 1;

      if (session.status === "completed") {
        // Idempotent replay of the clip created by the first complete.
        return this.json(this.clipOf(session), 200);
      }
      const scripted = this.completeFailures.shift();
      if (scripted) {
        return this.json(
          { detail: scripted.detail, ...(scripted.missing ? { missing: scripted.missing } : {}) },
          scripted.status
        );
      }
      const missing = getMissingIndices(session.totalChunks, [...session.received]);
      if (missing.length > 0) {
        return this.json({ detail: "分片缺失，请续传后重试", missing }, 400);
      }
      session.status = "completed";
      return this.json(this.clipOf(session), 201);
    }

    return this.json({ detail: `unexpected ${method} ${path}` }, 500);
  };
}

const makeBytes = (size: number): Uint8Array => {
  const bytes = new Uint8Array(new ArrayBuffer(size));
  for (let i = 0; i < size; i += 1) bytes[i] = i % 251;
  return bytes;
};

const makeFile = (size: number, name = "demo.bin"): File =>
  new File([makeBytes(size)], name, { type: "application/octet-stream" });

const runUpload = async (
  server: FakeServer,
  file: File,
  options: { progress?: UploadProgress[]; onProgress?: (p: UploadProgress) => void } = {}
) => {
  stubGlobal("fetch", (input: string, init?: RequestInit) => server.handle(input, init));
  return uploadFileChunked({
    file,
    filename: file.name,
    clip: { environmentId: "env-1", expiresAt: Date.now() + 3600_000 },
    onProgress: (progress) => {
      options.progress?.push({ ...progress });
      options.onProgress?.(progress);
    }
  });
};

describe("uploadFileChunked (pre-allocated single file, DB-owned progress)", () => {
  it("writes every range in place with exact sizes and completes without any merge", async () => {
    const server = new FakeServer(8);
    const file = makeFile(20);
    const progress: UploadProgress[] = [];

    const clip = await runUpload(server, file, { progress });

    assert.strictEqual(server.initCount, 1);
    assert.strictEqual(server.completeCount, 1);
    // 20 bytes / 8 = chunks 0,1 (8 bytes) + chunk 2 (4 bytes, the remainder).
    assert.deepStrictEqual(server.puts.map((put) => put.index).sort((a, b) => a - b), [0, 1, 2]);
    assert.deepStrictEqual(server.puts.map((put) => put.bytes).sort((a, b) => a - b), [4, 8, 8]);

    const session = [...server.sessions.values()][0];
    assert.strictEqual(Buffer.from(session.bytes).equals(Buffer.from(makeBytes(20))), true);
    assert.strictEqual(clip.id, "clip-1");
    assert.strictEqual(clip.type, "file");

    // The client never announces a merge/assembly phase any more.
    const statuses = progress.map((entry) => entry.status);
    assert.ok((statuses).includes("finalizing"));
    assert.ok(!(statuses).includes("assembling"));
    assert.strictEqual(statuses.at(-1), "completed");
  });

  it("fails fast (no retry storm) when the server refuses a chunk size", async () => {
    const server = new FakeServer(8);
    server.chunkFailures.set(1, [
      { status: 400, detail: "分片大小不匹配：第 1 块应为 8 字节，实际声明 7 字节" }
    ]);
    const progress: UploadProgress[] = [];

    await assert.rejects(runUpload(server, makeFile(20), { progress }), {
      status: 400
    });
    assert.strictEqual(progress.at(-1)?.status, "failed");
    // A parameter error is not retried: exactly one PUT for that index.
    assert.strictEqual((server.puts.filter((put) => put.index === 1)).length, 1);
    assert.strictEqual(server.completeCount, 0);
  });

  it("re-sends exactly the ranges named by a 409 reset and finishes in the same session", async () => {
    const server = new FakeServer(8);
    server.chunkFailures.set(0, [
      { status: 409, detail: "上传文件已丢失，请重新上传全部分片", missing: [0, 1, 2] }
    ]);
    const progress: UploadProgress[] = [];

    const clip = await runUpload(server, makeFile(20), { progress });

    // Same session, no re-init.
    assert.strictEqual(server.initCount, 1);
    assert.strictEqual(server.completeCount, 1);
    assert.strictEqual(clip.id, "clip-1");
    // In-flight siblings are drained before recovery; each required range
    // is acknowledged again, without relying on request scheduling order.
    const session = [...server.sessions.values()][0];
    assert.deepStrictEqual([...session.received].sort(), [0, 1, 2]);
    assert.strictEqual(server.puts.filter((put) => put.index === 0).length, 2);
    assert.ok((progress.map((entry) => entry.status)).includes("restarting"));
  });

  it("jumps straight to complete when a PUT reports the session already completed", async () => {
    const server = new FakeServer(8);
    server.chunkFailures.set(1, [
      { status: 409, detail: "上传已完成", markCompleted: true }
    ]);
    const progress: UploadProgress[] = [];

    const clip = await runUpload(server, makeFile(20), { progress });

    // Progress was proven finished by the probe; complete replays the clip.
    assert.strictEqual(server.completeCount, 1);
    assert.strictEqual(clip.id, "clip-1");
    assert.strictEqual(progress.at(-1)?.status, "completed");
    // No re-init and no reset round: the probe proved the DB says "done".
    assert.strictEqual(server.initCount, 1);
    assert.strictEqual(server.deleteCount, 0);
  });

  it("re-uploads only the ranges COMPLETE reports missing, then completes", async () => {
    const server = new FakeServer(8);
    server.completeFailures.push({
      status: 400,
      detail: "分片缺失，请续传后重试",
      missing: [2]
    });

    const clip = await runUpload(server, makeFile(20));

    assert.strictEqual(server.completeCount, 2);
    assert.strictEqual((server.puts.filter((put) => put.index === 2)).length, 2);
    assert.strictEqual(clip.id, "clip-1");
  });

  it("rethinks a 409 from COMPLETE as a retry (no assembly, session stays resumable)", async () => {
    const server = new FakeServer(8);
    server.completeFailures.push({ status: 409, detail: "上传正在完成，请稍后查询" });

    const clip = await runUpload(server, makeFile(20));

    assert.strictEqual(server.completeCount, 2);
    assert.strictEqual(server.deleteCount, 0);
    assert.strictEqual(clip.id, "clip-1");
  });

  it("drops the session (and its pre-allocated file) when COMPLETE answers 410", async () => {
    const server = new FakeServer(8);
    server.completeFailures.push({ status: 410, detail: "上传会话已过期，请重新上传" });

    await assert.rejects(runUpload(server, makeFile(20)), { status: 410 });
    assert.strictEqual(server.deleteCount, 1);
    assert.strictEqual(([...server.sessions.keys()]).length, 0);
  });

  it("retries INIT when the idempotency key is still held (409)", async () => {
    const server = new FakeServer(8);
    server.initStatuses.push(409);

    const clip = await runUpload(server, makeFile(12));

    assert.strictEqual(server.initCount, 2);
    assert.strictEqual(clip.id, "clip-2");
  });

  it("sends an empty file straight to complete (nothing to upload)", async () => {
    const server = new FakeServer(8);

    const clip = await runUpload(server, makeFile(0, "empty.bin"));

    assert.strictEqual((server.puts).length, 0);
    assert.strictEqual(server.completeCount, 1);
    assert.strictEqual(clip.id, "clip-1");
  });

  it("keeps the resume slot after a parameter error so a later retry can continue", async () => {
    const server = new FakeServer(8);
    const file = makeFile(20);
    server.chunkFailures.set(1, [{ status: 400, detail: "分片大小不匹配" }]);

    await assert.rejects(runUpload(server, file), { status: 400 });
    // Still resumable: only a 400/410 from COMPLETE drops the slot.
    assert.strictEqual(storage.length, 1);
    const storedKey = storage.key(0) as string;
    assert.ok(storedKey.startsWith("super-clipboard::upload:v2:"));
    clearStoredUploadId(storedKey);
    assert.strictEqual(storage.getItem(storedKey), null);
  });
});

describe("upload progress model", () => {
  it("never exposes an assembling/merging state", async () => {
    const server = new FakeServer(4);
    const progress: UploadProgress[] = [];
    await runUpload(server, makeFile(10), { progress });
    const serialised = JSON.stringify(progress);
    assert.ok(!(serialised).includes("assembling"));
    assert.ok((serialised).includes("finalizing"));
  });

  it("reports server-owned progress (chunks + bytes) while streaming", async () => {
    const server = new FakeServer(8);
    const progress: UploadProgress[] = [];
    await runUpload(server, makeFile(20), { progress });
    const uploading = progress.filter((entry) => entry.status === "uploading");
    assert.ok((uploading.length) > 0);
    assert.strictEqual(uploading.at(-1)?.uploadedChunks, 3);
    assert.strictEqual(uploading.at(-1)?.uploadedBytes, 20);
    assert.strictEqual(uploading.at(-1)?.percent, 100);
  });
});

const clientOptions = (file: File, overrides: Partial<ChunkedUploadOptions> = {}): ChunkedUploadOptions => ({
  file,
  clip: { environmentId: "env-1", expiresAt: Date.now() + 3600_000 },
  expiryDurationMs: 3600_000,
  ...overrides
});
const abortPending = (signal?: AbortSignal | null): Promise<never> => new Promise((_, reject) => {
  const abort = () => reject(new DOMException("cancelled", "AbortError"));
  if (signal?.aborted) abort();
  else signal?.addEventListener("abort", abort, { once: true });
});

describe("upload recovery and cancellation regressions", () => {
  it("rejects an already cancelled operation before sending INIT", async () => {
    let requests = 0;
    stubGlobal("fetch", () => { requests++; throw new Error("unexpected fetch"); });
    const controller = new AbortController();
    controller.abort();
    await assert.rejects(uploadFileChunked(clientOptions(makeFile(1), { signal: controller.signal })), { name: "AbortError" });
    assert.strictEqual(requests, 0);
    assert.strictEqual(storage.length, 0);
  });

  it("cancels INIT and retains its pending idempotency key when the server outcome is unknown", async () => {
    const started = deferred<void>();
    stubGlobal("fetch", (_: string, init?: RequestInit) => {
      started.resolve();
      assert.ok(init?.signal);
      return abortPending(init?.signal);
    });
    const controller = new AbortController();
    const promise = uploadFileChunked(clientOptions(makeFile(4), { signal: controller.signal }));
    const rejection = assert.rejects(promise, { name: "AbortError" });
    await started.promise;
    controller.abort();
    await rejection;
    const record = JSON.parse(storage.getItem(storage.key(0) as string) as string);
    assert.strictEqual(record.uploadId, null);
    assert.ok(record.requestId);
  });

  it("deletes a known session when cancelled immediately after INIT", async () => {
    const server = new FakeServer(4);
    stubGlobal("fetch", server.handle);
    const controller = new AbortController();
    const statuses: string[] = [];
    await assert.rejects(uploadFileChunked(clientOptions(makeFile(8), {
      signal: controller.signal,
      onProgress: (p) => { statuses.push(p.status); if (p.uploadId) controller.abort(); }
    })), { name: "AbortError" });
    assert.strictEqual(server.deleteCount, 1);
    assert.strictEqual(server.puts.length, 0);
    assert.strictEqual(storage.length, 0);
    assert.strictEqual(statuses.at(-1), "cancelled");
  });

  it("cancels a retry delay without making another PUT", async () => {
    const server = new FakeServer(4);
    server.chunkFailures.set(0, [{ status: 429, detail: "busy" }]);
    stubGlobal("fetch", server.handle);
    const controller = new AbortController();
    await assert.rejects(uploadFileChunked(clientOptions(makeFile(4), {
      signal: controller.signal,
      onProgress: (p) => { if (p.status === "retrying") controller.abort(); }
    })), { name: "AbortError" });
    assert.strictEqual(server.puts.length, 1);
    assert.strictEqual(server.deleteCount, 1);
    assert.strictEqual(storage.length, 0);
  });

  it("aborts and drains sibling requests before exposing a fatal failure", async () => {
    const server = new FakeServer(4);
    const siblingStarted = deferred<void>();
    let drained = false;
    stubGlobal("fetch", async (url: string, init?: RequestInit) => {
      if (url.includes("/chunks/0")) {
        await siblingStarted.promise;
        return new Response(JSON.stringify({ detail: "bad chunk" }), { status: 400 });
      }
      if (url.includes("/chunks/1")) {
        siblingStarted.resolve();
        try { return await abortPending(init?.signal); }
        finally { drained = true; }
      }
      return server.handle(url, init);
    });
    await assert.rejects(uploadFileChunked(clientOptions(makeFile(16), { concurrency: 2 })), { status: 400 });
    assert.strictEqual(drained, true);
    assert.strictEqual(server.completeCount, 0);
  });

  it("times out a stalled chunk while retaining resume state", async () => {
    const server = new FakeServer(4);
    stubGlobal("fetch", (url: string, init?: RequestInit) => url.includes("/chunks/")
      ? abortPending(init?.signal) : server.handle(url, init));
    await assert.rejects(uploadFileChunked(clientOptions(makeFile(4), {
      chunkTimeoutMs: 20, maxRetries: 0
    })), { timeout: true });
    assert.strictEqual(storage.length, 1);
    assert.strictEqual(server.deleteCount, 0);
  });

  it("persists the key before INIT and replays it after a lost response", async () => {
    const server = new FakeServer(4);
    let lost = false;
    stubGlobal("fetch", async (url: string, init?: RequestInit) => {
      if (url.endsWith("/init")) {
        const body = JSON.parse(String(init?.body));
        const record = JSON.parse(storage.getItem(storage.key(0) as string) as string);
        assert.strictEqual(record.requestId, body.requestId);
        const response = await server.handle(url, init);
        if (!lost) { lost = true; throw new TypeError("Failed to fetch"); }
        return response;
      }
      return server.handle(url, init);
    });
    const result = await uploadFileChunked(clientOptions(makeFile(8), { maxRetries: 1 }));
    assert.strictEqual(result.id, "clip-1");
    assert.strictEqual(server.initCount, 2);
    assert.strictEqual(server.sessions.size, 1);
    assert.strictEqual(server.initBodies[0].requestId, server.initBodies[1].requestId);
  });

  it("retries a pending INIT on a later attempt using the original expiry", async () => {
    const server = new FakeServer(4);
    let loseResponse = true;
    stubGlobal("fetch", async (url: string, init?: RequestInit) => {
      const response = await server.handle(url, init);
      if (url.endsWith("/init") && loseResponse) {
        loseResponse = false;
        throw new TypeError("Failed to fetch");
      }
      return response;
    });
    const file = makeFile(8);
    const first = clientOptions(file, { maxRetries: 0 });
    await assert.rejects(uploadFileChunked(first), /Failed to fetch/);
    const second = clientOptions(file, { clip: { ...first.clip, expiresAt: first.clip.expiresAt + 60_000 } });
    const result = await uploadFileChunked(second);
    assert.strictEqual(result.id, "clip-1");
    assert.strictEqual(server.sessions.size, 1);
    assert.strictEqual(server.initBodies[1].expiresAt, first.clip.expiresAt);
  });

  it("resumes acknowledged ranges without resetting the frozen session", async () => {
    const server = new FakeServer(4);
    server.chunkFailures.set(1, [{ status: 400, detail: "bad chunk" }]);
    stubGlobal("fetch", server.handle);
    const file = makeFile(12);
    await assert.rejects(uploadFileChunked(clientOptions(file, { concurrency: 1 })), { status: 400 });
    const result = await uploadFileChunked(clientOptions(file, { concurrency: 1 }));
    assert.strictEqual(result.id, "clip-1");
    assert.strictEqual(server.initCount, 1);
    assert.strictEqual(server.puts.filter((p) => p.index === 0).length, 1);
    assert.strictEqual(server.puts.filter((p) => p.index === 1).length, 2);
    assert.ok(server.progressModes.every((mode) => mode === "summary"));
  });

  it("starts a fresh session after GET proves the old session is gone", async () => {
    const server = new FakeServer(4);
    server.chunkFailures.set(0, [{ status: 400, detail: "bad chunk" }]);
    stubGlobal("fetch", server.handle);
    const file = makeFile(8);
    await assert.rejects(uploadFileChunked(clientOptions(file, { concurrency: 1 })), { status: 400 });
    server.sessions.clear();
    const result = await uploadFileChunked(clientOptions(file));
    assert.strictEqual(result.id, "clip-2");
    assert.notStrictEqual(server.initBodies[0].requestId, server.initBodies[1].requestId);
  });

  it("does not combine files with equal metadata but different bytes", async () => {
    const server = new FakeServer(4);
    server.chunkFailures.set(1, [{ status: 400, detail: "bad chunk" }]);
    stubGlobal("fetch", server.handle);
    const first = new File([new Uint8Array(8)], "same.bin", { lastModified: 1 });
    const second = new File([new Uint8Array(8).fill(42)], "same.bin", { lastModified: 1 });
    await assert.rejects(uploadFileChunked(clientOptions(first, { concurrency: 1 })), { status: 400 });
    const result = await uploadFileChunked(clientOptions(second));
    assert.strictEqual(result.id, "clip-2");
    assert.deepStrictEqual(server.sessions.get("upload-2")?.bytes, new Uint8Array(8).fill(42));
  });

  it("replays a completed INIT even when it contains no receipt list", async () => {
    const server = new FakeServer(4);
    let first = true;
    stubGlobal("fetch", async (url: string, init?: RequestInit) => {
      const response = await server.handle(url, init);
      if (url.endsWith("/init") && first) {
        first = false;
        for (const session of server.sessions.values()) session.status = "completed";
        throw new TypeError("lost INIT response");
      }
      return response;
    });
    const result = await uploadFileChunked(clientOptions(makeFile(8), { maxRetries: 1 }));
    assert.strictEqual(result.id, "clip-1");
    assert.strictEqual(server.puts.length, 0);
    assert.strictEqual(server.completeCount, 1);
  });

  it("replays COMPLETE after its successful response is lost", async () => {
    const server = new FakeServer(4);
    let first = true;
    stubGlobal("fetch", async (url: string, init?: RequestInit) => {
      const response = await server.handle(url, init);
      if (url.endsWith("/complete") && first) { first = false; throw new TypeError("lost response"); }
      return response;
    });
    const result = await uploadFileChunked(clientOptions(makeFile(4)));
    assert.strictEqual(result.id, "clip-1");
    assert.strictEqual(server.completeCount, 2);
    assert.strictEqual(server.sessions.size, 1);
  });

  it("keeps INIT idempotent when storage writes fail but reads still work", async () => {
    stubGlobal("window", { localStorage: { ...makeStorage(), getItem: () => null, setItem: () => { throw new Error("quota"); } } });
    const server = new FakeServer(4);
    let first = true;
    stubGlobal("fetch", async (url: string, init?: RequestInit) => {
      const response = await server.handle(url, init);
      if (url.endsWith("/init") && first) { first = false; throw new TypeError("lost response"); }
      return response;
    });
    const file = makeFile(4, "quota.bin");
    await assert.rejects(uploadFileChunked(clientOptions(file, { maxRetries: 0 })), /lost response/);
    const result = await uploadFileChunked(clientOptions(file));
    assert.strictEqual(result.id, "clip-1");
    assert.strictEqual(server.sessions.size, 1);
  });

  it("honors Retry-After on a rate limited PUT", async () => {
    const originalTimer = globalThis.setTimeout;
    const delays: number[] = [];
    stubGlobal("setTimeout", (callback: (...args: unknown[]) => void, ms: number, ...args: unknown[]) => {
      if (ms === 2000) { delays.push(ms); return originalTimer(callback, 0, ...args); }
      return originalTimer(callback, ms, ...args);
    });
    const server = new FakeServer(4);
    let first = true;
    stubGlobal("fetch", (url: string, init?: RequestInit) => {
      if (url.includes("/chunks/") && first) {
        first = false;
        return Promise.resolve(new Response('{"detail":"busy"}', { status: 429, headers: { "Retry-After": "2" } }));
      }
      return server.handle(url, init);
    });
    await uploadFileChunked(clientOptions(makeFile(4)));
    assert.deepStrictEqual(delays, [2000]);
  });

  it("caps requested parallelism at four workers", async () => {
    const server = new FakeServer(4);
    const gate = deferred<void>();
    let active = 0;
    let peak = 0;
    stubGlobal("fetch", async (url: string, init?: RequestInit) => {
      if (!url.includes("/chunks/")) return server.handle(url, init);
      active++;
      peak = Math.max(peak, active);
      if (active === 4) gate.resolve();
      try { await gate.promise; return await server.handle(url, init); }
      finally { active--; }
    });
    await uploadFileChunked(clientOptions(makeFile(80), { concurrency: 100 }));
    assert.strictEqual(peak, 4);
    assert.strictEqual(server.puts.length, 20);
  });

  it("rejects invalid worker configuration instead of entering an empty-worker loop", async () => {
    let requests = 0;
    stubGlobal("fetch", () => { requests++; throw new Error("unexpected request"); });
    for (const concurrency of [0, NaN, Infinity, 1.5]) {
      await assert.rejects(uploadFileChunked(clientOptions(makeFile(1), { concurrency })), { status: 400 });
    }
    assert.strictEqual(requests, 0);
  });

  it("rejects malformed acknowledgements before COMPLETE", async () => {
    const server = new FakeServer(4);
    stubGlobal("fetch", async (url: string, init?: RequestInit) => {
      const response = await server.handle(url, init);
      if (!url.includes("/chunks/")) return response;
      return new Response(JSON.stringify({ ...await response.json(), index: 999 }));
    });
    await assert.rejects(uploadFileChunked(clientOptions(makeFile(4))), { status: 400 });
    assert.strictEqual(server.completeCount, 0);
  });

  it("keys frozen access credentials, limits, expiry policy, and delimiters unambiguously", () => {
    const base = { environmentId: "env", filename: "a", fileSize: 1, lastModified: 1, accessToken: "token-a", maxDownloads: 1, expiresAt: 1000 };
    const key = buildResumeKey(base);
    assert.notStrictEqual(key, buildResumeKey({ ...base, accessToken: "token-b" }));
    assert.notStrictEqual(key, buildResumeKey({ ...base, maxDownloads: 2 }));
    assert.notStrictEqual(key, buildResumeKey({ ...base, expiresAt: 2000 }));
    assert.notStrictEqual(buildResumeKey({ ...base, environmentId: "env::a", filename: "b" }), buildResumeKey({ ...base, environmentId: "env", filename: "a::b" }));
  });

  it("restricts resume to the exact File object when content hashing is unavailable", async () => {
    stubGlobal("crypto", undefined);
    const first = new File(["a"], "a", { lastModified: 1 });
    const second = new File(["a"], "a", { lastModified: 1 });
    assert.strictEqual(await fingerprintFile(first), await fingerprintFile(first));
    assert.notStrictEqual(await fingerprintFile(first), await fingerprintFile(second));
  });
});

it("retains replay state and reports uncertainty when COMPLETE wins cancellation", async () => {
  const server = new FakeServer(4);
  const completing = deferred<void>();
  let first = true;
  stubGlobal("fetch", async (url: string, init?: RequestInit) => {
    const response = await server.handle(url, init);
    if (url.endsWith("/complete") && first) {
      first = false;
      completing.resolve();
      return abortPending(init?.signal);
    }
    return response;
  });
  const file = makeFile(4);
  const controller = new AbortController();
  const pending = uploadFileChunked(clientOptions(file, { signal: controller.signal }));
  const rejection = assert.rejects(pending, { name: "AbortError", completionUncertain: true });
  await completing.promise;
  controller.abort();
  await rejection;
  assert.strictEqual(storage.length, 1);
  const result = await uploadFileChunked(clientOptions(file));
  assert.strictEqual(result.id, "clip-1");
  assert.strictEqual(server.puts.length, 1);
  assert.strictEqual(storage.length, 0);
});

it("does not persist unverifiable file identities when Web Crypto is unavailable", async () => {
  stubGlobal("crypto", undefined);
  const server = new FakeServer(4);
  server.chunkFailures.set(0, [{ status: 400, detail: "bad chunk" }]);
  stubGlobal("fetch", server.handle);
  const file = makeFile(4, "no-crypto.bin");
  await assert.rejects(uploadFileChunked(clientOptions(file)), { status: 400 });
  assert.strictEqual(storage.length, 0);
  const result = await uploadFileChunked(clientOptions(file));
  assert.strictEqual(result.id, "clip-1");
  assert.strictEqual(server.initCount, 1);
});

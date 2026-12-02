import {
  abortFileUpload,
  asUploadHttpError,
  completeUpload,
  getUploadInfo,
  initFileUpload,
  uploadChunkBytes,
  type UploadClipParams,
  type UploadHttpError,
  type UploadInfoResponse
} from "./api";
import type { RemoteClip } from "../types/clipboard";
import { abortableDelay, throwIfAborted, withTimeout } from "./async";

// ---------------------------------------------------------------------------
// Client half of the CURRENT server protocol.
//
// The server (go-backend) no longer keeps one file per chunk and no longer
// merges anything: INIT knows fileSize + chunkSize, so it pre-allocates ONE
// file at its final path with truncate(fileSize) and every PUT writes its bytes
// directly into the range [index * chunkSize, +chunkSize) with WriteAt. The
// upload_chunks table is the only source of truth for progress, which means:
//
//   * every chunk but the last one MUST carry exactly `chunkSize` bytes -- any
//     other payload is refused with a parameter error (400/413). The client
//     mirrors that contract locally (verifyChunkPayload) and never sends a
//     range the server would have to reject;
//   * COMPLETE has nothing to assemble: no "assembling"/merge phase exists any
//     more, so the progress model only has
//     initializing -> (resuming) -> uploading -> retrying -> finalizing.
//   * progress is resumable from the DB alone: GET /uploads/{id} (and a
//     replayed INIT) answer with receivedChunks/missingChunks, and a lost or
//     resized container answers 409 + `missing` (all ranges to re-send).
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Pure helpers (unit-tested, no DOM/fetch).
// ---------------------------------------------------------------------------

export const calcTotalChunks = (fileSize: number, chunkSize: number): number => {
  if (!Number.isSafeInteger(fileSize) || !Number.isSafeInteger(chunkSize)) return 0;
  if (fileSize <= 0 || chunkSize <= 0) return 0;
  return Math.ceil(fileSize / chunkSize);
};

export const getChunkRange = (
  index: number,
  chunkSize: number,
  fileSize: number
): { start: number; end: number } => {
  const start = index * chunkSize;
  const end = Math.min(start + chunkSize, fileSize);
  return { start, end };
};

// Byte offset of a chunk inside the single pre-allocated file. INIT truncated
// the file to fileSize, so the offset is pure arithmetic -- exactly what the
// server uses for WriteAt.
export const getChunkOffset = (index: number, chunkSize: number): number => {
  if (!Number.isFinite(index) || !Number.isFinite(chunkSize)) return 0;
  return Math.max(0, index) * Math.max(0, chunkSize);
};

// Size the server expects for one chunk: chunkSize for every chunk, the
// remainder for the last one.
export const expectedChunkSize = (
  index: number,
  chunkSize: number,
  fileSize: number
): number => {
  const start = getChunkOffset(index, chunkSize);
  if (fileSize <= start) return 0;
  return Math.min(chunkSize, fileSize - start);
};

// Sanity-check the server-generated plan against the local file. A mismatch
// means the two sides disagree about the byte layout, so uploading would either
// be refused per chunk (size mismatch) or leave a partially written file.
export const verifyChunkPlan = (plan: {
  fileSize: number;
  chunkSize: number;
  totalChunks: number;
}): string | null => {
  const { fileSize, chunkSize, totalChunks } = plan;
  if (!Number.isSafeInteger(fileSize) || fileSize < 0) {
    return "文件大小无效";
  }
  if (!Number.isSafeInteger(totalChunks) || totalChunks < 0) {
    return "服务端返回的分片数量无效";
  }
  if (!Number.isSafeInteger(chunkSize) || chunkSize <= 0) {
    return "服务端返回的分片大小无效";
  }
  if (fileSize === 0) {
    return totalChunks === 0 ? null : "服务端返回的分片计划与文件大小不一致";
  }
  if (totalChunks !== calcTotalChunks(fileSize, chunkSize)) {
    return "服务端返回的分片数量与文件大小不一致";
  }
  return null;
};

// Local mirror of the server-side size contract; the message wording matches
// the server's 400 so both paths read the same in the UI.
export const verifyChunkPayload = (
  index: number,
  payloadBytes: number,
  chunkSize: number,
  fileSize: number
): string | null => {
  const expected = expectedChunkSize(index, chunkSize, fileSize);
  if (payloadBytes === expected) return null;
  return `分片大小不匹配：第 ${index} 块应为 ${expected} 字节，实际 ${payloadBytes} 字节`;
};

export const normalizeIndices = (values: unknown, totalChunks?: number): number[] => {
  if (!Array.isArray(values)) return [];
  const seen = new Set<number>();
  for (const value of values) {
    if (typeof value !== "number" || !Number.isSafeInteger(value) || value < 0) continue;
    if (totalChunks !== undefined && value >= totalChunks) continue;
    seen.add(value);
  }
  return [...seen].sort((a, b) => a - b);
};

export const getMissingIndices = (
  totalChunks: number,
  received: number[]
): number[] => {
  if (!Number.isSafeInteger(totalChunks) || totalChunks <= 0) return [];
  const seen = new Set(received);
  const out: number[] = [];
  for (let i = 0; i < totalChunks; i += 1) {
    if (!seen.has(i)) out.push(i);
  }
  return out;
};

// Resume state is rebuilt from the server answer, never from local guesses: the
// DB owns progress, this just projects it into received/missing lists.
export const deriveChunkState = (
  info: UploadInfoResponse
): { received: number[]; missing: number[] } => {
  const received = normalizeIndices(info.receivedChunks, info.totalChunks);
  return { received, missing: getMissingIndices(info.totalChunks, received) };
};

export const backoffDelayMs = (attempt: number): number => {
  // Exponential backoff with jitter: 400ms, 800ms, 1600ms... capped at 5s.
  const base = 400 * Math.pow(2, Math.max(0, attempt - 1));
  const capped = Math.min(base, 5000);
  const jitter = Math.floor(Math.random() * 150);
  return capped + jitter;
};

export const buildResumeKey = (params: {
  environmentId: string;
  filename: string;
  fileSize: number;
  lastModified: number;
  fingerprint?: string;
  mimeType?: string;
  accessCode?: string;
  accessToken?: string;
  maxDownloads?: number;
  expiresAt?: number;
  expiryDurationMs?: number;
}): string =>
  `super-clipboard::upload:v2:${JSON.stringify([
    params.environmentId, params.filename, params.fileSize, params.lastModified,
    params.fingerprint ?? null, params.mimeType ?? null,
    params.accessCode ?? null, params.accessToken ?? null,
    params.maxDownloads ?? null,
    params.expiryDurationMs === undefined
      ? ["absolute", params.expiresAt ?? null]
      : ["duration", params.expiryDurationMs]
  ])}`;

export type ChunkFailureKind =
  // 409 + `missing`: the byte container was lost/resized and every receipt was
  // dropped, so the named ranges must be sent again.
  | "reset"
  // 409 without `missing`: the session is `completing`/`completed` (or a failed
  // complete rolled it back). The probe decides what to do.
  | "session"
  // 404/410: the session row is gone -> re-init.
  | "gone"
  // Parameter/auth errors (400/401/403/413/422...): retrying cannot help.
  | "fatal"
  // 408/429/5xx (incl. 507 storage guards) and network drops.
  | "retryable";

export const classifyChunkFailure = (error: unknown): ChunkFailureKind => {
  const { status, missing } = asUploadHttpError(error);
  if (status === undefined) {
    // No HTTP status: a network drop or our own chunk timeout -> retryable.
    return "retryable";
  }
  if (status === 409) {
    return Array.isArray(missing) && missing.length > 0 ? "reset" : "session";
  }
  if (status === 404 || status === 410) return "gone";
  if (status === 408 || status === 429 || status >= 500) return "retryable";
  return "fatal";
};

export type CompleteFailureKind =
  // 400 + `missing`: receipts were lost (container recreated between phases) ->
  // re-send exactly those ranges, then complete again.
  | "missing"
  // 409: another completer is running, or the session already completed and the
  // answer is a replay. Both resolve by asking again.
  | "conflict"
  // 400/403/422 without `missing`: the params frozen at init are now rejected
  // (taken access code, unowned token, expiry elapsed) -> resuming is futile.
  | "unrecoverable"
  | "gone"
  | "retryable";

export const classifyCompleteFailure = (error: unknown): CompleteFailureKind => {
  const { status, missing } = asUploadHttpError(error);
  if ((status === 400 || status === 409) && Array.isArray(missing) && missing.length > 0) return "missing";
  if (status === 409) return "conflict";
  if (status === 400 || status === 401 || status === 403 || status === 422) {
    return "unrecoverable";
  }
  if (status === 404 || status === 410) return "gone";
  if (status === undefined) return "retryable";
  if (status === 408 || status === 429 || status >= 500) return "retryable";
  return "unrecoverable";
};

// A complete failure the frozen session params cannot fix leaves the session
// rolled back to `active` server-side, so resuming it would fail forever. Such
// a failure drops the resume state; a missing-chunk answer and 409 conflicts
// stay resumable (and "gone" is handled by re-initialising).
export const isUnrecoverableCompleteFailure = (error: unknown): boolean => {
  const kind = classifyCompleteFailure(error);
  return kind === "unrecoverable" || kind === "gone";
};

export const isRetryableUploadError = (error: unknown): boolean =>
  classifyChunkFailure(error) === "retryable";

// ---------------------------------------------------------------------------
// Resume persistence (localStorage) for network-drop / page-reload resume.
// ---------------------------------------------------------------------------

type StoredResume = { uploadId: string | null; requestId: string; expiresAt: number };

// Keep retries idempotent even when storage is unavailable in private mode.
const memoryResume = new Map<string, StoredResume | null>();
const activeUploads = new Set<string>();
const fileIdentities = new WeakMap<File, string>();
let nextFileIdentity = 0;

const readStoredResume = (key: string, persistent = true): StoredResume | null => {
  if (memoryResume.has(key)) return memoryResume.get(key) ?? null;
  if (!persistent) return null;
  try {
    const raw = window.localStorage.getItem(key);
    if (!raw) return null;
    const value: unknown = JSON.parse(raw);
    if (!value || typeof value !== "object") return null;
    const parsed = value as Partial<StoredResume>;
    if ((parsed.uploadId === null || typeof parsed.uploadId === "string") &&
        typeof parsed.requestId === "string" && parsed.requestId &&
        typeof parsed.expiresAt === "number" && Number.isSafeInteger(parsed.expiresAt)) {
      return parsed as StoredResume;
    }
    return null;
  } catch {
    return memoryResume.get(key) ?? null;
  }
};

const rememberResume = (key: string, value: StoredResume | null): void => {
  if (memoryResume.size >= 100) memoryResume.delete(memoryResume.keys().next().value as string);
  memoryResume.set(key, value);
};

const writeStoredResume = (key: string, value: StoredResume, persistent = true): void => {
  if (!persistent) { rememberResume(key, value); return; }
  try {
    window.localStorage.setItem(key, JSON.stringify(value));
    memoryResume.delete(key);
  } catch {
    rememberResume(key, value);
  }
};

export const clearStoredUploadId = (key: string, persistent = true): void => {
  memoryResume.delete(key);
  if (!persistent) return;
  try {
    window.localStorage.removeItem(key);
  } catch {
    // Hide a stale persistent record for the rest of this page's lifetime.
    rememberResume(key, null);
  }
};

const makeRequestId = (): string => {
  const c = (globalThis as { crypto?: Crypto }).crypto;
  if (c?.randomUUID) return c.randomUUID();
  return `req-${Date.now()}-${Math.random().toString(36).slice(2, 10)}`;
};

// Hash bounded blocks before adopting receipts from a previous File handle.
// Equal names, sizes, and modification times alone do not identify file bytes.
export const fingerprintFile = async (file: File, signal?: AbortSignal): Promise<string> => {
  throwIfAborted(signal);
  const cached = fileIdentities.get(file);
  if (cached) return cached;
  if (!globalThis.crypto?.subtle) {
    // Without Web Crypto, reuse is restricted to this exact File object.
    let identity = fileIdentities.get(file);
    if (!identity) {
      identity = `object:${makeRequestId()}:${++nextFileIdentity}`;
      fileIdentities.set(file, identity);
    }
    return identity;
  }
  const blockSize = 1024 * 1024;
  let digest: ArrayBuffer = new ArrayBuffer(32);
  for (let offset = 0; offset < file.size; offset += blockSize) {
    throwIfAborted(signal);
    const block = await file.slice(offset, offset + blockSize).arrayBuffer();
    const input = new Uint8Array(32 + block.byteLength);
    input.set(new Uint8Array(digest));
    input.set(new Uint8Array(block), 32);
    digest = await globalThis.crypto.subtle.digest("SHA-256", input);
  }
  throwIfAborted(signal);
  const fingerprint = Array.from(new Uint8Array(digest), (v) => v.toString(16).padStart(2, "0")).join("");
  fileIdentities.set(file, fingerprint);
  return fingerprint;
};

export type UploadStatus =
  | "initializing" | "resuming" | "uploading" | "retrying" | "restarting"
  | "finalizing" | "completed" | "failed" | "cancelled";

export type UploadProgress = {
  uploadId: string | null;
  uploadedBytes: number;
  totalBytes: number;
  uploadedChunks: number;
  totalChunks: number;
  percent: number;
  status: UploadStatus;
  attempt?: number;
  maxAttempts?: number;
  failedIndex?: number;
};

export type ChunkedUploadOptions = {
  file: File;
  filename?: string;
  clip: UploadClipParams;
  // Match the user's requested lifetime across reloads, but retain the
  // original absolute expiry when resuming a session with frozen parameters.
  expiryDurationMs?: number;
  captchaToken?: string;
  captchaProvider?: "turnstile" | "recaptcha";
  concurrency?: number;
  chunkTimeoutMs?: number;
  maxRetries?: number;
  completeTimeoutMs?: number;
  signal?: AbortSignal;
  onProgress?: (p: UploadProgress) => void;
};

const MAX_CHUNK_ROUNDS = 3;
const MAX_COMPLETE_RETRIES = 4;
const SESSION_POLL_ATTEMPTS = 8;

const makeStatusError = (message: string, status = 400): UploadHttpError =>
  Object.assign(new Error(message), { status });

const retryDelay = (error: unknown, attempt: number): number =>
  Math.max(backoffDelayMs(attempt), asUploadHttpError(error).retryAfterMs ?? 0);

type RoundOutcome = { kind: "done" } | { kind: "error"; error: unknown };

export const uploadFileChunked = async (options: ChunkedUploadOptions): Promise<RemoteClip> => {
  const {
    file, signal, onProgress, maxRetries = 3,
    chunkTimeoutMs = 30_000, completeTimeoutMs = 90_000
  } = options;
  throwIfAborted(signal);
  const environmentId = options.clip.environmentId.trim();
  if (!environmentId) throw makeStatusError("environmentId 缺失，无法创建文件片段");
  if (!Number.isSafeInteger(file.size) || file.size < 0) throw makeStatusError("文件大小无效");
  if (!Number.isSafeInteger(options.clip.expiresAt) || options.clip.expiresAt <= Date.now()) {
    throw makeStatusError("过期时间必须晚于当前时间");
  }
  const requestedConcurrency = options.concurrency ?? 3;
  if (!Number.isInteger(requestedConcurrency) || requestedConcurrency < 1 ||
      !Number.isInteger(maxRetries) || maxRetries < 0 || maxRetries > 10 ||
      ![chunkTimeoutMs, completeTimeoutMs].every((n) => Number.isSafeInteger(n) && n > 0 && n <= 2_147_483_647) ||
      (options.expiryDurationMs !== undefined &&
       (!Number.isSafeInteger(options.expiryDurationMs) || options.expiryDurationMs <= 0))) {
    throw makeStatusError("上传并发、重试次数或超时配置无效");
  }
  const concurrency = Math.min(4, requestedConcurrency);
  const filename = (options.filename ?? file.name).trim() || "uploaded";
  const mimeType = file.type || "application/octet-stream";
  const fingerprint = await fingerprintFile(file, signal);
  const persistentResume = !fingerprint.startsWith("object:");
  const resumeKey = buildResumeKey({
    ...options.clip, environmentId, filename, mimeType,
    fileSize: file.size, lastModified: file.lastModified, fingerprint,
    expiryDurationMs: options.expiryDurationMs
  });

  const perform = async (): Promise<RemoteClip> => {
    if (activeUploads.has(resumeKey)) throw makeStatusError("此文件正在上传，请等待或先取消现有上传", 409);
    let uploadId: string | null = null;
    let chunkSize = 0;
    let totalChunks = 0;
    let received = new Set<number>();
    let uploadedBytes = 0;
    let stored = readStoredResume(resumeKey, persistentResume);
    let requestId = stored?.requestId ?? makeRequestId();
    let frozenExpiresAt = stored?.expiresAt ?? options.clip.expiresAt;
    let finished = false;
    let completeStarted = false;

    const emit = (status: UploadStatus, extra?: Partial<UploadProgress>): void => {
      try {
        onProgress?.({
          uploadId, uploadedBytes, totalBytes: file.size,
          uploadedChunks: received.size, totalChunks,
          percent: file.size === 0 ? 100 : Math.min(100, Math.round(uploadedBytes / file.size * 100)),
          status, ...extra
        });
      } catch {
        // Presentation callbacks cannot change upload control flow.
      }
    };
    const replaceReceived = (indices: number[]): void => {
      received = new Set(indices);
      uploadedBytes = indices.reduce((sum, index) => sum + expectedChunkSize(index, chunkSize, file.size), 0);
    };
    const removeReceived = (indices: number[]): void => {
      for (const index of indices) {
        if (received.delete(index)) uploadedBytes -= expectedChunkSize(index, chunkSize, file.size);
      }
    };
    const adopt = (info: UploadInfoResponse | Awaited<ReturnType<typeof initFileUpload>>): void => {
      if (!info || typeof info.uploadId !== "string" || !info.uploadId ||
          (uploadId !== null && uploadId !== info.uploadId) ||
          info.fileSize !== file.size || info.filename !== filename ||
          !["active", "completing", "completed"].includes(info.status)) {
        throw makeStatusError("服务端返回的上传会话与本地文件不一致");
      }
      const planError = verifyChunkPlan(info);
      if (planError) throw makeStatusError(planError);
      uploadId = info.uploadId;
      chunkSize = info.chunkSize;
      totalChunks = info.totalChunks;
      replaceReceived(normalizeIndices(info.receivedChunks, totalChunks));
      finished = info.status === "completed";
      writeStoredResume(resumeKey, { uploadId, requestId, expiresAt: frozenExpiresAt }, persistentResume);
    };
    const cleanup = async (): Promise<boolean> => {
      if (!uploadId) return false;
      try {
        await withTimeout((s) => abortFileUpload(uploadId as string, { signal: s }), 3000);
        clearStoredUploadId(resumeKey, persistentResume);
        return true;
      } catch (error) {
        if ([404, 410].includes(asUploadHttpError(error).status ?? 0)) {
          clearStoredUploadId(resumeKey, persistentResume);
          return true;
        }
        // Keep the idempotency record if cleanup failed or COMPLETE won a race.
        return false;
      }
    };
    const controlRequest = async <T>(action: (s: AbortSignal) => Promise<T>, conflict = false): Promise<T> => {
      for (let attempt = 0; ; attempt += 1) {
        try {
          return await withTimeout(action, chunkTimeoutMs, signal);
        } catch (error) {
          throwIfAborted(signal);
          if (attempt >= maxRetries ||
              !(isRetryableUploadError(error) || (conflict && asUploadHttpError(error).status === 409))) throw error;
          emit("retrying", { attempt: attempt + 1, maxAttempts: maxRetries + 1 });
          await abortableDelay(retryDelay(error, attempt + 1), signal);
        }
      }
    };
    const probe = async (): Promise<void> => {
      for (let poll = 0; poll < SESSION_POLL_ATTEMPTS; poll += 1) {
        const info = await controlRequest((s) => getUploadInfo(uploadId as string, { signal: s }));
        adopt(info);
        if (info.status !== "completing") return;
        await abortableDelay(Math.min(2000, 500 * (poll + 1)), signal);
      }
      throw makeStatusError("上传正在完成，请稍后重试", 409);
    };

    const runRound = async (indices: number[]): Promise<RoundOutcome> => {
      const round = new AbortController();
      const onAbort = () => round.abort();
      signal?.addEventListener("abort", onAbort, { once: true });
      if (signal?.aborted) round.abort();
      let cursor = 0;
      let failure: { error: unknown } | null = null;
      const worker = async (): Promise<void> => {
        while (cursor < indices.length && !failure && !round.signal.aborted) {
          const index = indices[cursor++];
          const { start, end } = getChunkRange(index, chunkSize, file.size);
          const blob = file.slice(start, end, mimeType);
          try {
            const payloadError = verifyChunkPayload(index, blob.size, chunkSize, file.size);
            if (payloadError) throw makeStatusError(payloadError);
            for (let attempt = 0; ; attempt += 1) {
              try {
                const ack = await withTimeout((s) => uploadChunkBytes(uploadId as string, index, blob, {
                  signal: s, expectedBytes: end - start
                }), chunkTimeoutMs, round.signal);
                if (!ack || ack.uploadId !== uploadId || ack.index !== index || ack.totalChunks !== totalChunks ||
                    !Number.isSafeInteger(ack.receivedCount) || ack.receivedCount < 1 || ack.receivedCount > totalChunks) {
                  throw makeStatusError("服务端返回的分片确认无效");
                }
                break;
              } catch (error) {
                throwIfAborted(round.signal);
                if (attempt >= maxRetries || !isRetryableUploadError(error)) throw error;
                emit("retrying", { attempt: attempt + 1, maxAttempts: maxRetries + 1, failedIndex: index });
                await abortableDelay(retryDelay(error, attempt + 1), round.signal);
              }
            }
            if (!failure && !round.signal.aborted && !received.has(index)) {
              received.add(index);
              uploadedBytes += end - start;
              emit("uploading");
            }
          } catch (error) {
            if (!failure) failure = { error };
            round.abort();
          }
        }
      };
      try {
        await Promise.all(Array.from({ length: Math.min(concurrency, indices.length) }, worker));
        throwIfAborted(signal);
        return failure ? { kind: "error", error: (failure as { error: unknown }).error } : { kind: "done" };
      } finally {
        round.abort();
        signal?.removeEventListener("abort", onAbort);
      }
    };

    try {
      activeUploads.add(resumeKey);
      emit("initializing");
      throwIfAborted(signal);
      if (stored?.uploadId) {
        uploadId = stored.uploadId;
        try {
          const info = await controlRequest((s) => getUploadInfo(uploadId as string, { signal: s }));
          adopt(info);
          if (info.status === "completing") await probe();
          if (!finished && frozenExpiresAt <= Date.now()) {
            await cleanup();
            clearStoredUploadId(resumeKey, persistentResume);
            throw makeStatusError("原上传的片段过期时间已到，请重新创建");
          }
        } catch (error) {
          const status = asUploadHttpError(error).status;
          if (status !== 404 && status !== 410) throw error;
          clearStoredUploadId(resumeKey, persistentResume);
          uploadId = null;
          stored = null;
          requestId = makeRequestId();
          frozenExpiresAt = options.clip.expiresAt;
        }
      }
      if (!uploadId) {
        if (frozenExpiresAt <= Date.now()) {
          requestId = makeRequestId();
          frozenExpiresAt = options.clip.expiresAt;
        }
        // Persist BEFORE sending INIT, including when its response is lost.
        writeStoredResume(resumeKey, { uploadId: null, requestId, expiresAt: frozenExpiresAt }, persistentResume);
        const init = await controlRequest((s) => initFileUpload({
          ...options.clip, environmentId, expiresAt: frozenExpiresAt,
          filename, fileSize: file.size, mimeType, requestId,
          captchaToken: options.captchaToken, captchaProvider: options.captchaProvider
        }, { signal: s }), true);
        adopt(init);
        if (init.status === "completing") await probe();
      }
      emit(stored || received.size > 0 ? "resuming" : "uploading");
      let chunkRounds = 0;
      let completeAttempts = 0;
      for (;;) {
        throwIfAborted(signal);
        if (!finished) {
          const missing = getMissingIndices(totalChunks, [...received]);
          if (missing.length > 0) {
            emit("uploading");
            const outcome = await runRound(missing);
            if (outcome.kind === "error") {
              const kind = classifyChunkFailure(outcome.error);
              if (kind === "gone") clearStoredUploadId(resumeKey, persistentResume);
              if ((kind !== "reset" && kind !== "session") || ++chunkRounds > MAX_CHUNK_ROUNDS) throw outcome.error;
              if (kind === "reset") {
                const reset = normalizeIndices(asUploadHttpError(outcome.error).missing, totalChunks);
                if (reset.length === 0) throw outcome.error;
                removeReceived(reset);
                emit("restarting");
              } else {
                await probe();
              }
            }
            continue;
          }
        }
        emit("finalizing");
        try {
          completeStarted = true;
          const result = await withTimeout((s) => completeUpload(uploadId as string, { signal: s }), completeTimeoutMs, signal);
          clearStoredUploadId(resumeKey, persistentResume);
          // A successful COMPLETE is authoritative even if another attempt
          // supplied some ranges or this response arrived during cancellation.
          replaceReceived(Array.from({ length: totalChunks }, (_, i) => i));
          emit("completed");
          return result;
        } catch (error) {
          throwIfAborted(signal);
          const kind = classifyCompleteFailure(error);
          if (kind === "unrecoverable" || kind === "gone") {
            await cleanup();
            clearStoredUploadId(resumeKey, persistentResume);
            throw error;
          }
          if (completeAttempts++ >= MAX_COMPLETE_RETRIES) throw error;
          if (kind === "missing") {
            const missing = normalizeIndices(asUploadHttpError(error).missing, totalChunks);
            if (missing.length === 0) throw error;
            removeReceived(missing);
            finished = false;
            emit("restarting");
          } else {
            await abortableDelay(retryDelay(error, completeAttempts), signal);
          }
        }
      }
    } catch (error) {
      if (signal?.aborted) {
        const cleaned = await cleanup();
        emit("cancelled");
        throw Object.assign(new DOMException("Upload cancelled", "AbortError"), {
          completionUncertain: (completeStarted || finished) && !cleaned
        });
      }
      emit("failed");
      throw error;
    } finally {
      activeUploads.delete(resumeKey);
    }
  };

  // Web Locks also serialize matching uploads across tabs when supported.
  if (typeof navigator !== "undefined" && navigator.locks) {
    return navigator.locks.request(resumeKey, { ifAvailable: true }, (lock) => {
      if (!lock) throw makeStatusError("此文件正在另一个页面上传", 409);
      return perform();
    });
  }
  return perform();
};

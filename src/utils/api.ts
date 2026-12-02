import type { ClipType, RemoteClip } from "../types/clipboard";

import { withTimeout } from "./async";

const API_BASE = "/api";

type ApiFilePayload = {
  name: string;
  size: number;
  type: string;
  downloadUrl: string;
} | null;

type ApiClip = {
  id: string;
  type: ClipType;
  createdAt: number;
  expiresAt: number;
  maxDownloads: number;
  downloadCount: number;
  accessCode?: string | null;
  accessToken?: string | null;
  payload: {
    text?: string | null;
    file?: ApiFilePayload;
  };
  directUrl?: string | null;
};

type CreateClipPayload = {
  type: ClipType;
  expiresAt: number;
  maxDownloads: number;
  environmentId: string;
  accessCode?: string;
  accessToken?: string;
  captchaToken?: string;
  captchaProvider?: "turnstile" | "recaptcha";
  payload: {
    text?: string;
    file?: {
      name: string;
      size: number;
      type: string;
      dataUrl: string;
    };
  };
};

const request = async <T>(input: RequestInfo, init?: RequestInit): Promise<T> => {
  const headers = new Headers(init?.headers);
  if (init?.body && !headers.has("Content-Type")) {
    headers.set("Content-Type", "application/json");
  }
  return withTimeout((signal) => requestRaw<T>(input, {
    ...init, headers, signal
  }), 30_000, init?.signal ?? undefined);
};

const mapClip = (clip: ApiClip): RemoteClip => {
  const optionalString = (value: unknown) => value == null || typeof value === "string";
  const file = clip?.payload?.file;
  if (!clip || typeof clip.id !== "string" || !clip.id ||
      !["text", "file"].includes(clip.type) ||
      ![clip.createdAt, clip.expiresAt, clip.maxDownloads, clip.downloadCount]
        .every((value) => Number.isSafeInteger(value) && value >= 0) || clip.maxDownloads < 1 ||
      !clip.payload || typeof clip.payload !== "object" || Array.isArray(clip.payload) ||
      !optionalString(clip.payload.text) || !optionalString(clip.accessCode) ||
      !optionalString(clip.accessToken) || !optionalString(clip.directUrl) ||
      (file != null && (typeof file !== "object" || typeof file.name !== "string" ||
        typeof file.type !== "string" || typeof file.downloadUrl !== "string" ||
        !Number.isSafeInteger(file.size) || file.size < 0))) {
    throw new Error("服务端返回的片段格式无效");
  }
  return {
    id: clip.id,
    type: clip.type,
    createdAt: clip.createdAt,
    expiresAt: clip.expiresAt,
    maxDownloads: clip.maxDownloads,
    downloadCount: clip.downloadCount,
    accessCode: clip.accessCode ?? undefined,
    accessToken: clip.accessToken ?? undefined,
    payload: {
      text: clip.payload?.text ?? null,
      file: clip.payload?.file ?? null
    },
    directUrl: clip.directUrl ?? undefined
  };
};

export const listRemoteClips = async (
  environmentId: string,
  signal?: AbortSignal
): Promise<RemoteClip[]> => {
  const data = await request<{ items: ApiClip[] }>(
    `${API_BASE}/clips?environmentId=${encodeURIComponent(environmentId)}`,
    { signal }
  );
  return data.items.map(mapClip);
};

export const createRemoteClip = async (
  payload: CreateClipPayload,
  signal?: AbortSignal
): Promise<RemoteClip> => {
  const data = await request<ApiClip>(`${API_BASE}/clips`, {
    method: "POST",
    body: JSON.stringify(payload),
    signal
  });
  return mapClip(data);
};

type RegisterTokenResponse = {
  token: string;
  environmentId: string;
  updatedAt: number;
  lastUsedAt?: number | null;
  expiresAt: number;
};

export type AppConfig = {
  captchaProvider?: "turnstile" | "recaptcha";
  captchaSiteKey?: string;
  maxFileSizeBytes?: number;
  uploadChunkSizeBytes?: number;
  uploadSessionTTLSeconds?: number;
};

// ---------------------------------------------------------------------------
// Chunked uploads (server-generated uploadId/chunkSize, raw chunk bytes).
// ---------------------------------------------------------------------------

export type UploadInitResponse = {
  uploadId: string;
  chunkSize: number;
  totalChunks: number;
  fileSize: number;
  filename: string;
  mimeType: string;
  expiresAt: number;
  // "active" for fresh uploads; "completed" when an idempotent init replay
  // lands on a completed session (client should call complete as-is,
  // which replays the previously created clip instead of re-creating one).
  status: string;
  // Populated on idempotent replays (already-received chunk indices);
  // empty array for brand-new sessions.
  receivedChunks: number[];
};

export type UploadInfoResponse = {
  uploadId: string;
  filename: string;
  fileSize: number;
  mimeType: string;
  chunkSize: number;
  totalChunks: number;
  receivedChunks: number[];
  receivedCount: number;
  missingChunks: number[];
  status: string;
  createdAt: number;
  updatedAt: number;
  expiresAt: number;
};

export type UploadChunkResponse = {
  uploadId: string;
  index: number;
  receivedCount: number;
  totalChunks: number;
  progress?: "summary" | "full";
  receivedChunks?: number[];
  complete: boolean;
};

// Every non-2xx answer of the chunked-upload endpoints is thrown as this shape:
// `status` carries the HTTP code and `missing` the chunk list the server still
// needs. Because one upload is one pre-allocated file written in place and the
// database is the single source of truth for progress, the server can always
// name exactly which ranges it is missing -- the client never has to guess.
export type UploadHttpError = Error & {
  status?: number;
  missing?: number[];
  // Set by the client when a chunk PUT was aborted by its own timeout (as
  // opposed to a user cancel), so the UI can tell the two apart.
  timeout?: boolean;
  retryAfterMs?: number;
  completionUncertain?: boolean;
};

export const asUploadHttpError = (error: unknown): UploadHttpError => {
  if (error instanceof Error) {
    return error as UploadHttpError;
  }
  return new Error(typeof error === "string" ? error : "请求失败") as UploadHttpError;
};

// Every chunked upload becomes a file clip, so these params are part of the
// INIT request: they are validated and persisted server-side before a single
// chunk is stored, and /complete replays the stored copy (it never accepts
// them again). A clip without accessCode/accessToken is a nameless clip that
// only its environment owner can see.
export type UploadClipParams = {
  // Required: the clip's owner is the only way to list a nameless clip.
  environmentId: string;
  // Required: clips.expiresAt must be in the future.
  expiresAt: number;
  maxDownloads?: number;
  accessCode?: string;
  accessToken?: string;
};

export type UploadInitParams = {
  filename: string;
  fileSize: number;
  mimeType?: string;
  environmentId: string;
  // Client-generated idempotency key: safe init retries return the same
  // session (replay) instead of creating a duplicate session on disk.
  requestId?: string;
  captchaToken?: string;
  captchaProvider?: "turnstile" | "recaptcha";
  // Clip params, validated and persisted at init.
  expiresAt: number;
  maxDownloads?: number;
  accessCode?: string;
  accessToken?: string;
};

const requestRaw = async <T>(
  input: RequestInfo,
  init?: RequestInit
): Promise<T> => {
  const response = await fetch(input, { cache: "no-store", ...init });
  if (!response.ok) {
    // Read the body once: response.json() consumes even an invalid JSON body.
    const text = await response.text();
    let detail: unknown = text;
    try {
      detail = JSON.parse(text);
    } catch {
      // Proxies may return plain text or an HTML error page.
    }
    const payload =
      typeof detail === "string"
        ? { message: detail }
        : detail && typeof detail === "object" ? detail : {};
    const data = (payload ?? {}) as {
      detail?: unknown;
      Detail?: unknown;
      error?: unknown;
      message?: unknown;
      missing?: unknown;
    };
    const rawDetail = data.detail ?? data.Detail ?? data.error ?? data.message;
    const message =
      typeof rawDetail === "string"
        ? rawDetail
        : Array.isArray(rawDetail)
        ? JSON.stringify(rawDetail)
        : "请求失败";
    const error = new Error(message || `请求失败 (${response.status})`) as UploadHttpError;
    error.status = response.status;
    const retryAfter = response.headers.get("Retry-After");
    if (retryAfter) {
      const seconds = /^\d+(\.\d+)?$/.test(retryAfter) ? Number(retryAfter) : NaN;
      const delay = Number.isFinite(seconds)
        ? seconds * 1000
        : Date.parse(retryAfter) - Date.now();
      if (Number.isFinite(delay)) error.retryAfterMs = Math.max(0, Math.min(60_000, delay));
    }
    if (Array.isArray(data.missing)) {
      error.missing = (data.missing as unknown[]).filter(
        (v): v is number => typeof v === "number" && Number.isSafeInteger(v) && v >= 0
      );
    }
    throw error;
  }
  if (response.status === 204) return undefined as T;
  return (await response.json()) as T;
};

export const initFileUpload = async (
  params: UploadInitParams,
  opts?: { signal?: AbortSignal }
): Promise<UploadInitResponse> => {
  // environmentId + expiresAt are mandatory server-side: every upload becomes a
  // file clip and a clip needs an owner and an expiry.
  const body: Record<string, unknown> = {
    filename: params.filename,
    fileSize: params.fileSize,
    mimeType: params.mimeType ?? "application/octet-stream",
    environmentId: params.environmentId,
    expiresAt: params.expiresAt
  };
  if (params.requestId) body.requestId = params.requestId;
  if (params.captchaToken) body.captchaToken = params.captchaToken;
  if (params.captchaProvider) body.captchaProvider = params.captchaProvider;
  if (params.maxDownloads != null) body.maxDownloads = params.maxDownloads;
  if (params.accessCode) body.accessCode = params.accessCode;
  if (params.accessToken) body.accessToken = params.accessToken;
  // requestRaw (not request): upload failures must carry `status` so the
  // client can tell a retryable 409 ("session still held by a completing row")
  // from a permanent parameter error.
  return requestRaw<UploadInitResponse>(`${API_BASE}/uploads/init`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
    signal: opts?.signal
  });
};

export const getUploadInfo = async (
  uploadId: string,
  opts?: { signal?: AbortSignal }
): Promise<UploadInfoResponse> => {
  // The resume probe needs `status` too: 404/410 mean the session is gone,
  // while 409/others are only informative for the caller.
  return requestRaw<UploadInfoResponse>(
    `${API_BASE}/uploads/${encodeURIComponent(uploadId)}`,
    { signal: opts?.signal }
  );
};

// uploadChunkBytes PUTs the raw bytes of one chunk into its byte range of the
// pre-allocated file (offset = index * chunkSize).
//
// The server enforces a strict size contract: every chunk but the last one must
// carry exactly `chunkSize` bytes, the last one the remainder. Sending anything
// else is a parameter error the server answers with 400/413, so the client
// refuses locally first (same rule, same wording) and never burns a round trip
// on a payload the server has to reject.
export const uploadChunkBytes = async (
  uploadId: string,
  index: number,
  blob: Blob,
  opts?: { signal?: AbortSignal; expectedBytes?: number }
): Promise<UploadChunkResponse> => {
  const expected = opts?.expectedBytes;
  if (expected !== undefined && blob.size !== expected) {
    const error = new Error(
      `分片大小不匹配：第 ${index} 块应为 ${expected} 字节，实际 ${blob.size} 字节`
    ) as UploadHttpError;
    error.status = 400;
    throw error;
  }
  return requestRaw<UploadChunkResponse>(
    `${API_BASE}/uploads/${encodeURIComponent(uploadId)}/chunks/${index}?progress=summary`,
    {
      method: "PUT",
      headers: { "Content-Type": "application/octet-stream" },
      body: blob,
      signal: opts?.signal
    }
  );
};

// completeUpload publishes the file clip, using the clip
// params frozen at init. It carries NO body: there is no file-only mode, and
// re-sending params here would be ignored anyway.
export const completeUpload = async (
  uploadId: string,
  opts?: { signal?: AbortSignal }
): Promise<RemoteClip> => {
  const data = await requestRaw<ApiClip>(
    `${API_BASE}/uploads/${encodeURIComponent(uploadId)}/complete`,
    {
      method: "POST",
      signal: opts?.signal
    }
  );
  return mapClip(data);
};

export const abortFileUpload = async (
  uploadId: string,
  opts?: { signal?: AbortSignal }
): Promise<void> => {
  // A completed or completing session cannot be aborted (409): that is not an
  // error for the caller, which only uses abort as best-effort cleanup.
  await requestRaw<{ ok: boolean }>(`${API_BASE}/uploads/${encodeURIComponent(uploadId)}`, {
    method: "DELETE",
    signal: opts?.signal
  });
};

export const registerPersistentToken = async (
  token: string,
  environmentId?: string
): Promise<RegisterTokenResponse> => {
  const body: Record<string, string> = { token };
  if (environmentId) {
    body.environmentId = environmentId;
  }
  return request<RegisterTokenResponse>(`${API_BASE}/tokens/register`, {
    method: "POST",
    body: JSON.stringify(body)
  });
};

export const deleteRemoteClip = async (clipId: string, environmentId: string): Promise<void> => {
  await request(
    `${API_BASE}/clips/${encodeURIComponent(clipId)}?environmentId=${encodeURIComponent(environmentId)}`,
    {
      method: "DELETE"
    }
  );
};

export const fetchRemoteClip = async (
  clipId: string,
  environmentId: string
): Promise<RemoteClip> => {
  const data = await request<ApiClip>(
    `${API_BASE}/clips/${encodeURIComponent(clipId)}?environmentId=${encodeURIComponent(environmentId)}`
  );
  return mapClip(data);
};

export const incrementRemoteClip = async (
  clipId: string,
  environmentId: string
): Promise<{ clip: RemoteClip; removed: boolean }> => {
  const data = await request<{ clip: ApiClip; removed: boolean }>(
    `${API_BASE}/clips/${encodeURIComponent(clipId)}/download?environmentId=${encodeURIComponent(environmentId)}`,
    {
      method: "POST"
    }
  );
  return {
    clip: mapClip(data.clip),
    removed: data.removed
  };
};

export const fetchAppConfig = async (signal?: AbortSignal): Promise<AppConfig> => {
  const value = await request<AppConfig>(`${API_BASE}/config`, { signal });
  if (!value || typeof value !== "object" || Array.isArray(value) ||
      (value.captchaProvider != null &&
       (typeof value.captchaProvider !== "string" ||
        !["", "turnstile", "recaptcha"].includes(value.captchaProvider))) ||
      (value.captchaSiteKey != null && typeof value.captchaSiteKey !== "string") ||
      [value.maxFileSizeBytes, value.uploadChunkSizeBytes, value.uploadSessionTTLSeconds]
        .some((n) => n !== undefined && (!Number.isSafeInteger(n) || n <= 0))) {
    throw new Error("服务端配置格式无效");
  }
  return value;
};

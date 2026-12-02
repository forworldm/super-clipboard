import { readPreference } from "../utils/preferences";

export const SETTINGS_STORAGE_KEY = "super-clipboard::settings";

export type ClipboardSettings = {
  persistentToken: string;
  tokenUpdatedAt: number | null;
  tokenLastUsedAt: number | null;
  environmentId: string;
};

export const readClipboardSettings = (defaultEnvironmentId: string): ClipboardSettings => {
  let value: unknown;
  try {
    value = JSON.parse(readPreference(SETTINGS_STORAGE_KEY) ?? "null");
  } catch {
    value = null;
  }
  const data = (value && typeof value === "object" ? value : {}) as Partial<ClipboardSettings>;
  const timestamp = (value: unknown): number | null =>
    typeof value === "number" && Number.isSafeInteger(value) && value > 0 ? value : null;
  const token = typeof data.persistentToken === "string" ? data.persistentToken.trim() : "";
  return {
    persistentToken: token,
    tokenUpdatedAt: token ? timestamp(data.tokenUpdatedAt) : null,
    tokenLastUsedAt: token ? timestamp(data.tokenLastUsedAt) : null,
    environmentId: typeof data.environmentId === "string" && data.environmentId.trim()
      ? data.environmentId.trim() : defaultEnvironmentId
  };
};

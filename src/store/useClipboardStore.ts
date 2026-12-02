import { create } from "zustand";
import type { RemoteClip } from "../types/clipboard";
import { applyRemoteSnapshot, upsertClip, updateClip, removeClip } from "./clipCollection";
export type { ClipType, RemoteClip, RemoteClipPayload, RemoteFileInfo } from "../types/clipboard";
import { readClipboardSettings, type ClipboardSettings } from "./settings";
export type { ClipboardSettings } from "./settings";

const systemCrypto =
  typeof globalThis !== "undefined" && "crypto" in globalThis
    ? (globalThis.crypto as Crypto)
    : undefined;

const generateUuid = (): string => {
  if (systemCrypto?.randomUUID) {
    return systemCrypto.randomUUID();
  }
  if (systemCrypto?.getRandomValues) {
    const buffer = new Uint8Array(16);
    systemCrypto.getRandomValues(buffer);
    buffer[6] = (buffer[6] & 0x0f) | 0x40;
    buffer[8] = (buffer[8] & 0x3f) | 0x80;
    const hex = Array.from(buffer, (value) =>
      value.toString(16).padStart(2, "0")
    );
    return (
      hex.slice(0, 4).join("") +
      "-" +
      hex.slice(4, 6).join("") +
      "-" +
      hex.slice(6, 8).join("") +
      "-" +
      hex.slice(8, 10).join("") +
      "-" +
      hex.slice(10, 16).join("")
    );
  }
  const random = Math.random().toString(36).slice(2, 10);
  const timestamp = Date.now().toString(36);
  return `env-${timestamp}-${random}`;
};

type ClipboardStore = {
  remoteClips: RemoteClip[];
  remoteClipsVersion: number;
  setRemoteClips: (clips: RemoteClip[], snapshot?: { environmentId: string; version: number }) => void;
  upsertRemoteClip: (clip: RemoteClip) => void;
  updateRemoteClip: (clipId: string, clip: RemoteClip) => void;
  removeRemoteClip: (clipId: string) => void;
  settings: ClipboardSettings;
  updateSettings: (changes: Partial<ClipboardSettings>) => void;
};

export const useClipboardStore = create<ClipboardStore>((set) => ({
  remoteClips: [],
  remoteClipsVersion: 0,
  setRemoteClips: (clips, snapshot) => set((state) => applyRemoteSnapshot(state, clips, snapshot)),
  upsertRemoteClip: (clip) => set((state) => upsertClip(state, clip)),
  updateRemoteClip: (clipId, clip) => set((state) => updateClip(state, clipId, clip)),
  removeRemoteClip: (clipId) => set((state) => removeClip(state, clipId)),
  // Hydrate before the first render, including React StrictMode remounts.
  settings: readClipboardSettings(generateUuid()),
  updateSettings: (changes) =>
    set((state) => ({
      settings: { ...state.settings, ...changes },
      ...(changes.environmentId && changes.environmentId !== state.settings.environmentId
        ? { remoteClips: [], remoteClipsVersion: state.remoteClipsVersion + 1 }
        : {})
    }))
}));

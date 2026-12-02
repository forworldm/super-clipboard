import type { RemoteClip } from "../types/clipboard";

type ClipCollection = { remoteClips: RemoteClip[]; remoteClipsVersion: number };
type OwnedCollection = ClipCollection & { settings: { environmentId: string } };
type Snapshot = { environmentId: string; version: number };

const mergeClip = (current: RemoteClip | undefined, incoming: RemoteClip): RemoteClip =>
  current && current.downloadCount > incoming.downloadCount
    ? { ...incoming, downloadCount: current.downloadCount } : incoming;

export const applyRemoteSnapshot = (
  state: OwnedCollection, clips: RemoteClip[], snapshot?: Snapshot
): ClipCollection => {
  if (snapshot && (snapshot.environmentId !== state.settings.environmentId ||
      snapshot.version !== state.remoteClipsVersion)) return state;
  const current = new Map(state.remoteClips.map((clip) => [clip.id, clip]));
  return {
    remoteClips: clips.map((clip) => mergeClip(current.get(clip.id), clip))
      .sort((a, b) => b.createdAt - a.createdAt),
    remoteClipsVersion: state.remoteClipsVersion + 1
  };
};

export const upsertClip = (state: ClipCollection, clip: RemoteClip): ClipCollection => ({
  remoteClips: [mergeClip(state.remoteClips.find((item) => item.id === clip.id), clip),
    ...state.remoteClips.filter((item) => item.id !== clip.id)].sort((a, b) => b.createdAt - a.createdAt),
  remoteClipsVersion: state.remoteClipsVersion + 1
});

export const updateClip = (state: ClipCollection, id: string, clip: RemoteClip): ClipCollection => ({
  remoteClips: state.remoteClips.map((item) => item.id === id ? mergeClip(item, clip) : item),
  remoteClipsVersion: state.remoteClipsVersion + 1
});

export const removeClip = (state: ClipCollection, id: string): ClipCollection => ({
  remoteClips: state.remoteClips.filter((item) => item.id !== id),
  remoteClipsVersion: state.remoteClipsVersion + 1
});

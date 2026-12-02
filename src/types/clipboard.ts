export type ClipType = "text" | "file";

export type RemoteFileInfo = {
  name: string;
  size: number;
  type: string;
  downloadUrl: string;
};

export type RemoteClipPayload = {
  text?: string | null;
  file?: RemoteFileInfo | null;
};

export type RemoteClip = {
  id: string;
  type: ClipType;
  createdAt: number;
  expiresAt: number;
  maxDownloads: number;
  downloadCount: number;
  accessCode?: string | null;
  accessToken?: string | null;
  payload: RemoteClipPayload;
  directUrl?: string | null;
};

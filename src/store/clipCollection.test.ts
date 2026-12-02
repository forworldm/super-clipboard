import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { applyRemoteSnapshot, upsertClip, updateClip, removeClip } from "./clipCollection";
import type { RemoteClip } from "../types/clipboard";

const clip = (id: string, count = 0): RemoteClip => ({
  id, type: "text", createdAt: 1, expiresAt: 1000,
  maxDownloads: 10, downloadCount: count, payload: { text: id }
});
const initial = () => ({ remoteClips: [clip("a")], remoteClipsVersion: 0, settings: { environmentId: "env" } });

describe("remote clip snapshots", () => {
  it("does not replace a newly created clip with an older in-flight list", () => {
    const before = initial();
    const current = { ...before, ...upsertClip(before, clip("new")) };
    assert.strictEqual(applyRemoteSnapshot(current, before.remoteClips, { environmentId: "env", version: 0 }), current);
    assert.deepStrictEqual(current.remoteClips.map((value) => value.id), ["new", "a"]);
  });

  it("does not resurrect a removed clip from an older list", () => {
    const before = initial();
    const current = { ...before, ...removeClip(before, "a") };
    assert.strictEqual(applyRemoteSnapshot(current, before.remoteClips, { environmentId: "env", version: 0 }), current);
    assert.deepStrictEqual(current.remoteClips, []);
  });

  it("rejects a list belonging to an old environment", () => {
    const state = initial();
    assert.strictEqual(applyRemoteSnapshot(state, [clip("other")], { environmentId: "other-env", version: 0 }), state);
  });

  it("applies a current snapshot and keeps download counts monotonic", () => {
    const state = { ...initial(), remoteClips: [clip("a", 3)] };
    const result = applyRemoteSnapshot(state, [clip("a", 1)], { environmentId: "env", version: 0 });
    assert.strictEqual(result.remoteClips[0].downloadCount, 3);
    assert.strictEqual(result.remoteClipsVersion, 1);
  });

  it("does not lower a count or resurrect a deleted clip during item refresh", () => {
    const state = { ...initial(), remoteClips: [clip("a", 4)] };
    assert.strictEqual(updateClip(state, "a", clip("a", 1)).remoteClips[0].downloadCount, 4);
    assert.strictEqual(upsertClip(state, clip("a", 0)).remoteClips[0].downloadCount, 4);
    assert.deepStrictEqual(updateClip(removeClip(state, "a"), "a", clip("a")).remoteClips, []);
  });
});

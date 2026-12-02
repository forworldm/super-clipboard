export const canUseClipboardApi = (): boolean =>
  typeof navigator !== "undefined" &&
  Boolean(navigator.clipboard) &&
  typeof navigator.clipboard.readText === "function";

export const readFromClipboard = async (): Promise<string | null> => {
  if (!canUseClipboardApi()) {
    return null;
  }

  try {
    return await navigator.clipboard.readText();
  } catch (error) {
    console.warn("无法读取系统剪贴板：", error);
    return null;
  }
};

export const writeToClipboard = async (value: string): Promise<boolean> => {
  if (!value) {
    return false;
  }

  if (typeof navigator !== "undefined" && typeof navigator.clipboard?.writeText === "function") {
    try {
      await navigator.clipboard.writeText(value);
      return true;
    } catch (error) {
      console.warn("写入系统剪贴板失败：", error);
    }
  }

  let textarea: HTMLTextAreaElement | undefined;
  let focused: Element | null = null;
  try {
    focused = document.activeElement;
    textarea = document.createElement("textarea");
    textarea.value = value;
    textarea.style.position = "fixed";
    textarea.style.opacity = "0";
    document.body.appendChild(textarea);
    textarea.focus();
    textarea.select();
    const ok = document.execCommand("copy");
    return ok;
  } catch (error) {
    console.warn("备用复制方式失败：", error);
    return false;
  } finally {
    textarea?.remove();
    if (typeof HTMLElement !== "undefined" && focused instanceof HTMLElement) focused.focus();
  }
};

// Invoke clipboard.write during the click's user activation, while the server
// asynchronously claims a download and supplies the authorized content.
export const writeDeferredToClipboard = async (value: Promise<string>): Promise<boolean> => {
  if (typeof navigator !== "undefined" && typeof navigator.clipboard?.write === "function" &&
      typeof ClipboardItem !== "undefined") {
    try {
      const data = value.then((text) => new Blob([text], { type: "text/plain" }));
      // A browser can reject the write before consuming its promised Blob.
      void data.catch(() => undefined);
      await navigator.clipboard.write([new ClipboardItem({ "text/plain": data })]);
      await value;
      return true;
    } catch {
      // Awaiting value also propagates a denied server claim to the caller.
    }
  }
  return writeToClipboard(await value);
};

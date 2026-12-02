export const throwIfAborted = (signal?: AbortSignal): void => {
  if (signal?.aborted) throw new DOMException("Operation cancelled", "AbortError");
};

export const abortableDelay = (ms: number, signal?: AbortSignal): Promise<void> => {
  throwIfAborted(signal);
  return new Promise((resolve, reject) => {
    const onAbort = () => {
      clearTimeout(timer);
      reject(new DOMException("Operation cancelled", "AbortError"));
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal?.addEventListener("abort", onAbort, { once: true });
  });
};

export const withTimeout = async <T>(
  action: (signal: AbortSignal) => Promise<T>,
  timeoutMs: number,
  parent?: AbortSignal
): Promise<T> => {
  throwIfAborted(parent);
  const controller = new AbortController();
  const onAbort = () => controller.abort();
  parent?.addEventListener("abort", onAbort, { once: true });
  let timedOut = false;
  const timer = setTimeout(() => {
    timedOut = true;
    controller.abort();
  }, timeoutMs);
  try {
    return await action(controller.signal);
  } catch (error) {
    throwIfAborted(parent);
    if (timedOut) {
      throw Object.assign(new Error("Request timeout"), { timeout: true });
    }
    throw error;
  } finally {
    clearTimeout(timer);
    parent?.removeEventListener("abort", onAbort);
  }
};

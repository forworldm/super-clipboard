import { webcrypto } from "node:crypto";
import { File as NodeFile } from "node:buffer";

const originals = new Map<string, PropertyDescriptor | undefined>();

export const stubGlobal = (key: string, value: unknown): void => {
  if (!originals.has(key)) originals.set(key, Object.getOwnPropertyDescriptor(globalThis, key));
  Object.defineProperty(globalThis, key, { configurable: true, writable: true, value });
};

export const restoreGlobals = (): void => {
  for (const [key, descriptor] of originals) {
    if (descriptor) Object.defineProperty(globalThis, key, descriptor);
    else Reflect.deleteProperty(globalThis, key);
  }
  originals.clear();
};

export const installWebGlobals = (): void => {
  if (!globalThis.crypto) stubGlobal("crypto", webcrypto);
  if (!globalThis.File) stubGlobal("File", NodeFile);
};

export const makeStorage = (): Storage => {
  const values = new Map<string, string>();
  return {
    get length() { return values.size; },
    clear: () => values.clear(),
    getItem: (key) => values.get(key) ?? null,
    key: (index) => [...values.keys()][index] ?? null,
    removeItem: (key) => { values.delete(key); },
    setItem: (key, value) => { values.set(key, value); }
  };
};

export const deferred = <T = void>() => {
  let resolve!: (value: T | PromiseLike<T>) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};

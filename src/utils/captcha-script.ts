export type CaptchaProvider = "turnstile" | "recaptcha";

declare global {
  interface Window {
    turnstile?: {
      render: (
        element: HTMLElement,
        options: {
          sitekey: string;
          theme?: "auto" | "light" | "dark";
          callback?: (token: string) => void;
          "expired-callback"?: () => void;
          "error-callback"?: () => void;
        }
      ) => string;
      reset?: (widgetId?: string) => void;
      remove?: (widgetId?: string) => void;
    };
    grecaptcha?: {
      ready: (callback: () => void) => void;
      render: (
        element: HTMLElement,
        options: {
          sitekey: string;
          callback?: (token: string) => void;
          "expired-callback"?: () => void;
          "error-callback"?: () => void;
        }
      ) => number;
      reset: (opt_widget_id?: number) => void;
    };
  }
}

const urls: Record<CaptchaProvider, string> = {
  turnstile: "https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit",
  recaptcha: "https://www.google.com/recaptcha/api.js?render=explicit"
};
const cache = new Map<CaptchaProvider, Promise<void>>();

export const loadCaptchaScript = (provider: CaptchaProvider): Promise<void> => {
  const available = () => provider === "turnstile"
    ? typeof window.turnstile?.render === "function"
    : typeof window.grecaptcha?.render === "function";
  if (available()) return Promise.resolve();
  const cached = cache.get(provider);
  if (cached) return cached;
  let script: HTMLScriptElement;
  let cleanup = () => {};
  const pending = new Promise<void>((resolve, reject) => {
    const existing = document.querySelector<HTMLScriptElement>(`script[data-captcha-provider="${provider}"]`);
    script = existing ?? document.createElement("script");
    const finish = (error?: Error) => {
      cleanup();
      if (error) reject(error);
      else resolve();
    };
    const onLoad = () => finish(available() ? undefined : new Error("Captcha API is unavailable"));
    const onError = () => finish(new Error("Captcha script failed to load"));
    const timer = setTimeout(() => finish(new Error("Captcha script timeout")), 15_000);
    cleanup = () => {
      clearTimeout(timer);
      script.removeEventListener("load", onLoad);
      script.removeEventListener("error", onError);
    };
    script.addEventListener("load", onLoad);
    script.addEventListener("error", onError);
    if (!existing) {
      script.src = urls[provider];
      script.async = true;
      script.defer = true;
      script.dataset.captchaProvider = provider;
      document.head.appendChild(script);
    }
  });
  const result = pending.catch((error: unknown) => {
    cleanup();
    cache.delete(provider);
    script?.remove();
    throw error;
  });
  cache.set(provider, result);
  return result;
};

import { useEffect, useMemo, useRef, useState } from "react";

import { loadCaptchaScript, type CaptchaProvider } from "../utils/captcha-script";
export type { CaptchaProvider } from "../utils/captcha-script";

type Props = {
  provider: CaptchaProvider;
  siteKey: string;
  onTokenChange: (token: string | null) => void;
  resetSignal?: number;
  onError?: (message: string) => void;
  labels?: {
    loading: string;
    error: string;
  };
};

type ScriptStatus = "idle" | "loading" | "ready" | "error";

const Captcha = ({
  provider,
  siteKey,
  onTokenChange,
  resetSignal,
  onError,
  labels
}: Props) => {
  const containerRef = useRef<HTMLDivElement | null>(null);
  const onTokenChangeRef = useRef(onTokenChange);
  const onErrorRef = useRef(onError);
  const [status, setStatus] = useState<ScriptStatus>("idle");
  const loadingLabel = labels?.loading ?? "加载验证码组件…";
  const errorLabel = labels?.error ?? "验证码加载失败，请刷新后重试";

  useEffect(() => {
    onTokenChangeRef.current = onTokenChange;
  }, [onTokenChange]);

  useEffect(() => {
    onErrorRef.current = onError;
  }, [onError]);

  const normalizedKey = useMemo(() => siteKey.trim(), [siteKey]);

  useEffect(() => {
    onTokenChangeRef.current?.(null);
  }, [provider, normalizedKey, resetSignal]);

  useEffect(() => {
    let disposed = false;
    let widgetId: string | number | null = null;
    const mount = async () => {
      if (!containerRef.current || !normalizedKey) {
        return;
      }
      try {
        setStatus("loading");
        await loadCaptchaScript(provider);
        if (disposed || !containerRef.current) {
          return;
        }
        const target = containerRef.current;
        target.innerHTML = "";

        const handleError = () => {
          if (disposed) return;
          setStatus("error");
          onTokenChangeRef.current?.(null);
          onErrorRef.current?.(errorLabel);
        };
        const handleExpired = () => {
          if (disposed) return;
          onTokenChangeRef.current?.(null);
        };
        const handleSuccess = (token: string) => {
          if (disposed) return;
          setStatus("ready");
          onTokenChangeRef.current?.(token);
        };

        if (provider === "turnstile") {
          if (!window.turnstile) {
            throw new Error("Turnstile not available");
          }
          widgetId = window.turnstile.render(target, {
            sitekey: normalizedKey,
            theme: "auto",
            callback: handleSuccess,
            "expired-callback": handleExpired,
            "error-callback": handleError
          });
        } else {
          const recaptcha = window.grecaptcha;
          if (!recaptcha) {
            throw new Error("reCAPTCHA not available");
          }
          recaptcha.ready(() => {
            if (disposed || !containerRef.current) {
              return;
            }
            try {
              widgetId = recaptcha.render(containerRef.current, {
                sitekey: normalizedKey,
                callback: handleSuccess,
                "expired-callback": handleExpired,
                "error-callback": handleError
              });
              setStatus("ready");
            } catch (error) {
              handleError();
              console.warn("Captcha render failed", error);
            }
          });
        }
      } catch (error) {
        if (!disposed) {
          setStatus("error");
          onTokenChangeRef.current?.(null);
          onErrorRef.current?.(errorLabel);
          console.warn("captcha init failed", error);
        }
      }
    };
    void mount();

    return () => {
      disposed = true;
      try {
        if (provider === "turnstile" && widgetId !== null) window.turnstile?.remove?.(widgetId as string);
        if (provider === "recaptcha" && widgetId !== null) window.grecaptcha?.reset(widgetId as number);
      } catch (error) {
        console.warn("Captcha cleanup failed", error);
      }
      widgetId = null;
    };
  }, [provider, normalizedKey, resetSignal, errorLabel]);

  if (!normalizedKey) {
    return null;
  }

  return (
    <div className={`captcha ${status === "loading" ? "captcha--loading" : ""}`}>
      <div ref={containerRef} />
      {status === "loading" ? (
        <span className="captcha__status">
          {loadingLabel}
        </span>
      ) : null}
      {status === "error" ? (
        <span className="captcha__status captcha__status--error">
          {errorLabel}
        </span>
      ) : null}
    </div>
  );
};

export default Captcha;

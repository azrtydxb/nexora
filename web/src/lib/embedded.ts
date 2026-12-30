import { useEffect } from "react";

import type { Schemas } from "@/api/client";
import { applyStoredTheme, themeKey } from "@/lib/theme";

/** True when the page is shown inside another page. */
export const framed = window.self !== window.top;

/**
 * True when another product shows Nexora inside its own interface and signs its users in: that
 * product then owns the menu frame, accounts, theme and sign-out.
 */
export const isEmbedded = (user: Schemas["User"] | null) =>
  framed && user?.source === "proxy";

const screensKey = "nexora-screens";

/** The screens that the embedding product wants as tabs, or null for all of them. */
export function embeddedScreens(): Set<string> | null {
  try {
    const names = (localStorage.getItem(screensKey) ?? "")
      .split(",")
      .map((n) => n.trim())
      .filter(Boolean);
    return names.length ? new Set(names) : null;
  } catch {
    return null; // Storage may be blocked.
  }
}

/** Follows the embedding product's theme, which it stores under `nexora-theme` on the shared origin. */
export function useEmbeddedTheme() {
  useEffect(() => {
    const onStorage = (e: StorageEvent) => {
      if (e.key === themeKey || e.key === null) applyStoredTheme();
    };
    const mq = matchMedia("(prefers-color-scheme: dark)");
    window.addEventListener("storage", onStorage);
    mq.addEventListener("change", applyStoredTheme);
    return () => {
      window.removeEventListener("storage", onStorage);
      mq.removeEventListener("change", applyStoredTheme);
    };
  }, []);
}

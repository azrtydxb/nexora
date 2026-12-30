// Applies the stored theme before first paint to avoid a flash of the wrong theme. A file rather than
// an inline script, so it also runs under a Content-Security-Policy that forbids inline scripts.
try {
  const t = localStorage.getItem("nexora-theme");
  if (
    t === "dark" ||
    (t !== "light" && matchMedia("(prefers-color-scheme: dark)").matches)
  )
    document.documentElement.classList.add("dark");
} catch {
  // Storage may be blocked; the light theme shows until the profile loads.
}

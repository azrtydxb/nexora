/**
 * The path Nexora is served below, without a trailing slash: "" at the root. The server writes it
 * into index.html (from NEXORA_PUBLIC_URL).
 */
export const basePath =
  document.querySelector<HTMLMetaElement>('meta[name="nexora-base"]')
    ?.content ?? "";

/** The absolute path of the management API, for requests outside the typed client. */
export const apiBase = `${basePath}/api/v1`;

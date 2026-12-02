// Client-side format checks for the client prefixes of a zone view. They only spare a round trip:
// the server canonicalises, de-duplicates and enforces the rules.

const hex = /^[0-9a-fA-F]{1,4}$/;

function isIPv4(s: string): boolean {
  const parts = s.split(".");
  return (
    parts.length === 4 &&
    parts.every((p) => /^(0|[1-9]\d{0,2})$/.test(p) && Number(p) <= 255)
  );
}

function isIPv6(s: string): boolean {
  if (s === "" || /[^0-9a-fA-F:.]/.test(s)) return false;
  const halves = s.split("::");
  if (halves.length > 2) return false;
  const groups = (h: string) => (h === "" ? [] : h.split(":"));
  const all = [...groups(halves[0] ?? ""), ...groups(halves[1] ?? "")];
  let width = 0;
  for (let i = 0; i < all.length; i++) {
    const g = all[i] ?? "";
    // an embedded IPv4 address is the last 32 bits
    if (g.includes(".")) {
      if (i !== all.length - 1 || !isIPv4(g)) return false;
      width += 2;
    } else if (hex.test(g)) width += 1;
    else return false;
  }
  return halves.length === 2 ? width <= 7 : width === 8;
}

/** A problem with one entered prefix, or null when it looks valid. */
export function viewCidrProblem(raw: string): string | null {
  const cidr = raw.trim();
  const slash = cidr.indexOf("/");
  if (slash < 0) return `${cidr}: write a prefix such as 10.0.0.0/8`;
  const addr = cidr.slice(0, slash);
  const len = cidr.slice(slash + 1);
  if (!/^\d{1,3}$/.test(len))
    return `${cidr}: the prefix length is not a number`;
  const bits = Number(len);
  if (addr.includes(":")) {
    if (!isIPv6(addr)) return `${cidr}: not a valid IPv6 prefix`;
    if (/^(0{1,4}:){0,5}:?ffff:/i.test(addr) || /^::ffff:/i.test(addr))
      return `${cidr}: IPv4-mapped IPv6 prefixes are not allowed; use IPv4 notation`;
    if (bits > 128) return `${cidr}: an IPv6 prefix length is at most 128`;
    return null;
  }
  if (!isIPv4(addr)) return `${cidr}: not a valid IPv4 or IPv6 prefix`;
  if (bits > 32) return `${cidr}: an IPv4 prefix length is at most 32`;
  return null;
}

/** One prefix per line (commas and blank lines tolerated), trimmed. */
export function parseViewCidrs(text: string): string[] {
  return text
    .split(/[\n,]/)
    .map((s) => s.trim())
    .filter((s) => s !== "");
}

/** The first problem across the entered prefixes, or null; an empty list is a problem. */
export function validateViewCidrs(text: string): string | null {
  const cidrs = parseViewCidrs(text);
  if (cidrs.length === 0) return "Enter at least one client prefix";
  for (const c of cidrs) {
    const p = viewCidrProblem(c);
    if (p) return p;
  }
  return null;
}

/** Lowercase letters, digits and hyphens, 1-63 characters, not "default" (the server checks again). */
export function validateViewName(name: string): string | null {
  if (!/^[a-z0-9-]{1,63}$/.test(name))
    return "Use 1-63 lowercase letters, digits or hyphens";
  if (name === "default") return '"default" is reserved for the default view';
  return null;
}

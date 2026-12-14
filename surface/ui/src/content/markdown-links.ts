const EXTERNAL_OR_NON_FILE_SCHEME = /^(?:https?|mailto|tel|ircs?|xmpp|data|blob|javascript|vbscript):/i;
const WINDOWS_DRIVE_PATH = /^[A-Za-z]:[\\/]/;
const GENERIC_SCHEME = /^[A-Za-z][A-Za-z0-9+.-]*:/;

function safeDecodeURIComponent(value: string): string {
  try {
    return decodeURIComponent(value);
  } catch {
    return value;
  }
}

function stripQueryAndFragment(value: string): string {
  const hashIndex = value.indexOf("#");
  const withoutHash = hashIndex >= 0 ? value.slice(0, hashIndex) : value;
  const queryIndex = withoutHash.indexOf("?");
  return queryIndex >= 0 ? withoutHash.slice(0, queryIndex) : withoutHash;
}

function normalizeAbsolutePath(input: string): string {
  const slashPath = input.replace(/\\/g, "/");
  let prefix = "";
  let rest = slashPath;
  if (WINDOWS_DRIVE_PATH.test(slashPath)) {
    prefix = slashPath.slice(0, 2) + "/";
    rest = slashPath.slice(3);
  } else if (slashPath.startsWith("/")) {
    prefix = "/";
    rest = slashPath.slice(1);
  }
  const parts: string[] = [];
  for (const segment of rest.split("/")) {
    if (!segment || segment === ".") continue;
    if (segment === "..") {
      if (parts.length > 0) parts.pop();
      continue;
    }
    parts.push(segment);
  }
  return prefix + parts.join("/");
}

export function dirnameOfPath(filePath: string): string {
  const trimmed = filePath.trim();
  if (!trimmed) return "";
  const slashPath = trimmed.replace(/\\/g, "/").replace(/\/+$/, "");
  if (!slashPath) return "/";
  if (/^[A-Za-z]:$/.test(slashPath)) return `${slashPath}/`;
  const lastSlash = slashPath.lastIndexOf("/");
  if (lastSlash < 0) return "";
  if (lastSlash === 0) return "/";
  const dir = slashPath.slice(0, lastSlash);
  return /^[A-Za-z]:$/.test(dir) ? `${dir}/` : dir;
}

export function isFileScheme(raw: string | undefined): boolean {
  return typeof raw === "string" && /^file:/i.test(raw.trim());
}

export function isFragmentHref(raw: string | undefined): boolean {
  return typeof raw === "string" && raw.trim().startsWith("#");
}

// Custom react-markdown urlTransform that mirrors defaultUrlTransform while
// preserving file:// URLs so MarkdownBody can intercept them into in-app
// preview/image loaders instead of letting react-markdown wipe them to "".
export function markdownUrlTransform(url: string): string {
  const trimmed = url.trim();
  if (!trimmed) return "";
  if (WINDOWS_DRIVE_PATH.test(trimmed)) return url;
  const colon = trimmed.indexOf(":");
  const question = trimmed.indexOf("?");
  const hash = trimmed.indexOf("#");
  const slash = trimmed.indexOf("/");
  if (
    colon < 0 ||
    (slash >= 0 && colon > slash) ||
    (question >= 0 && colon > question) ||
    (hash >= 0 && colon > hash)
  ) {
    return url;
  }
  if (/^(?:https?|ircs?|mailto|xmpp|tel|file):/i.test(trimmed)) {
    return url;
  }
  return "";
}

export function resolveLocalFileTarget(rawTarget: string | undefined, baseDir?: string): string | null {
  if (!rawTarget) return null;
  const trimmed = rawTarget.trim();
  if (!trimmed || trimmed.startsWith("#") || trimmed.startsWith("//")) return null;
  if (EXTERNAL_OR_NON_FILE_SCHEME.test(trimmed)) return null;

  if (/^file:/i.test(trimmed)) {
    const clean = stripQueryAndFragment(trimmed);
    const match = clean.match(/^file:\/\/([^/]*)(.*)$/i);
    if (!match) return null;
    const host = (match[1] ?? "").toLowerCase();
    if (host && host !== "localhost") return null;
    let decoded = safeDecodeURIComponent(match[2] ?? "");
    if (!decoded) return null;
    // Windows file:///C:/Users/... has a leading slash before drive letter.
    if (/^\/[A-Za-z]:[\\/]/.test(decoded)) {
      decoded = decoded.slice(1);
    }
    return normalizeAbsolutePath(decoded);
  }

  const clean = stripQueryAndFragment(trimmed);
  if (!clean) return null;

  if (WINDOWS_DRIVE_PATH.test(clean)) {
    return normalizeAbsolutePath(safeDecodeURIComponent(clean));
  }

  // Reject any other unknown URI scheme (e.g. vscode://, conversation://).
  if (GENERIC_SCHEME.test(clean)) {
    return null;
  }

  const decoded = safeDecodeURIComponent(clean);
  if (decoded.startsWith("/")) {
    return normalizeAbsolutePath(decoded);
  }

  const base = (baseDir ?? "").trim();
  if (!base) return null;
  const normalizedBase = base.replace(/\\/g, "/").replace(/\/+$/, "");
  const normalizedRel = decoded.replace(/\\/g, "/");
  return normalizeAbsolutePath(`${normalizedBase}/${normalizedRel}`);
}

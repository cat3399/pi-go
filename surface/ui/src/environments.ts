import type { EnvironmentInfo } from "./contracts";

export const LOCAL_ENVIRONMENT_ID = "local";

export function normalizeEnvironmentId(id?: string | null): string {
  const trimmed = (id ?? "").trim();
  return trimmed || LOCAL_ENVIRONMENT_ID;
}

export function isRemoteEnvironment(id?: string | null): boolean {
  return normalizeEnvironmentId(id) !== LOCAL_ENVIRONMENT_ID;
}

export function looksLikeWindowsPath(path: string): boolean {
  const trimmed = path.trim();
  return /^[a-zA-Z]:(?:[\\/]|$)/.test(trimmed) || trimmed.startsWith("\\\\");
}

export function normalizePathForKey(path: string, pathStyle?: "posix" | "windows"): string {
  const trimmed = path.trim();
  if (!trimmed) return "";
  const isWin = pathStyle === "windows" || looksLikeWindowsPath(trimmed);
  let normalized = trimmed.replace(/\\/g, "/");
  if (normalized.startsWith("//")) {
    normalized = `//${normalized.slice(2).replace(/\/{2,}/g, "/")}`;
  } else {
    normalized = normalized.replace(/\/{2,}/g, "/");
  }
  if (normalized !== "/" && !/^[a-zA-Z]:\/$/.test(normalized)) {
    normalized = normalized.replace(/\/+$/, "");
  }
  return isWin ? normalized.toLowerCase() : normalized;
}

export function projectKey(
  path: string,
  environmentId?: string | null,
  pathStyle?: "posix" | "windows",
): string {
  return `${normalizeEnvironmentId(environmentId)}::${normalizePathForKey(path, pathStyle)}`;
}

export function sameProject(
  leftPath: string,
  leftEnvironmentId: string | undefined | null,
  rightPath: string,
  rightEnvironmentId: string | undefined | null,
): boolean {
  return projectKey(leftPath, leftEnvironmentId) === projectKey(rightPath, rightEnvironmentId);
}

export function encodeProjectTarget(environmentId: string | undefined | null, path: string): string {
  return `${normalizeEnvironmentId(environmentId)}::${path}`;
}

export function decodeProjectTarget(value: string): { environmentId: string; path: string } {
  const separator = value.indexOf("::");
  if (separator < 0) {
    return { environmentId: LOCAL_ENVIRONMENT_ID, path: value };
  }
  return {
    environmentId: normalizeEnvironmentId(value.slice(0, separator)),
    path: value.slice(separator + 2),
  };
}

export function environmentDisplayName(
  environments: readonly EnvironmentInfo[] | undefined,
  environmentId?: string | null,
): string {
  const normalized = normalizeEnvironmentId(environmentId);
  const found = environments?.find((item) => item.id === normalized);
  if (found?.name?.trim()) return found.name.trim();
  return normalized === LOCAL_ENVIRONMENT_ID ? "本机" : normalized;
}

export function environmentPathTail(path: string): string {
  const trimmed = path.trim();
  if (!trimmed) return "";
  const parts = trimmed.split(/[\\/]/).filter(Boolean);
  return parts[parts.length - 1] || trimmed;
}

function shellQuoteIfNeeded(value: string): string {
  if (!value) return "''";
  if (/^[a-zA-Z0-9._:/@+-]+$/.test(value)) return value;
  return `'${value.replace(/'/g, "'\\''")}'`;
}

export function formatWorkerPairingCommand(
  hubOrigin: string,
  token: string,
  environmentId: string,
): string {
  const origin = hubOrigin.trim().replace(/\/+$/, "") || "http://<hub-host>:30141";
  return [
    "pi-go worker",
    "--hub",
    shellQuoteIfNeeded(origin),
    "--token",
    shellQuoteIfNeeded(token),
    "--id",
    shellQuoteIfNeeded(environmentId),
  ].join(" ");
}

export function sortEnvironments(environments: readonly EnvironmentInfo[]): EnvironmentInfo[] {
  return [...environments].sort((left, right) => {
    if (left.id === LOCAL_ENVIRONMENT_ID && right.id !== LOCAL_ENVIRONMENT_ID) return -1;
    if (right.id === LOCAL_ENVIRONMENT_ID && left.id !== LOCAL_ENVIRONMENT_ID) return 1;
    return left.id.localeCompare(right.id);
  });
}

export function resolveNewSessionCwdForSwitch(options: {
  currentEnvironmentId?: string | null;
  currentCwd: string;
  targetEnvironmentId?: string | null;
  targetCwd?: string;
  localDefaultCwd?: string;
  environments?: readonly EnvironmentInfo[];
}): string {
  const currentEnvId = normalizeEnvironmentId(options.currentEnvironmentId);
  const targetEnvId = normalizeEnvironmentId(options.targetEnvironmentId);
  const explicitCwd = options.targetCwd?.trim() || "";
  if (explicitCwd) return explicitCwd;
  if (targetEnvId === currentEnvId) return options.currentCwd;
  if (!isRemoteEnvironment(targetEnvId)) return options.localDefaultCwd || "";
  const targetEnvInfo = options.environments?.find((item) => item.id === targetEnvId);
  return targetEnvInfo?.defaultCwd?.trim() || targetEnvInfo?.homeDir?.trim() || "";
}

export function resolveNewSessionCreateCwd(
  cwd: string,
  environmentId?: string | null,
  localDefaultCwd?: string,
): string {
  if (cwd) return cwd;
  return isRemoteEnvironment(environmentId) ? "" : (localDefaultCwd || "");
}

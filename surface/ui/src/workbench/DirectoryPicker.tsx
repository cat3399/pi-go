import { FormEvent, useCallback, useEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { ChevronUp, Folder, HardDrive, Server, X } from "lucide-react";
import type { DirectoryView, EnvironmentInfo, EnvironmentStatus } from "../contracts";
import { isRemoteEnvironment, normalizeEnvironmentId } from "../environments";
import { useDialogFocus } from "../primitives/useDialogFocus";
import { useBackNavigation } from "../primitives/useBackNavigation";

interface DirectoryPickerProps {
  initialPath: string;
  initialEnvironmentId?: string;
  environments?: EnvironmentInfo[];
  title?: string;
  selectLabel?: string;
  load(path?: string, environmentId?: string): Promise<DirectoryView>;
  onCancel(): void;
  onSelect(path: string, environmentId: string): Promise<void>;
}

const STATUS_LABELS: Record<EnvironmentStatus, string> = {
  online: "在线",
  offline: "离线",
  connecting: "连接中",
  error: "错误",
};

function isWindowsDriveRoot(directory: string): boolean {
  return /^[a-zA-Z]:[\\/]?$/.test(directory);
}

export function DirectoryPicker({
  initialPath,
  initialEnvironmentId,
  environments,
  title = "选择工作目录",
  selectLabel = "选择此文件夹",
  load,
  onCancel,
  onSelect,
}: DirectoryPickerProps) {
  const resolvedInitialEnv = normalizeEnvironmentId(initialEnvironmentId);
  const [selectedEnvId, setSelectedEnvId] = useState(resolvedInitialEnv);
  const [currentPath, setCurrentPath] = useState("");
  const [parentPath, setParentPath] = useState<string | null>(null);
  const [pathInput, setPathInput] = useState(initialPath);
  const [directories, setDirectories] = useState<DirectoryView["directories"]>([]);
  const [drives, setDrives] = useState<DirectoryView["drives"]>();
  const [loading, setLoading] = useState(true);
  const [selecting, setSelecting] = useState(false);
  const [error, setError] = useState("");
  const dialogRef = useRef<HTMLDivElement>(null);
  const inputRef = useRef<HTMLInputElement>(null);
  const requestSeqRef = useRef(0);

  useDialogFocus(true, dialogRef, inputRef);
  useBackNavigation(true, () => { if (!selecting) onCancel(); }, 40);

  const navigate = useCallback(async (path: string | undefined, envId: string) => {
    const seq = ++requestSeqRef.current;
    setLoading(true);
    setError("");
    try {
      const value = await load(path, envId);
      if (seq !== requestSeqRef.current) return;
      const resolved = value.path || path || "/";
      setCurrentPath(resolved);
      setParentPath(value.parentPath ?? null);
      setPathInput(resolved);
      setDirectories(value.directories ?? []);
      setDrives(value.drives);
    } catch (loadError) {
      if (seq !== requestSeqRef.current) return;
      setDirectories([]);
      setDrives(undefined);
      setCurrentPath("");
      setParentPath(null);
      setError(loadError instanceof Error ? loadError.message : String(loadError));
    } finally {
      if (seq === requestSeqRef.current) setLoading(false);
    }
  }, [load]);

  useEffect(() => {
    setSelectedEnvId(resolvedInitialEnv);
    void navigate(initialPath || undefined, resolvedInitialEnv);
  }, [initialPath, resolvedInitialEnv, navigate]);

  useEffect(() => {
    const keydown = (event: KeyboardEvent) => {
      if (event.key === "Escape" && !selecting) onCancel();
    };
    document.addEventListener("keydown", keydown);
    return () => document.removeEventListener("keydown", keydown);
  }, [onCancel, selecting]);

  const handleEnvironmentChange = (nextEnvId: string) => {
    const normalized = normalizeEnvironmentId(nextEnvId);
    setSelectedEnvId(normalized);
    const targetEnv = environments?.find((item) => item.id === normalized);
    const nextInitial = normalized === resolvedInitialEnv
      ? (initialPath || targetEnv?.defaultCwd || targetEnv?.homeDir || "")
      : (targetEnv?.defaultCwd || targetEnv?.homeDir || "");
    setPathInput(nextInitial);
    setCurrentPath("");
    setParentPath(null);
    setDirectories([]);
    setDrives(undefined);
    setError("");
    void navigate(nextInitial || undefined, normalized);
  };

  const submitPath = (event: FormEvent) => {
    event.preventDefault();
    const candidate = pathInput.trim();
    if (candidate) void navigate(candidate, selectedEnvId);
  };

  const choose = async () => {
    if (!currentPath || pathInput.trim() !== currentPath) return;
    setSelecting(true);
    setError("");
    try {
      await onSelect(currentPath, selectedEnvId);
    } catch (selectError) {
      setError(selectError instanceof Error ? selectError.message : String(selectError));
      setSelecting(false);
    }
  };

  const envOptions = environments ?? [];
  const showEnvSelector = envOptions.length > 1 || isRemoteEnvironment(selectedEnvId);
  const canNavigateUp = Boolean(parentPath) || isWindowsDriveRoot(currentPath);
  const canSelect = Boolean(currentPath) && pathInput.trim() === currentPath && !selecting;

  return createPortal(
    <div
      ref={dialogRef}
      className="pi-directory-backdrop"
      role="dialog"
      aria-modal="true"
      aria-label={title}
      tabIndex={-1}
      onMouseDown={(event) => {
        if (event.target === event.currentTarget && !selecting) onCancel();
      }}
    >
      <section className={`pi-directory-picker ${showEnvSelector ? "has-env-selector" : ""}`}>
        <header>
          <h2>{title}</h2>
          <button type="button" aria-label="关闭" disabled={selecting} onClick={onCancel}>
            <X size={17} />
          </button>
        </header>
        {showEnvSelector && (
          <div className="pi-directory-env-bar">
            <Server size={14} aria-hidden="true" />
            <label htmlFor="pi-directory-env-select">执行环境</label>
            <select
              id="pi-directory-env-select"
              aria-label="选择执行环境"
              disabled={selecting}
              value={selectedEnvId}
              onChange={(event) => handleEnvironmentChange(event.target.value)}
            >
              {envOptions.length === 0 && (
                <option value={selectedEnvId}>{selectedEnvId}</option>
              )}
              {envOptions.map((item) => (
                <option key={item.id} value={item.id}>
                  {item.name || item.id} ({item.driver} · {STATUS_LABELS[item.status] ?? item.status})
                </option>
              ))}
              {envOptions.length > 0 && !envOptions.some((item) => item.id === selectedEnvId) && (
                <option value={selectedEnvId}>{selectedEnvId}</option>
              )}
            </select>
          </div>
        )}
        <form onSubmit={submitPath}>
          <button
            type="button"
            aria-label="上一级目录"
            disabled={loading || !canNavigateUp}
            onClick={() => void navigate(parentPath ?? undefined, selectedEnvId)}
          >
            <ChevronUp size={17} />
          </button>
          <input
            ref={inputRef}
            value={pathInput}
            aria-label="目录路径"
            placeholder="/path/to/project or ~/project"
            autoComplete="off"
            spellCheck={false}
            onChange={(event) => {
              setPathInput(event.target.value);
              setError("");
            }}
          />
          <button type="submit" disabled={loading || !pathInput.trim()}>前往</button>
        </form>
        <div className="pi-directory-list">
          {loading ? (
            <p>正在读取目录…</p>
          ) : drives ? (
            drives.map((drive) => (
              <button type="button" key={drive.path} title={drive.path} onClick={() => void navigate(drive.path, selectedEnvId)}>
                <HardDrive size={15} />
                <span>{drive.name}</span>
              </button>
            ))
          ) : directories.length > 0 ? (
            directories.map((directory) => (
              <button
                type="button"
                key={directory.path}
                title={directory.path}
                onClick={() => void navigate(directory.path, selectedEnvId)}
              >
                <Folder size={15} />
                <span>{directory.name}</span>
              </button>
            ))
          ) : (
            !error && <p>没有子目录</p>
          )}
          {error && <p className="pi-directory-error">{error}</p>}
        </div>
        <footer>
          <button type="button" disabled={selecting} onClick={onCancel}>取消</button>
          <button type="button" disabled={!canSelect} onClick={() => void choose()}>
            {selecting ? "正在选择…" : selectLabel}
          </button>
        </footer>
      </section>
    </div>,
    document.body,
  );
}

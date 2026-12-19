import { FormEvent, useEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { FolderOpen, GitFork, LoaderCircle, X } from "lucide-react";
import type { DirectoryView, EnvironmentInfo, SessionInfo } from "../contracts";
import {
  environmentDisplayName,
  environmentStatusLabel,
  normalizeEnvironmentId,
  resolveForkTargetCwd,
} from "../environments";
import { useBackNavigation } from "../primitives/useBackNavigation";
import { useDialogFocus } from "../primitives/useDialogFocus";
import { DirectoryPicker } from "./DirectoryPicker";

interface ForkSessionDialogProps {
  session: SessionInfo;
  environments: EnvironmentInfo[];
  localDefaultCwd?: string;
  browseDirectories(path?: string, environmentId?: string): Promise<DirectoryView>;
  onCancel(): void;
  onConfirm(environmentId: string, cwd?: string): Promise<void>;
}

function defaultTargetEnvironment(
  environments: readonly EnvironmentInfo[],
  sourceEnvId: string,
): string {
  const candidates = environments.filter((item) => item.id !== sourceEnvId);
  const preferred = candidates.find((item) => item.status === "online" || item.status === "ready");
  if (preferred) return preferred.id;
  if (candidates[0]) return candidates[0].id;
  return environments[0]?.id ?? sourceEnvId;
}

function sessionLabel(session: SessionInfo): string {
  const title = session.name?.trim() || session.firstMessage?.trim();
  if (title && title !== "(no messages)") return title;
  const parts = session.cwd.split(/[\\/]/).filter(Boolean);
  return parts[parts.length - 1] || session.id;
}

export function ForkSessionDialog({
  session,
  environments,
  localDefaultCwd,
  browseDirectories,
  onCancel,
  onConfirm,
}: ForkSessionDialogProps) {
  const sourceEnvId = normalizeEnvironmentId(session.environmentId);
  const initialTargetEnv = useMemo(
    () => defaultTargetEnvironment(environments, sourceEnvId),
    [environments, sourceEnvId],
  );
  const [targetEnvId, setTargetEnvId] = useState(initialTargetEnv);
  const [targetCwd, setTargetCwd] = useState(() =>
    resolveForkTargetCwd({
      targetEnvironmentId: initialTargetEnv,
      localDefaultCwd,
      environments,
    }),
  );
  const [pickerOpen, setPickerOpen] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState("");
  const dialogRef = useRef<HTMLDivElement>(null);
  const selectRef = useRef<HTMLSelectElement>(null);

  useDialogFocus(!pickerOpen, dialogRef, selectRef);
  useBackNavigation(!pickerOpen, () => {
    if (!submitting) onCancel();
  }, 40);

  useEffect(() => {
    if (pickerOpen) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape" && !submitting) onCancel();
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [onCancel, pickerOpen, submitting]);

  const handleEnvChange = (nextId: string) => {
    const normalized = normalizeEnvironmentId(nextId);
    setTargetEnvId(normalized);
    setError("");
    setTargetCwd(
      normalized === sourceEnvId
        ? session.cwd
        : resolveForkTargetCwd({
            targetEnvironmentId: normalized,
            localDefaultCwd,
            environments,
          }),
    );
  };

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (submitting) return;
    const resolvedCwd = resolveForkTargetCwd({
      targetEnvironmentId: targetEnvId,
      targetCwd,
      localDefaultCwd,
      environments,
    });
    if (!resolvedCwd) {
      setError("请填写或选择目标工作目录");
      return;
    }
    setSubmitting(true);
    setError("");
    try {
      await onConfirm(targetEnvId, targetCwd.trim() || undefined);
    } catch (forkError) {
      setError(forkError instanceof Error ? forkError.message : String(forkError));
      setSubmitting(false);
    }
  };

  const sourceEnvLabel = environmentDisplayName(environments, sourceEnvId);
  const defaultCwdHint = resolveForkTargetCwd({
    targetEnvironmentId: targetEnvId,
    localDefaultCwd,
    environments,
  });

  return (
    <>
      {createPortal(
        <div
          ref={dialogRef}
          className="pi-directory-backdrop"
          role="dialog"
          aria-modal="true"
          aria-label="派生会话到其他环境"
          tabIndex={-1}
          onMouseDown={(event) => {
            if (event.target === event.currentTarget && !submitting) onCancel();
          }}
        >
          <section className="pi-fork-dialog">
            <header>
              <div className="pi-fork-dialog-heading">
                <GitFork size={16} aria-hidden="true" />
                <h2>派生会话到其他环境</h2>
              </div>
              <button type="button" aria-label="关闭" disabled={submitting} onClick={onCancel}>
                <X size={17} />
              </button>
            </header>

            <form className="pi-env-switcher-form pi-fork-dialog-form" onSubmit={(event) => void submit(event)}>
              <div className="pi-fork-source">
                <strong title={sessionLabel(session)}>{sessionLabel(session)}</strong>
                <small title={`${sourceEnvLabel}:${session.cwd}`}>
                  来源：{sourceEnvLabel} · <code>{session.cwd}</code>
                </small>
              </div>

              <label>
                目标执行环境
                <select
                  ref={selectRef}
                  aria-label="目标执行环境"
                  disabled={submitting}
                  value={targetEnvId}
                  onChange={(event) => handleEnvChange(event.target.value)}
                >
                  {environments.map((item) => (
                    <option key={item.id} value={item.id}>
                      {item.name || item.id} ({item.driver} · {environmentStatusLabel(item.status)})
                    </option>
                  ))}
                  {!environments.some((item) => item.id === targetEnvId) && (
                    <option value={targetEnvId}>{targetEnvId}</option>
                  )}
                </select>
              </label>

              <label>
                目标工作目录{defaultCwdHint ? "（可选，留空使用环境默认目录）" : ""}
                <div className="pi-env-switcher-cwd-row">
                  <input
                    aria-label="目标工作目录"
                    placeholder={defaultCwdHint || "/workspace 或 C:\\Projects"}
                    autoComplete="off"
                    spellCheck={false}
                    disabled={submitting}
                    value={targetCwd}
                    onChange={(event) => {
                      setTargetCwd(event.target.value);
                      setError("");
                    }}
                  />
                  <button
                    type="button"
                    className="pi-env-browse-btn"
                    disabled={submitting}
                    title="浏览目标环境目录"
                    aria-label="浏览目标环境目录"
                    onClick={() => setPickerOpen(true)}
                  >
                    <FolderOpen size={14} />
                  </button>
                </div>
              </label>

              <p className="pi-env-switcher-hint">
                直接从本机历史日志派生新会话，无需源环境在线；原会话保持不变。
              </p>

              {error && <p className="pi-settings-error" role="alert">{error}</p>}

              <div className="pi-env-switcher-actions">
                <button type="button" disabled={submitting} onClick={onCancel}>取消</button>
                <button type="submit" className="pi-env-primary-btn" disabled={submitting}>
                  {submitting && <LoaderCircle size={13} className="pi-loading-spinner" />}
                  <span>{submitting ? "正在派生…" : "派生会话"}</span>
                </button>
              </div>
            </form>
          </section>
        </div>,
        document.body,
      )}

      {pickerOpen && (
        <DirectoryPicker
          initialPath={targetCwd}
          initialEnvironmentId={targetEnvId}
          environments={environments}
          title="选择目标工作目录"
          selectLabel="使用此目录"
          load={browseDirectories}
          onCancel={() => setPickerOpen(false)}
          onSelect={async (path, envId) => {
            setTargetEnvId(normalizeEnvironmentId(envId));
            setTargetCwd(path);
            setError("");
            setPickerOpen(false);
          }}
        />
      )}
    </>
  );
}

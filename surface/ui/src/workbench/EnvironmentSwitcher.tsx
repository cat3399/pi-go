import { FormEvent, useEffect, useRef, useState } from "react";
import { ChevronDown, FolderOpen, LoaderCircle } from "lucide-react";
import type { DirectoryView, EnvironmentInfo, EnvironmentStatus } from "../contracts";
import {
  environmentDisplayName,
  environmentPathTail,
  normalizeEnvironmentId,
} from "../environments";
import { AnchoredPopover } from "../primitives/AnchoredPopover";
import { DirectoryPicker } from "./DirectoryPicker";

interface EnvironmentSwitcherProps {
  environments: EnvironmentInfo[];
  activeEnvironmentId: string;
  sessionEnvironmentId?: string;
  workingDirectory: string;
  hasActiveSession: boolean;
  busy: boolean;
  readOnly: boolean;
  browseDirectories(path?: string, environmentId?: string): Promise<DirectoryView>;
  onSwitch(environmentId: string, cwd?: string): Promise<void>;
}

const STATUS_LABELS: Record<EnvironmentStatus, string> = {
  online: "在线",
  offline: "离线",
  connecting: "连接中",
  error: "错误",
};

export function EnvironmentSwitcher(props: EnvironmentSwitcherProps) {
  const activeEnvId = normalizeEnvironmentId(props.activeEnvironmentId);
  const activeEnv = props.environments.find((item) => item.id === activeEnvId);
  const envLabel = environmentDisplayName(props.environments, activeEnvId);
  const cwdTail = environmentPathTail(props.workingDirectory);
  const indicatorText = cwdTail ? `${envLabel}:${cwdTail}` : envLabel;
  const fullTooltip = props.workingDirectory ? `${envLabel}:${props.workingDirectory}` : envLabel;

  const [open, setOpen] = useState(false);
  const [pickerOpen, setPickerOpen] = useState(false);
  const [targetEnvId, setTargetEnvId] = useState(activeEnvId);
  const [targetCwd, setTargetCwd] = useState(props.workingDirectory);
  const [switching, setSwitching] = useState(false);
  const [error, setError] = useState("");
  const triggerRef = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    if (!open) return;
    setTargetEnvId(activeEnvId);
    setTargetCwd(props.workingDirectory);
    setError("");
  }, [open, activeEnvId, props.workingDirectory]);

  const handleEnvSelect = (nextId: string) => {
    const normalized = normalizeEnvironmentId(nextId);
    setTargetEnvId(normalized);
    setError("");
    if (normalized === activeEnvId) {
      setTargetCwd(props.workingDirectory);
    } else {
      const targetInfo = props.environments.find((item) => item.id === normalized);
      setTargetCwd(targetInfo?.defaultCwd || targetInfo?.homeDir || "");
    }
  };

  const canSwitch = !props.readOnly && (!props.hasActiveSession || !props.busy) && !switching;

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (!canSwitch) return;
    setSwitching(true);
    setError("");
    try {
      await props.onSwitch(targetEnvId, targetCwd.trim() || undefined);
      setOpen(false);
    } catch (switchError) {
      setError(switchError instanceof Error ? switchError.message : String(switchError));
    } finally {
      setSwitching(false);
    }
  };

  const sessionOriginEnv = props.sessionEnvironmentId
    ? normalizeEnvironmentId(props.sessionEnvironmentId)
    : activeEnvId;
  const status: EnvironmentStatus = activeEnv?.status ?? (activeEnvId === "local" ? "online" : "offline");

  return (
    <>
      <button
        ref={triggerRef}
        type="button"
        className={`pi-env-switcher-trigger ${open ? "is-open" : ""}`}
        title={props.readOnly ? `当前执行环境（只读）：${fullTooltip}` : `执行环境：${fullTooltip}（点击切换）`}
        aria-label={`当前执行环境 ${fullTooltip}`}
        aria-haspopup={props.readOnly ? undefined : "dialog"}
        aria-expanded={props.readOnly ? undefined : open}
        disabled={props.readOnly}
        onClick={() => setOpen((value) => !value)}
      >
        <span className={`pi-env-dot is-${status}`} aria-hidden="true" />
        <span className="pi-env-switcher-label">{indicatorText}</span>
        {!props.readOnly && <ChevronDown size={12} aria-hidden="true" />}
      </button>

      <AnchoredPopover
        anchorRef={triggerRef}
        open={open && !pickerOpen}
        className="pi-env-switcher-popover"
        role="dialog"
        aria-label="切换执行环境"
        minWidth={300}
        onDismiss={() => {
          if (!switching) setOpen(false);
        }}
      >
        <form className="pi-env-switcher-form" onSubmit={(event) => void submit(event)}>
          <div className="pi-env-switcher-header">
            <strong>切换执行环境</strong>
            {props.hasActiveSession && sessionOriginEnv !== activeEnvId && (
              <small>会话原环境：{environmentDisplayName(props.environments, sessionOriginEnv)}</small>
            )}
          </div>

          <label>
            目标环境
            <select
              aria-label="目标执行环境"
              disabled={switching}
              value={targetEnvId}
              onChange={(event) => handleEnvSelect(event.target.value)}
            >
              {props.environments.map((item) => (
                <option key={item.id} value={item.id}>
                  {item.name || item.id} ({item.driver} · {STATUS_LABELS[item.status] ?? item.status})
                </option>
              ))}
              {!props.environments.some((item) => item.id === targetEnvId) && (
                <option value={targetEnvId}>{targetEnvId}</option>
              )}
            </select>
          </label>

          <label>
            工作目录（可选，留空使用环境默认目录）
            <div className="pi-env-switcher-cwd-row">
              <input
                aria-label="目标工作目录"
                placeholder="/workspace 或 C:\\Projects"
                autoComplete="off"
                spellCheck={false}
                disabled={switching}
                value={targetCwd}
                onChange={(event) => {
                  setTargetCwd(event.target.value);
                  setError("");
                }}
              />
              <button
                type="button"
                className="pi-env-browse-btn"
                disabled={switching}
                title="浏览目标环境目录"
                onClick={() => setPickerOpen(true)}
              >
                <FolderOpen size={14} />
              </button>
            </div>
          </label>

          {props.hasActiveSession && props.busy && (
            <p className="pi-env-switcher-hint" role="status">任务运行中，请等待空闲后再切换执行环境。</p>
          )}
          {error && <p className="pi-settings-error" role="alert">{error}</p>}

          <div className="pi-env-switcher-actions">
            <button type="button" disabled={switching} onClick={() => setOpen(false)}>取消</button>
            <button type="submit" className="pi-env-primary-btn" disabled={!canSwitch}>
              {switching && <LoaderCircle size={13} className="pi-loading-spinner" />}
              <span>{switching ? "切换中…" : "切换环境"}</span>
            </button>
          </div>
        </form>
      </AnchoredPopover>

      {pickerOpen && (
        <DirectoryPicker
          initialPath={targetCwd}
          initialEnvironmentId={targetEnvId}
          environments={props.environments}
          title="选择目标工作目录"
          selectLabel="使用此目录"
          load={props.browseDirectories}
          onCancel={() => setPickerOpen(false)}
          onSelect={async (path, envId) => {
            setTargetEnvId(normalizeEnvironmentId(envId));
            setTargetCwd(path);
            setPickerOpen(false);
          }}
        />
      )}
    </>
  );
}

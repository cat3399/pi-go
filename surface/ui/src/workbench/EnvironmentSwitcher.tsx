import { FormEvent, useState } from "react";
import { Check, ChevronLeft, FolderOpen, LoaderCircle } from "lucide-react";
import type { EnvironmentInfo, EnvironmentStatus } from "../contracts";
import {
  environmentDisplayName,
  environmentStatusLabel,
  normalizeEnvironmentId,
  resolveEnvironmentStatus,
} from "../environments";

export interface EnvironmentSwitchPanelProps {
  environments: EnvironmentInfo[];
  activeEnvironmentId: string;
  interrupted?: boolean;
  sessionEnvironmentId?: string;
  targetEnvironmentId: string;
  targetCwd: string;
  hasActiveSession: boolean;
  busy: boolean;
  readOnly: boolean;
  onSelectEnvironment(environmentId: string): void;
  onChangeTargetCwd(cwd: string): void;
  onBrowse(): void;
  onSwitch(environmentId: string, cwd?: string): Promise<void>;
  onBack?: () => void;
  onCancel: () => void;
}

export function EnvironmentSwitchPanel(props: EnvironmentSwitchPanelProps) {
  const activeEnvId = normalizeEnvironmentId(props.activeEnvironmentId);
  const targetEnvId = normalizeEnvironmentId(props.targetEnvironmentId);
  const [switching, setSwitching] = useState(false);
  const [error, setError] = useState("");

  const canSwitch = !props.readOnly && (!props.hasActiveSession || !props.busy) && !switching;

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (!canSwitch) return;
    setSwitching(true);
    setError("");
    try {
      await props.onSwitch(targetEnvId, props.targetCwd.trim() || undefined);
      props.onCancel();
    } catch (switchError) {
      setError(switchError instanceof Error ? switchError.message : String(switchError));
    } finally {
      setSwitching(false);
    }
  };

  const sessionOriginEnv = props.sessionEnvironmentId
    ? normalizeEnvironmentId(props.sessionEnvironmentId)
    : activeEnvId;

  const hasTargetInList = props.environments.some((item) => item.id === targetEnvId);

  return (
    <form className="pi-env-panel" onSubmit={(event) => void submit(event)}>
      {props.onBack ? (
        <button
          type="button"
          className="pi-topbar-menu-back"
          disabled={switching}
          onClick={props.onBack}
        >
          <ChevronLeft size={15} aria-hidden="true" />
          <span>执行环境</span>
        </button>
      ) : (
        <div className="pi-env-panel-title">执行环境</div>
      )}

      {props.interrupted && <p className="pi-env-switcher-hint" role="status">执行已暂停。请重新选择当前环境或切换到其他环境。</p>}
      {props.hasActiveSession && sessionOriginEnv !== activeEnvId && (
        <p className="pi-env-panel-origin">
          原会话环境：{environmentDisplayName(props.environments, sessionOriginEnv)}
        </p>
      )}

      <div className="pi-env-option-list" role="radiogroup" aria-label="目标执行环境">
        {props.environments.map((item) => {
          const selected = item.id === targetEnvId;
          const status: EnvironmentStatus = resolveEnvironmentStatus(item, item.id);
          return (
            <button
              key={item.id}
              type="button"
              role="radio"
              aria-checked={selected}
              className={`pi-env-option ${selected ? "is-selected" : ""}`}
              disabled={switching}
              onClick={() => {
                setError("");
                props.onSelectEnvironment(item.id);
              }}
            >
              <span className="pi-env-option-main">
                <span className={`pi-env-dot is-${status}`} aria-hidden="true" />
                <span className="pi-env-option-name">{item.name || item.id}</span>
              </span>
              <span className="pi-env-option-meta">
                <span>{item.driver} · {environmentStatusLabel(status)}</span>
                <span className="pi-env-option-check" aria-hidden="true">
                  {selected ? <Check size={14} /> : null}
                </span>
              </span>
            </button>
          );
        })}
        {!hasTargetInList && (
          <button
            type="button"
            role="radio"
            aria-checked={true}
            className="pi-env-option is-selected"
            disabled={switching}
            onClick={() => {
              setError("");
              props.onSelectEnvironment(targetEnvId);
            }}
          >
            <span className="pi-env-option-main">
              <span className="pi-env-dot is-offline" aria-hidden="true" />
              <span className="pi-env-option-name">{targetEnvId}</span>
            </span>
            <span className="pi-env-option-meta">
              <span>离线</span>
              <span className="pi-env-option-check" aria-hidden="true">
                <Check size={14} />
              </span>
            </span>
          </button>
        )}
      </div>

      <label className="pi-env-cwd-field">
        <span>工作目录</span>
        <div className="pi-env-switcher-cwd-row">
          <input
            aria-label="目标工作目录"
            placeholder="留空使用环境默认目录"
            autoComplete="off"
            spellCheck={false}
            disabled={switching}
            value={props.targetCwd}
            onChange={(event) => {
              setError("");
              props.onChangeTargetCwd(event.target.value);
            }}
          />
          <button
            type="button"
            className="pi-env-browse-btn"
            disabled={switching}
            title="浏览目标环境目录"
            aria-label="浏览目标环境目录"
            onClick={props.onBrowse}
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
        <button type="button" disabled={switching} onClick={props.onCancel}>取消</button>
        <button type="submit" className="pi-env-primary-btn" disabled={!canSwitch}>
          {switching && <LoaderCircle size={13} className="pi-loading-spinner" />}
          <span>{switching ? "切换中…" : props.interrupted && activeEnvId === targetEnvId ? "重新选择" : "切换环境"}</span>
        </button>
      </div>
    </form>
  );
}

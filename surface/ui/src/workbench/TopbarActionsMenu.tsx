import { useCallback, useEffect, useRef, useState } from "react";
import { ChevronRight, Ellipsis, Laptop, Server, SquareTerminal } from "lucide-react";
import type { DirectoryView, EnvironmentInfo, EnvironmentStatus } from "../contracts";
import {
  environmentDisplayName,
  environmentPathTail,
  isRemoteEnvironment,
  normalizeEnvironmentId,
  resolveEnvironmentStatus,
} from "../environments";
import { AnchoredPopover } from "../primitives/AnchoredPopover";
import { DirectoryPicker } from "./DirectoryPicker";
import { EnvironmentSwitchPanel } from "./EnvironmentSwitcher";

type MenuPage = "root" | "environment";

export interface TopbarActionsMenuProps {
  showTerminal: boolean;
  terminalOpen: boolean;
  onToggleTerminal(): void;
  showEnvironment: boolean;
  environments: EnvironmentInfo[];
  activeEnvironmentId: string;
  interrupted?: boolean;
  sessionEnvironmentId?: string;
  workingDirectory: string;
  hasActiveSession: boolean;
  busy: boolean;
  readOnly: boolean;
  browseDirectories(path?: string, environmentId?: string): Promise<DirectoryView>;
  onSwitchEnvironment(environmentId: string, cwd?: string): Promise<void>;
}

export function TopbarActionsMenu(props: TopbarActionsMenuProps) {
  const activeEnvId = normalizeEnvironmentId(props.activeEnvironmentId);
  const [open, setOpen] = useState(false);
  const [page, setPage] = useState<MenuPage>("root");
  const [pickerOpen, setPickerOpen] = useState(false);
  const [targetEnvId, setTargetEnvId] = useState(activeEnvId);
  const [targetCwd, setTargetCwd] = useState(props.workingDirectory);
  const triggerRef = useRef<HTMLButtonElement>(null);

  const activeEnv = props.environments.find((item) => item.id === activeEnvId);
  const envLabel = environmentDisplayName(props.environments, activeEnvId);
  const cwdTail = environmentPathTail(props.workingDirectory);
  const fullEnvTooltip = props.workingDirectory ? `${envLabel}:${props.workingDirectory}` : envLabel;
  const status: EnvironmentStatus = props.interrupted ? "offline" : resolveEnvironmentStatus(activeEnv, activeEnvId);
  const remoteActive = isRemoteEnvironment(activeEnvId);
  const showStatusDot = props.showEnvironment && (remoteActive || status === "error" || status === "offline");

  useEffect(() => {
    if (!open) {
      setPage("root");
      setPickerOpen(false);
    } else if (!pickerOpen) {
      setTargetEnvId(activeEnvId);
      setTargetCwd(props.workingDirectory);
    }
  }, [open, activeEnvId, props.workingDirectory]);

  const handleSelectEnvironment = useCallback((nextId: string) => {
    const normalized = normalizeEnvironmentId(nextId);
    setTargetEnvId(normalized);
    if (normalized === activeEnvId) {
      setTargetCwd(props.workingDirectory);
    } else {
      const targetInfo = props.environments.find((item) => item.id === normalized);
      setTargetCwd(targetInfo?.defaultCwd || targetInfo?.homeDir || "");
    }
  }, [activeEnvId, props.environments, props.workingDirectory]);

  const closeMenu = useCallback(() => {
    setOpen(false);
    setPage("root");
    setPickerOpen(false);
  }, []);

  if (!props.showTerminal && !props.showEnvironment) return null;

  const triggerTitle = props.showEnvironment
    ? `更多操作 · 执行环境：${fullEnvTooltip}`
    : "更多操作";

  return (
    <div className="pi-topbar-actions">
      <button
        ref={triggerRef}
        type="button"
        className={`pi-icon-button pi-topbar-more-trigger ${open ? "is-open" : ""}`}
        aria-label="更多操作"
        title={triggerTitle}
        aria-haspopup="menu"
        aria-expanded={open}
        onClick={() => setOpen((value) => !value)}
      >
        <Ellipsis size={17} strokeWidth={1.8} />
        {showStatusDot && <span className={`pi-topbar-more-dot is-${status}`} aria-hidden="true" />}
      </button>

      <AnchoredPopover
        anchorRef={triggerRef}
        open={open && !pickerOpen}
        className={`pi-topbar-menu-popover is-${page}`}
        role={page === "root" ? "menu" : "dialog"}
        aria-label={page === "root" ? "更多操作" : "切换执行环境"}
        minWidth={page === "environment" ? 308 : 244}
        maxHeight={460}
        onDismiss={closeMenu}
      >
        {page === "root" ? (
          <div className="pi-topbar-menu-root">
            {props.showTerminal && (
              <button
                type="button"
                role="menuitem"
                className="pi-topbar-menu-row"
                aria-pressed={props.terminalOpen}
                onClick={() => {
                  props.onToggleTerminal();
                  closeMenu();
                }}
              >
                <span className="pi-topbar-menu-row-main">
                  <SquareTerminal size={15} strokeWidth={1.8} aria-hidden="true" />
                  <span>终端</span>
                </span>
                <span className="pi-topbar-menu-row-meta">
                  {props.terminalOpen ? <span className="pi-topbar-menu-state is-active">已打开</span> : null}
                </span>
              </button>
            )}

            {props.showEnvironment && (
              <button
                type="button"
                role="menuitem"
                className="pi-topbar-menu-row"
                title={props.readOnly ? `当前执行环境（只读）：${fullEnvTooltip}` : `执行环境：${fullEnvTooltip}`}
                disabled={props.readOnly}
                onClick={() => setPage("environment")}
              >
                <span className="pi-topbar-menu-row-main">
                  {remoteActive ? <Server size={15} strokeWidth={1.8} aria-hidden="true" /> : <Laptop size={15} strokeWidth={1.8} aria-hidden="true" />}
                  <span>{props.interrupted ? "执行已暂停" : "执行环境"}</span>
                </span>
                <span className="pi-topbar-menu-row-meta">
                  <span className={`pi-env-dot is-${status}`} aria-hidden="true" />
                  <span className="pi-topbar-menu-env-value">{cwdTail && remoteActive ? `${envLabel}:${cwdTail}` : envLabel}</span>
                  {!props.readOnly && <ChevronRight size={15} className="pi-topbar-menu-chevron" aria-hidden="true" />}
                </span>
              </button>
            )}
          </div>
        ) : (
          <EnvironmentSwitchPanel
            environments={props.environments}
            activeEnvironmentId={activeEnvId}
            interrupted={props.interrupted}
            sessionEnvironmentId={props.sessionEnvironmentId}
            targetEnvironmentId={targetEnvId}
            targetCwd={targetCwd}
            hasActiveSession={props.hasActiveSession}
            busy={props.busy}
            readOnly={props.readOnly}
            onSelectEnvironment={handleSelectEnvironment}
            onChangeTargetCwd={setTargetCwd}
            onBrowse={() => setPickerOpen(true)}
            onSwitch={props.onSwitchEnvironment}
            onBack={() => setPage("root")}
            onCancel={closeMenu}
          />
        )}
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
    </div>
  );
}

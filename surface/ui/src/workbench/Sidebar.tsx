import { KeyboardEvent, memo, MouseEvent, useEffect, useMemo, useRef, useState } from "react";
import { Check, Copy, Ellipsis, FileText, Folder, FolderOpen, GitFork, LoaderCircle, MessageSquare, Pencil, Plus, Settings, SquarePen, Trash2, X } from "lucide-react";
import type { BackendInfo, EnvironmentInfo, EnvironmentStatus, FileList, ProjectInfo, SessionInfo } from "../contracts";
import {
  environmentDisplayName,
  environmentStatusLabel,
  isRemoteEnvironment,
  normalizeEnvironmentId,
  projectKey,
  resolveEnvironmentStatus,
} from "../environments";
import { AnchoredPopover } from "../primitives/AnchoredPopover";
import { BackendIcon } from "../primitives/BackendIcon";
import { IconAction } from "../primitives/InlineActions";
import { ContextMenu, useContextMenu } from "../primitives/ContextMenu";
import { writeClipboardText } from "../clipboard";
import { InlineConfirmation } from "../primitives/InlineConfirmation";
import { OverlayScrollbar } from "../primitives/OverlayScrollbar";
import { FileTree } from "./FileTree";
import type { DirectoryWindow } from "./application-data";

interface SidebarProps {
  open: boolean;
  section: "sessions" | "files";
  projects: ProjectInfo[];
  sessions: SessionInfo[];
  environments?: EnvironmentInfo[];
  backends?: BackendInfo[];
  directory(project: string, search?: string, environmentId?: string): DirectoryWindow | undefined;
  watchDirectory(project: string, search?: string, environmentId?: string): () => void;
  loadDirectory(project: string, search?: string, more?: boolean, force?: boolean, environmentId?: string): Promise<DirectoryWindow>;
  hasMoreProjects: boolean;
  loadProjects(): Promise<void>;
  runningSessionIds: string[];
  unreadSessionIds: string[];
  activeSessionId: string | null;
  activeEnvironmentId?: string;
  isSessionReadOnly(id: string): boolean;
  sessionHref?(sessionId: string): string;
  activePreviewPath: string;
  workingDirectory: string;
  fileRefreshKey: number;
  listFiles(path: string): Promise<FileList>;
  downloadFile(path: string): Promise<void>;
  deleteFile(path: string): Promise<void>;
  onMentionFile(value: string): void;
  onPreviewFile(path: string): void;
  onFileDeleted(path: string): void;
  onSectionChange(section: "sessions" | "files"): void;
  onClose(): void;
  onAddProject(): void;
  onRemoveProject(path: string, environmentId?: string): Promise<void>;
  onNewSession(cwd?: string, environmentId?: string): void;
  onSelect(sessionId: string): void;
  onRename(sessionId: string, name: string): Promise<void>;
  onDelete(sessionId: string): Promise<void>;
  onForkTo?(session: SessionInfo): void;
  onOpenSettings(): void;
}

function sessionTitle(session: SessionInfo): string {
  const title = session.name?.trim() || session.firstMessage?.trim();
  if (title && title !== "(no messages)") return title;
  const parts = session.cwd.split(/[\\/]/).filter(Boolean);
  return parts[parts.length - 1] || "新会话";
}

function pathName(path: string): string {
  const parts = path.split(/[\\/]/).filter(Boolean);
  return parts[parts.length - 1] || path || "项目";
}

function SessionRow({
  session,
  active,
  readOnly,
  backendName,
  remoteDelete,
  canForkTo,
  onSelect,
  onRename,
  onDelete,
  onForkTo,
  running,
  unread,
  href,
}: {
  session: SessionInfo;
  active: boolean;
  readOnly: boolean;
  backendName?: string;
  remoteDelete: boolean;
  canForkTo: boolean;
  onSelect(): void;
  onRename(name: string): Promise<void>;
  onDelete(): Promise<void>;
  onForkTo?(): void;
  running: boolean;
  unread: boolean;
  href?: string;
}) {
  const [renaming, setRenaming] = useState(false);
  const [renameValue, setRenameValue] = useState("");
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [working, setWorking] = useState(false);
  const [error, setError] = useState("");
  const [copied, setCopied] = useState(false);
  const inputRef = useRef<HTMLInputElement>(null);

  const startRename = () => {
    setError("");
    setRenameValue(session.name?.trim() || session.firstMessage?.trim() || "");
    setRenaming(true);
    requestAnimationFrame(() => inputRef.current?.select());
  };

  const copyID = async () => {
    setError("");
    setCopied(false);
    try {
      await writeClipboardText(session.id);
      setCopied(true);
    } catch (error) {
      setError(error instanceof Error ? error.message : String(error));
    }
  };

  useEffect(() => {
    if (!copied) return;
    const timer = window.setTimeout(() => setCopied(false), 1500);
    return () => window.clearTimeout(timer);
  }, [copied]);

  const menu = useContextMenu<"rename" | "fork-to" | "copy-id" | "delete", HTMLAnchorElement | HTMLButtonElement>((action) => {
    if (action === "rename") startRename();
    if (action === "fork-to") onForkTo?.();
    if (action === "copy-id") void copyID();
    if (action === "delete") { setError(""); setConfirmDelete(true); }
  });
  const triggerProps = {
    ref: (element: HTMLAnchorElement | HTMLButtonElement | null) => { menu.anchorRef.current = element; },
    "aria-haspopup": "menu" as const,
    "aria-expanded": menu.open,
    "aria-keyshortcuts": "Shift+F10",
    onPointerDown: menu.onPointerDown,
    onContextMenu: menu.onContextMenu,
    onKeyDown: menu.onTriggerKeyDown,
    onClickCapture: menu.onClickCapture,
  };

  const commitRename = async () => {
    const name = renameValue.trim();
    if (!name) {
      setRenaming(false);
      return;
    }
    setWorking(true);
    setError("");
    try {
      await onRename(name);
      setRenaming(false);
    } catch (renameError) {
      setError(renameError instanceof Error ? renameError.message : String(renameError));
    } finally {
      setWorking(false);
    }
  };

  const remove = async (event: MouseEvent) => {
    event.stopPropagation();
    setWorking(true);
    setError("");
    try {
      await onDelete();
    } catch (deleteError) {
      setError(deleteError instanceof Error ? deleteError.message : String(deleteError));
      setConfirmDelete(true);
    } finally {
      setWorking(false);
    }
  };

  const unbindOnly = Boolean(session.backend) && !remoteDelete;

  if (confirmDelete && !readOnly) {
    return (
      <InlineConfirmation
        className="pi-session-item pi-session-confirm"
        message={error || (unbindOnly ? "从 pi-go 移除？（保留外部记录）" : "删除这个会话？")}
        working={working}
        onConfirm={(event) => void remove(event)}
        onCancel={() => {
          setConfirmDelete(false);
          setError("");
        }}
      />
    );
  }

  if (renaming && !readOnly) {
    return (
      <div className="pi-session-item pi-session-renaming">
        <input
          ref={inputRef}
          value={renameValue}
          disabled={working}
          aria-label="会话名称"
          onChange={(event) => setRenameValue(event.target.value)}
          onBlur={() => {
            if (!working) void commitRename();
          }}
          onKeyDown={(event) => {
            if (event.key === "Enter") void commitRename();
            if (event.key === "Escape") setRenaming(false);
          }}
        />
      </div>
    );
  }

  const rowLabel = sessionTitle(session);
  const rowTooltip = session.backend ? `${backendName || session.backend} · ${rowLabel}` : rowLabel;
  const content = <>
    {session.backend && <BackendIcon backend={session.backend} size={12} className="pi-session-backend-icon" />}
    <span className="pi-session-title">{rowLabel}</span>
    {copied && <Check size={12} role="status" aria-label="已复制对话 ID" />}
    {running && <LoaderCircle className="pi-session-running-spinner pi-loading-spinner" size={12} role="img" aria-label="运行中" />}
    {unread && <i className="pi-session-unread" role="img" aria-label="未读" />}
  </>;
  return (
    <>
    <div
      className={`pi-session-item ${active ? "is-active" : ""} ${menu.open ? "is-menu-open" : ""}`}
      title={rowTooltip}
    >
      {href ? <a {...triggerProps} className="pi-session-open" href={href} aria-current={active ? "page" : undefined}
        onClick={(event) => {
          if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
          event.preventDefault(); menu.dismiss(); onSelect();
        }}>{content}</a>
        : <button {...triggerProps} className="pi-session-open" type="button" aria-current={active ? "true" : undefined} onClick={() => { menu.dismiss(); onSelect(); }}>{content}</button>}
      <ContextMenu name={sessionTitle(session)} menu={menu} items={[
        { id: "rename", label: "重命名", icon: <Pencil size={15} />, disabled: readOnly },
        ...(!session.backend && canForkTo && onForkTo
          ? [{ id: "fork-to" as const, label: "派生到其他环境…", icon: <GitFork size={15} /> }]
          : []),
        { id: "copy-id", label: "复制对话 ID", icon: <Copy size={15} /> },
        { id: "delete", label: unbindOnly ? "从 pi-go 移除" : "删除", icon: <Trash2 size={15} />, disabled: readOnly, danger: true },
      ]} />
    </div>
    {error && <div className="pi-sidebar-row-error" role="alert">{error}</div>}
    </>
  );
}

interface ProjectGroup {
  key: string;
  environmentId: string;
  environmentLabel?: string;
  environmentStatus: EnvironmentStatus;
  root: string;
  name: string;
  modified: string;
  sessions: SessionInfo[];
}

function ProjectSessions(props: {
  project: ProjectGroup;
  backendsById: Map<string, BackendInfo>;
  canForkTo: boolean;
  activeSessionId: string | null;
  isSessionReadOnly(id: string): boolean;
  sessionHref?(sessionId: string): string;
  runningSessionIds: Set<string>;
  unreadSessionIds: Set<string>;
  directory(project: string, search?: string, environmentId?: string): DirectoryWindow | undefined;
  watchDirectory(project: string, search?: string, environmentId?: string): () => void;
  loadDirectory(project: string, search?: string, more?: boolean, force?: boolean, environmentId?: string): Promise<DirectoryWindow>;
  onNewSession(cwd: string, environmentId?: string): void;
  onRemoveProject(path: string, environmentId?: string): Promise<void>;
  onSelect(sessionId: string): void;
  onRename(sessionId: string, name: string): Promise<void>;
  onDelete(sessionId: string): Promise<void>;
  onForkTo?(session: SessionInfo): void;
}) {
  const containsActive = props.project.sessions.some((session) => session.id === props.activeSessionId);
  const [open, setOpen] = useState(containsActive);
  const [menuOpen, setMenuOpen] = useState(false);
  const [removing, setRemoving] = useState(false);
  const [removeError, setRemoveError] = useState("");
  const [loading, setLoading] = useState(false);
  const directory = props.directory(props.project.root, "", props.project.environmentId);
  const sessions = directory?.sessions ?? props.project.sessions;
  const listRef = useRef<HTMLDivElement>(null);
  const menuButtonRef = useRef<HTMLButtonElement>(null);
  const loadingRef = useRef(false);
  const [loadFailed, setLoadFailed] = useState(false);

  useEffect(() => { if (containsActive) setOpen(true); }, [containsActive]);

  useEffect(() => {
    if (!open) return;
    const release = props.watchDirectory(props.project.root, "", props.project.environmentId);
    let current = true;
    loadingRef.current = true;
    setLoading(sessions.length === 0);
    void props.loadDirectory(props.project.root, "", false, false, props.project.environmentId).catch(() => setLoadFailed(true)).finally(() => {
      if (current) { loadingRef.current = false; setLoading(false); }
    });
    return () => { current = false; loadingRef.current = false; release(); };
  }, [open, props.project.root, props.project.environmentId, props.loadDirectory, props.watchDirectory]);

  const loadMore = () => {
    if (loadingRef.current) return;
    loadingRef.current = true;
    setLoading(true); setLoadFailed(false);
    void props.loadDirectory(props.project.root, "", Boolean(directory?.next), loadFailed, props.project.environmentId)
      .catch(() => setLoadFailed(true))
      .finally(() => { loadingRef.current = false; setLoading(false); });
  };

  const removeProject = async () => {
    setRemoving(true);
    setRemoveError("");
    try {
      await props.onRemoveProject(props.project.root, props.project.environmentId);
    } catch (error) {
      setRemoveError(error instanceof Error ? error.message : String(error));
      setRemoving(false);
    }
  };

  const remote = isRemoteEnvironment(props.project.environmentId);
  const tooltip = remote
    ? `${props.project.environmentLabel || props.project.environmentId}:${props.project.root}`
    : props.project.root;

  return (
    <div className={`pi-project ${open ? "is-open" : ""}`}>
      <div className="pi-project-row">
        <button
          className="pi-project-toggle"
          type="button"
          title={tooltip}
          aria-expanded={open}
          onClick={() => setOpen((value) => !value)}
        >
          {open ? <FolderOpen size={16} /> : <Folder size={16} />}
          <span className="pi-project-title-wrap">
            <span className="pi-project-name">{props.project.name}</span>
            {remote && (
              <span
                className={`pi-env-badge is-${props.project.environmentStatus}`}
                title={`执行环境：${props.project.environmentLabel || props.project.environmentId}（${environmentStatusLabel(props.project.environmentStatus)}）`}
              >
                <span className="pi-env-dot" aria-hidden="true" />
                <span>{props.project.environmentLabel || props.project.environmentId}</span>
              </span>
            )}
          </span>
        </button>
        <div className="pi-project-actions">
          <IconAction
            className="pi-project-new-session"
            label={`在 ${props.project.name} 中新建对话`}
            onClick={() => props.onNewSession(props.project.root, props.project.environmentId)}
          >
            <SquarePen size={15} />
          </IconAction>
          <IconAction
            ref={menuButtonRef}
            className="pi-project-more"
            label={`${props.project.name} 项目菜单`}
            aria-haspopup="menu"
            aria-expanded={menuOpen}
            title={removeError || undefined}
            onClick={(event) => {
              event.stopPropagation();
              setMenuOpen((value) => !value);
            }}
          >
            <Ellipsis size={16} />
          </IconAction>
          <AnchoredPopover
            anchorRef={menuButtonRef}
            open={menuOpen}
            className="pi-project-menu"
            role="menu"
            minWidth={132}
            onDismiss={() => setMenuOpen(false)}
          >
            <button
              type="button"
              role="menuitem"
              disabled={removing}
              title="仅从项目列表移除，不会删除项目文件或历史会话"
              onClick={(event) => {
                event.stopPropagation();
                void removeProject();
              }}
            >
              <Trash2 size={14} />
              <span>{removing ? "正在删除…" : "删除项目"}</span>
            </button>
          </AnchoredPopover>
        </div>
      </div>
      {open && (
        <div ref={listRef} className="pi-project-sessions" aria-busy={loading || undefined}>
          {sessions.map((session) => (
            <SessionRow
              key={session.id}
              session={session}
              active={session.id === props.activeSessionId}
              readOnly={props.isSessionReadOnly(session.id)}
              backendName={session.backend ? props.backendsById.get(session.backend)?.name : undefined}
              remoteDelete={session.backend ? Boolean(props.backendsById.get(session.backend)?.remoteDelete) : true}
              canForkTo={props.canForkTo}
              href={props.sessionHref?.(session.id)}
              running={props.runningSessionIds.has(session.id)}
              unread={props.unreadSessionIds.has(session.id)}
              onSelect={() => props.onSelect(session.id)}
              onRename={(name) => props.onRename(session.id, name)}
              onDelete={() => props.onDelete(session.id)}
              onForkTo={props.onForkTo ? () => props.onForkTo!(session) : undefined}
            />
          ))}
          {(directory?.next || loading || loadFailed) && (
            <button className="pi-sidebar-more" type="button" disabled={loading} onClick={loadMore}>
              {loading && <LoaderCircle className="pi-loading-spinner" size={13} aria-hidden="true" />}
              {loading ? "正在加载…" : loadFailed ? "加载失败，重试" : "展开更多对话"}
            </button>
          )}
        </div>
      )}
    </div>
  );
}

export const Sidebar = memo(function Sidebar(props: SidebarProps) {
  const [projectsLoading, setProjectsLoading] = useState(false);
  const [projectsFailed, setProjectsFailed] = useState(false);
  const loadProjects = () => {
    if (projectsLoading) return;
    setProjectsLoading(true); setProjectsFailed(false);
    void props.loadProjects().catch(() => setProjectsFailed(true)).finally(() => setProjectsLoading(false));
  };
  const sidebarRef = useRef<HTMLElement>(null);
  const sessionListRef = useRef<HTMLElement>(null);
  const selectSection = (section: "sessions" | "files", focus = false) => {
    props.onSectionChange(section);
    if (focus) {
      requestAnimationFrame(() => document.getElementById(`pi-sidebar-${section}-tab`)?.focus());
    }
  };
  const onTabKeyDown = (event: KeyboardEvent, section: "sessions" | "files") => {
    let next: "sessions" | "files" | null = null;
    if (event.key === "ArrowLeft" || event.key === "ArrowRight") {
      next = section === "sessions" ? "files" : "sessions";
    } else if (event.key === "Home") {
      next = "sessions";
    } else if (event.key === "End") {
      next = "files";
    }
    if (!next) return;
    event.preventDefault();
    selectSection(next, true);
  };
  const backendsById = useMemo(
    () => new Map((props.backends ?? []).map((item) => [item.id, item])),
    [props.backends],
  );
  const environmentsById = useMemo(
    () => new Map((props.environments ?? []).map((item) => [item.id, item])),
    [props.environments],
  );
  const projects = useMemo(() => {
    const groups = new Map<string, SessionInfo[]>();
    for (const session of props.sessions) {
      const root = session.projectRoot || session.cwd;
      const envId = normalizeEnvironmentId(session.environmentId);
      const envInfo = environmentsById.get(envId);
      const key = projectKey(root, envId, envInfo?.pathStyle);
      const values = groups.get(key) ?? [];
      values.push(session);
      groups.set(key, values);
    }
    return (props.projects ?? [])
      .map((project): ProjectGroup => {
        const root = project.path;
        const envId = normalizeEnvironmentId(project.environmentId);
        const envInfo = environmentsById.get(envId);
        const key = projectKey(root, envId, envInfo?.pathStyle);
        const sessions = groups.get(key) ?? [];
        const ordered = [...sessions].sort((left, right) => right.modified.localeCompare(left.modified));
        return {
          key,
          environmentId: envId,
          environmentLabel: isRemoteEnvironment(envId) ? (envInfo?.name?.trim() || envId) : undefined,
          environmentStatus: resolveEnvironmentStatus(envInfo, envId),
          root,
          name: pathName(root),
          modified: project.modified,
          sessions: ordered,
        };
      })
      .sort((left, right) => right.modified.localeCompare(left.modified) || left.key.localeCompare(right.key));
  }, [props.projects, props.sessions, environmentsById]);
  const runningSessionIds = useMemo(() => new Set(props.runningSessionIds), [props.runningSessionIds]);
  const unreadSessionIds = useMemo(() => new Set(props.unreadSessionIds), [props.unreadSessionIds]);

  useEffect(() => {
    if (!props.open) return;
    const closeOutside = (event: PointerEvent) => {
      if (!sidebarRef.current?.closest(".pi-workbench.is-mobile") && window.innerWidth >= 800) return;
      const target = event.target instanceof Element ? event.target : null;
      if (target && (sidebarRef.current?.contains(target) || target.closest(".pi-sidebar-toggle"))) return;
      props.onClose();
    };
    document.addEventListener("pointerdown", closeOutside, true);
    return () => document.removeEventListener("pointerdown", closeOutside, true);
  }, [props.open, props.onClose]);

  return (
    <>
      <button
        className={`pi-sidebar-backdrop ${props.open ? "is-open" : ""}`}
        type="button"
        tabIndex={props.open ? 0 : -1}
        aria-label="关闭侧栏"
        onPointerDown={props.onClose}
        onClick={props.onClose}
      />
      <aside
        ref={sidebarRef}
        id="pi-workbench-sidebar"
        className={`pi-sidebar ${props.open ? "is-open" : ""}`}
        aria-label="会话"
        aria-hidden={!props.open}
        inert={!props.open}
      >
        <div className="pi-sidebar-titlebar" />
        <header className="pi-sidebar-header">
          <span className="pi-wordmark">pi</span>
          <button className="pi-sidebar-mobile-close" type="button" aria-label="关闭侧栏" onClick={props.onClose}>
            <X size={18} />
          </button>
        </header>
        <div className="pi-sidebar-primary">
          <button className="pi-new-session" type="button" onClick={() => props.onNewSession()}>
            <SquarePen size={16} />
            <span>新会话</span>
          </button>
          <div className="pi-sidebar-tabs" role="tablist" aria-label="侧栏内容">
            <button
              id="pi-sidebar-sessions-tab"
              type="button"
              role="tab"
              aria-selected={props.section === "sessions"}
              aria-controls="pi-sidebar-panel"
              tabIndex={props.section === "sessions" ? 0 : -1}
              className={props.section === "sessions" ? "is-active" : ""}
              onClick={() => selectSection("sessions")}
              onKeyDown={(event) => onTabKeyDown(event, "sessions")}
            >
              <MessageSquare size={13} />
              会话
            </button>
            <button
              id="pi-sidebar-files-tab"
              type="button"
              role="tab"
              aria-selected={props.section === "files"}
              aria-controls="pi-sidebar-panel"
              tabIndex={props.section === "files" ? 0 : -1}
              className={props.section === "files" ? "is-active" : ""}
              onClick={() => selectSection("files")}
              onKeyDown={(event) => onTabKeyDown(event, "files")}
            >
              <FileText size={13} />
              文件
            </button>
          </div>
        </div>
        <div
          id="pi-sidebar-panel"
          className="pi-session-scroll pi-overlay-scroll-host"
          role="tabpanel"
          aria-labelledby={`pi-sidebar-${props.section}-tab`}
        >
          {props.section === "sessions" ? (
            <>
              <nav ref={sessionListRef} className="pi-session-list pi-overlay-scroll-viewport">
                <div className="pi-sidebar-section-heading">
                  <span>项目</span>
                  <IconAction label="添加项目" onClick={props.onAddProject}>
                    <Plus size={16} />
                  </IconAction>
                </div>
                {projects.map((project) => (
                  <ProjectSessions
                    key={project.key}
                    project={project}
                    backendsById={backendsById}
                    canForkTo={(props.environments?.length ?? 0) > 1 && Boolean(props.onForkTo)}
                    activeSessionId={props.activeSessionId}
                    isSessionReadOnly={props.isSessionReadOnly}
                    sessionHref={props.sessionHref}
                    runningSessionIds={runningSessionIds}
                    unreadSessionIds={unreadSessionIds}
                    directory={props.directory}
                    watchDirectory={props.watchDirectory}
                    loadDirectory={props.loadDirectory}
                    onNewSession={props.onNewSession}
                    onRemoveProject={props.onRemoveProject}
                    onSelect={props.onSelect}
                    onRename={props.onRename}
                    onDelete={props.onDelete}
                    onForkTo={props.onForkTo}
                  />
                ))}
                {(props.hasMoreProjects || projectsLoading || projectsFailed) && (
                  <button className="pi-sidebar-more" type="button" disabled={projectsLoading} onClick={loadProjects}>
                    {projectsLoading && <LoaderCircle className="pi-loading-spinner" size={13} aria-hidden="true" />}
                    {projectsLoading ? "正在加载…" : projectsFailed ? "加载失败，重试" : "展开更多工作目录"}
                  </button>
                )}
              </nav>
              <OverlayScrollbar viewportRef={sessionListRef} />
            </>
          ) : (
            <FileTree
              cwd={props.workingDirectory}
              environmentId={props.activeEnvironmentId}
              environmentLabel={isRemoteEnvironment(props.activeEnvironmentId)
                ? environmentDisplayName(props.environments, props.activeEnvironmentId)
                : undefined}
              refreshKey={props.fileRefreshKey}
              activePreviewPath={props.activePreviewPath}
              listFiles={props.listFiles}
              downloadFile={props.downloadFile}
              deleteFile={props.deleteFile}
              onMention={props.onMentionFile}
              onPreview={props.onPreviewFile}
              onDeleted={props.onFileDeleted}
            />
          )}
        </div>
        <button className="pi-sidebar-settings" type="button" onClick={props.onOpenSettings}>
          <Settings size={16} />
          <span>设置</span>
        </button>
      </aside>
    </>
  );
});

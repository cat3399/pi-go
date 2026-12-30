import { FormEvent, useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  Download,
  ExternalLink,
  Eye,
  FileCode2,
  LoaderCircle,
  Package,
  Pencil,
  Plus,
  RefreshCw,
  Search,
  ShieldAlert,
  ShieldCheck,
  Trash2,
  X,
} from "lucide-react";
import type {
  ApplicationClient,
  PromptResourcesView,
  PromptTemplateInfo,
  ProjectTrustStatus,
  ResourceDiagnostic,
  RuntimeSettingsSnapshot,
  SkillInfo,
  SkillSearchResult,
  SkillsView,
  SkillUpdateResult,
} from "../contracts";
import { InlineConfirmation } from "../primitives/InlineConfirmation";
import { Switch } from "../primitives/Switch";
import { useMutationCoordinator } from "./mutation-queue";

const errorText = (error: unknown) => (error instanceof Error ? error.message : String(error));

function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1).replace(/\.0$/, "")} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

function fileBaseName(filePath: string): string {
  const parts = filePath.split(/[\\/]/).filter(Boolean);
  return parts[parts.length - 1] || filePath;
}

function scopeLabel(scope: string): string {
  if (scope === "project") return "项目";
  if (scope === "user" || scope === "global") return "全局";
  return scope || "全局";
}

function parseFrontmatterMarkdown(raw: string): { meta: Record<string, string>; body: string } {
  const normalized = raw.replace(/\r\n/g, "\n");
  if (!normalized.startsWith("---\n")) {
    return { meta: {}, body: normalized };
  }
  const closing = normalized.indexOf("\n---\n", 4);
  if (closing < 0) {
    return { meta: {}, body: normalized };
  }
  const header = normalized.slice(4, closing);
  const body = normalized.slice(closing + 5).replace(/^\n/, "");
  const meta: Record<string, string> = {};
  for (const line of header.split("\n")) {
    const colon = line.indexOf(":");
    if (colon <= 0) continue;
    const key = line.slice(0, colon).trim();
    let val = line.slice(colon + 1).trim();
    if ((val.startsWith('"') && val.endsWith('"')) || (val.startsWith("'") && val.endsWith("'"))) {
      val = val.slice(1, -1);
    }
    if (key) meta[key] = val;
  }
  return { meta, body };
}

function DiagnosticsBanner({ diagnostics }: { diagnostics: ResourceDiagnostic[] }) {
  if (!diagnostics.length) return null;
  return (
    <div className="pi-diagnostic-banner" role="alert">
      <ShieldAlert size={15} />
      <div>
        {diagnostics.map((item, index) => (
          <div key={index}>
            {item.collision
              ? `同名冲突 "${item.collision.name}"：已采用 ${item.collision.winnerPath}，忽略 ${item.collision.loserPath}`
              : item.message}
          </div>
        ))}
      </div>
    </div>
  );
}

function ExtraPathsDetails({
  title,
  paths,
  placeholder,
  disabled,
  onSave,
}: {
  title: string;
  paths: string[];
  placeholder: string;
  disabled: boolean;
  onSave(nextPaths: string[]): Promise<void>;
}) {
  const [input, setInput] = useState("");
  const [busy, setBusy] = useState(false);

  const addPath = async (event: FormEvent) => {
    event.preventDefault();
    const trimmed = input.trim();
    if (!trimmed || paths.includes(trimmed)) return;
    setBusy(true);
    try {
      await onSave([...paths, trimmed]);
      setInput("");
    } finally {
      setBusy(false);
    }
  };

  const removePath = async (target: string) => {
    setBusy(true);
    try {
      await onSave(paths.filter((p) => p !== target));
    } finally {
      setBusy(false);
    }
  };

  return (
    <details className="pi-clean-details">
      <summary>
        {title}
        {paths.length > 0 ? ` (${paths.length})` : ""}
      </summary>
      <div className="pi-clean-details-body">
        <form className="pi-settings-inline-form" onSubmit={(e) => void addPath(e)}>
          <input
            type="text"
            value={input}
            disabled={disabled || busy}
            placeholder={placeholder}
            onChange={(e) => setInput(e.target.value)}
          />
          <button type="submit" disabled={disabled || busy || !input.trim()}>
            <Plus size={13} /> 添加路径
          </button>
        </form>
        {paths.length > 0 && (
          <div className="pi-path-chip-list">
            {paths.map((item) => (
              <div className="pi-path-chip" key={item}>
                <code>{item}</code>
                <button
                  type="button"
                  className="pi-icon-button"
                  aria-label={`移除路径 ${item}`}
                  disabled={disabled || busy}
                  onClick={() => void removePath(item)}
                >
                  <Trash2 size={13} />
                </button>
              </div>
            ))}
          </div>
        )}
      </div>
    </details>
  );
}

export function SkillsAndPromptsSettings({
  client,
  cwd,
  environmentId,
  onChanged,
}: {
  client: ApplicationClient;
  cwd: string;
  environmentId?: string;
  onChanged?(): void;
}) {
  const [tab, setTab] = useState<"loaded" | "market" | "prompts">("loaded");
  const [trust, setTrust] = useState<ProjectTrustStatus | null>(null);
  const [skillsView, setSkillsView] = useState<SkillsView | null>(null);
  const skillsViewRef = useRef<SkillsView | null>(null);
  const [promptsView, setPromptsView] = useState<PromptResourcesView | null>(null);
  const [settingsSnap, setSettingsSnap] = useState<RuntimeSettingsSnapshot | null>(null);
  const [hydratedIdentity, setHydratedIdentity] = useState<string | null>(null);
  const identity = `${cwd}\u0000${environmentId ?? ""}`;
  const hydrated = hydratedIdentity === identity;
  const [error, setError] = useState("");

  // Loaded skills state
  const [skillSearch, setSkillSearch] = useState("");
  const [checkingUpdates, setCheckingUpdates] = useState(false);
  const [updates, setUpdates] = useState<Record<string, SkillUpdateResult>>({});
  const [updatingKey, setUpdatingKey] = useState("");
  const [removingSkillPath, setRemovingSkillPath] = useState("");
  const [skillEditor, setSkillEditor] = useState<{
    isEdit?: boolean;
    scope: "global" | "project";
    name: string;
    description: string;
    allowModelInvocation: boolean;
    body: string;
  } | null>(null);

  // Market state
  const [installScope, setInstallScope] = useState<"global" | "project">("global");
  const [marketQuery, setMarketQuery] = useState("");
  const [marketSearching, setMarketSearching] = useState(false);
  const [marketResults, setMarketResults] = useState<SkillSearchResult[]>([]);
  const [marketSearched, setMarketSearched] = useState(false);
  const [directPkg, setDirectPkg] = useState("");
  const [installingPkg, setInstallingPkg] = useState("");

  // Prompts & Instructions state
  const [removingTemplatePath, setRemovingTemplatePath] = useState("");
  const [templateEditor, setTemplateEditor] = useState<{
    isEdit?: boolean;
    scope: "global" | "project";
    name: string;
    description: string;
    argumentHint: string;
    content: string;
  } | null>(null);

  // Resource viewer modal/subpanel
  const [viewer, setViewer] = useState<{ title: string; path: string; content: string } | null>(null);

  const applySkillsView = useCallback((next: SkillsView | null) => {
    skillsViewRef.current = next;
    setSkillsView(next);
  }, []);

  const revalidateAll = useCallback(
    async (isCurrent: () => boolean) => {
      const [trustRes, skillsRes, promptsRes, runtimeRes] = await Promise.all([
        cwd && client.projectTrust ? client.projectTrust(cwd, environmentId).catch(() => null) : Promise.resolve(null),
        client.skills ? client.skills(cwd, environmentId).catch(() => null) : Promise.resolve(null),
        client.promptResources ? client.promptResources(cwd, environmentId).catch(() => null) : Promise.resolve(null),
        client.runtimeSettings ? client.runtimeSettings(cwd, environmentId).catch(() => null) : Promise.resolve(null),
      ]);
      if (!isCurrent()) return;
      setTrust(trustRes);
      applySkillsView(skillsRes);
      setPromptsView(promptsRes);
      setSettingsSnap(runtimeRes);
      setHydratedIdentity(identity);
      onChanged?.();
    },
    [applySkillsView, client, cwd, environmentId, identity, onChanged],
  );

  const mutations = useMutationCoordinator({
    revalidate: revalidateAll,
    onError: (cause) => setError(errorText(cause)),
  });

  useEffect(() => {
    let active = true;
    const isCurrent = mutations.beginRead();
    setError("");
    Promise.all([
      cwd && client.projectTrust ? client.projectTrust(cwd, environmentId).catch(() => null) : Promise.resolve(null),
      client.skills ? client.skills(cwd, environmentId).catch(() => null) : Promise.resolve(null),
      client.promptResources ? client.promptResources(cwd, environmentId).catch(() => null) : Promise.resolve(null),
      client.runtimeSettings ? client.runtimeSettings(cwd, environmentId).catch(() => null) : Promise.resolve(null),
    ])
      .then(([trustRes, skillsRes, promptsRes, runtimeRes]) => {
        if (!active || !isCurrent()) return;
        setTrust(trustRes);
        applySkillsView(skillsRes);
        setPromptsView(promptsRes);
        setSettingsSnap(runtimeRes);
        setHydratedIdentity(identity);
      })
      .catch((cause) => {
        if (!active) return;
        setError(errorText(cause));
        setHydratedIdentity(identity);
      });
    return () => {
      active = false;
    };
  }, [applySkillsView, client, cwd, environmentId, identity, mutations]);

  const toggleSkillInvocation = (skill: SkillInfo, allowAuto: boolean) => {
    if (!client.setSkillModelInvocation) return;
    setError("");
    if (skillsViewRef.current) {
      applySkillsView({
        ...skillsViewRef.current,
        skills: skillsViewRef.current.skills.map((item) =>
          item.filePath === skill.filePath
            ? { ...item, disableModelInvocation: !allowAuto }
            : item,
        ),
      });
    }
    void mutations.enqueue(async () => {
      await client.setSkillModelInvocation!(cwd, skill.filePath, !allowAuto, environmentId);
    });
  };

  const openViewer = async (title: string, filePath: string) => {
    if (!client.readPromptResource) return;
    setError("");
    try {
      const content = await client.readPromptResource(cwd, filePath, environmentId);
      setViewer({ title, path: filePath, content });
    } catch (cause) {
      setError(errorText(cause));
    }
  };

  const openEditSkill = async (skill: SkillInfo) => {
    if (!client.readPromptResource) return;
    setError("");
    try {
      const raw = await client.readPromptResource(cwd, skill.filePath, environmentId);
      const parsed = parseFrontmatterMarkdown(raw);
      setSkillEditor({
        isEdit: true,
        scope: skill.sourceInfo.scope === "project" ? "project" : "global",
        name: skill.name,
        description: parsed.meta.description || skill.description,
        allowModelInvocation: !skill.disableModelInvocation,
        body: parsed.body,
      });
    } catch (cause) {
      setError(errorText(cause));
    }
  };

  const submitSkillEditor = (event: FormEvent) => {
    event.preventDefault();
    if (!skillEditor || !client.saveCustomSkill) return;
    setError("");
    const payload = {
      scope: skillEditor.scope,
      cwd,
      environmentId,
      name: skillEditor.name.trim(),
      description: skillEditor.description.trim(),
      disableModelInvocation: !skillEditor.allowModelInvocation,
      body: skillEditor.body,
    };
    void mutations.enqueue(
      async () => {
        await client.saveCustomSkill!(payload);
        setSkillEditor(null);
      },
      { scope: "save-skill" },
    );
  };

  const checkUpdates = async () => {
    if (!client.checkSkillUpdates) return;
    setCheckingUpdates(true);
    setError("");
    try {
      const results = await client.checkSkillUpdates(cwd);
      const nextMap: Record<string, SkillUpdateResult> = {};
      for (const item of results) {
        nextMap[`${item.scope}:${item.package}`] = item;
      }
      setUpdates(nextMap);
    } catch (cause) {
      setError(errorText(cause));
    } finally {
      setCheckingUpdates(false);
    }
  };

  const runSkillUpdate = async (pkg: string, scope: "global" | "project") => {
    if (!client.updateSkill) return;
    const key = `${scope}:${pkg}`;
    setUpdatingKey(key);
    setError("");
    try {
      await client.updateSkill(cwd, pkg, scope);
      await revalidateAll(() => true);
      setUpdates((cur) => {
        const copy = { ...cur };
        delete copy[key];
        return copy;
      });
    } catch (cause) {
      setError(errorText(cause));
    } finally {
      setUpdatingKey("");
    }
  };

  const searchMarket = async (event?: FormEvent) => {
    event?.preventDefault();
    if (!client.searchSkills || !marketQuery.trim()) return;
    setMarketSearching(true);
    setError("");
    try {
      const items = await client.searchSkills(marketQuery.trim(), 20);
      setMarketResults(items);
      setMarketSearched(true);
    } catch (cause) {
      setError(errorText(cause));
    } finally {
      setMarketSearching(false);
    }
  };

  const installFromPackage = async (pkg: string) => {
    if (!client.installSkill || !pkg.trim()) return;
    const target = pkg.trim();
    setInstallingPkg(target);
    setError("");
    try {
      if (installScope === "project" && trust?.requiresTrust && !trust.trusted && client.trustProject) {
        await client.trustProject(cwd, environmentId);
      }
      await client.installSkill(target, installScope, cwd);
      if (directPkg.trim() === target) setDirectPkg("");
      await revalidateAll(() => true);
    } catch (cause) {
      setError(errorText(cause));
    } finally {
      setInstallingPkg("");
    }
  };

  const openEditTemplate = async (tpl: PromptTemplateInfo) => {
    if (!client.readPromptResource) return;
    setError("");
    try {
      const raw = await client.readPromptResource(cwd, tpl.filePath, environmentId);
      const parsed = parseFrontmatterMarkdown(raw);
      setTemplateEditor({
        isEdit: true,
        scope: tpl.scope === "project" ? "project" : "global",
        name: tpl.name,
        description: parsed.meta.description || tpl.description || "",
        argumentHint: parsed.meta["argument-hint"] || tpl.argumentHint || "",
        content: parsed.body,
      });
    } catch (cause) {
      setError(errorText(cause));
    }
  };

  const submitTemplateEditor = (event: FormEvent) => {
    event.preventDefault();
    if (!templateEditor || !client.savePromptTemplate) return;
    setError("");
    const payload = {
      scope: templateEditor.scope,
      cwd,
      environmentId,
      name: templateEditor.name.trim(),
      description: templateEditor.description.trim() || undefined,
      argumentHint: templateEditor.argumentHint.trim() || undefined,
      content: templateEditor.content,
    };
    void mutations.enqueue(
      async () => {
        await client.savePromptTemplate!(payload);
        setTemplateEditor(null);
      },
      { scope: "save-template" },
    );
  };

  const skills = skillsView?.skills ?? [];
  const filteredSkills = useMemo(() => {
    const q = skillSearch.trim().toLocaleLowerCase();
    if (!q) return skills;
    return skills.filter((s) => `${s.name} ${s.description} ${s.install?.package ?? ""}`.toLocaleLowerCase().includes(q));
  }, [skills, skillSearch]);

  const projectSkills = useMemo(
    () => filteredSkills.filter((s) => s.sourceInfo.scope === "project"),
    [filteredSkills],
  );
  const globalSkills = useMemo(
    () => filteredSkills.filter((s) => s.sourceInfo.scope !== "project"),
    [filteredSkills],
  );
  const installedPackages = useMemo(() => {
    const set = new Set<string>();
    for (const s of skills) {
      if (s.install?.package && s.install.scope === installScope) {
        set.add(s.install.package);
      }
    }
    return set;
  }, [skills, installScope]);

  const hasUpdatableSkills = useMemo(
    () => skills.some((s) => s.install?.canCheckForUpdates),
    [skills],
  );

  const canUseProjectScope = Boolean(cwd) && (!trust?.requiresTrust || trust.trusted);
  const trusting = mutations.isPending("trust");
  const savingSkill = mutations.isPending("save-skill");
  const savingTemplate = mutations.isPending("save-template");

  return (
    <>
      <h1>技能与指令</h1>
      <section className="pi-settings-content-section pi-settings-fields pi-skills-settings">
        {cwd && trust?.requiresTrust && (
          <div className={`pi-trust-callout ${trust.trusted ? "is-trusted" : ""}`}>
            <div className="pi-trust-callout-info">
              {trust.trusted ? <ShieldCheck size={17} /> : <ShieldAlert size={17} />}
              <div>
                <strong>
                  {trust.trusted
                    ? "已信任当前项目的本地配置与技能 (.pi-go)"
                    : "当前工作区包含未授权的项目级配置与技能 (.pi-go)"}
                </strong>
                <code>{cwd}</code>
              </div>
            </div>
            {trust.trusted ? (
              client.untrustProject && (
                <button
                  type="button"
                  disabled={trusting}
                  onClick={() =>
                    void mutations.enqueue(
                      async () => {
                        await client.untrustProject!(cwd, environmentId);
                      },
                      { scope: "trust" },
                    )
                  }
                >
                  {trusting ? "处理中…" : "取消信任"}
                </button>
              )
            ) : (
              client.trustProject && (
                <button
                  type="button"
                  className="is-primary"
                  disabled={trusting}
                  onClick={() =>
                    void mutations.enqueue(
                      async () => {
                        await client.trustProject!(cwd, environmentId);
                      },
                      { scope: "trust" },
                    )
                  }
                >
                  {trusting ? "加载中…" : "信任并加载"}
                </button>
              )
            )}
          </div>
        )}

        <div className="pi-skills-topbar">
          <div className="pi-segmented-pills" role="tablist" aria-label="技能与指令分类">
            <button
              type="button"
              role="tab"
              aria-selected={tab === "loaded"}
              className={tab === "loaded" ? "is-active" : ""}
              onClick={() => setTab("loaded")}
            >
              已加载技能{skills.length > 0 ? ` (${skills.length})` : ""}
            </button>
            {client.searchSkills && (
              <button
                type="button"
                role="tab"
                aria-selected={tab === "market"}
                className={tab === "market" ? "is-active" : ""}
                onClick={() => setTab("market")}
              >
                技能市场
              </button>
            )}
            {client.promptResources && (
              <button
                type="button"
                role="tab"
                aria-selected={tab === "prompts"}
                className={tab === "prompts" ? "is-active" : ""}
                onClick={() => setTab("prompts")}
              >
                指令与模板
              </button>
            )}
          </div>
        </div>

        {error && <p className="pi-settings-error" role="alert">{error}</p>}

        {viewer && (
          <div className="pi-inline-subpanel pi-resource-viewer">
            <div className="pi-inline-subpanel-header">
              <div>
                <strong>{viewer.title}</strong>
                <code className="pi-resource-path">{viewer.path}</code>
              </div>
              <button
                type="button"
                className="pi-icon-button"
                aria-label="关闭预览"
                onClick={() => setViewer(null)}
              >
                <X size={15} />
              </button>
            </div>
            <pre className="pi-resource-code-view">{viewer.content}</pre>
          </div>
        )}

        {!hydrated ? (
          <LoaderCircle className="pi-loading-spinner" size={18} aria-label="加载资源" />
        ) : tab === "loaded" ? (
          <>
            <DiagnosticsBanner diagnostics={skillsView?.diagnostics ?? []} />

            <div className="pi-settings-toolbar">
              <div className="pi-settings-search">
                <Search size={15} />
                <input
                  aria-label="搜索已加载技能"
                  placeholder="搜索已加载技能"
                  value={skillSearch}
                  onChange={(e) => setSkillSearch(e.target.value)}
                />
              </div>
              <div className="pi-settings-actions">
                {client.checkSkillUpdates && hasUpdatableSkills && (
                  <button
                    type="button"
                    disabled={checkingUpdates}
                    onClick={() => void checkUpdates()}
                  >
                    <RefreshCw size={13} />
                    {checkingUpdates ? "检查中…" : "检查更新"}
                  </button>
                )}
                {client.saveCustomSkill && (
                  <button
                    type="button"
                    className="is-primary"
                    onClick={() =>
                      setSkillEditor({
                        scope: canUseProjectScope ? "project" : "global",
                        name: "",
                        description: "",
                        allowModelInvocation: true,
                        body: "",
                      })
                    }
                  >
                    <Plus size={14} /> 新建技能
                  </button>
                )}
              </div>
            </div>

            {skillEditor && (
              <form className="pi-inline-subpanel pi-resource-editor" onSubmit={submitSkillEditor}>
                <div className="pi-inline-subpanel-header">
                  <strong>{skillEditor.isEdit ? `编辑技能 · ${skillEditor.name}` : "新建自定义技能"}</strong>
                  <button
                    type="button"
                    className="pi-icon-button"
                    aria-label="关闭技能编辑器"
                    onClick={() => setSkillEditor(null)}
                  >
                    <X size={14} />
                  </button>
                </div>
                <div className="pi-settings-field-grid">
                  <label>
                    <span>存放位置</span>
                    <select
                      value={skillEditor.scope}
                      disabled={Boolean(skillEditor.isEdit) || savingSkill}
                      onChange={(e) =>
                        setSkillEditor((cur) =>
                          cur ? { ...cur, scope: e.target.value as "global" | "project" } : cur,
                        )
                      }
                    >
                      <option value="global">全局 (~/.pi-go/agent/skills)</option>
                      {cwd && (
                        <option value="project" disabled={!canUseProjectScope}>
                          当前项目 (.pi-go/skills){!canUseProjectScope ? " — 需先信任项目" : ""}
                        </option>
                      )}
                    </select>
                  </label>
                  <label>
                    <span>技能名称 (小写字母/数字/连字符)</span>
                    <input
                      required
                      pattern="[a-z0-9]+(-[a-z0-9]+)*"
                      placeholder="code-review"
                      value={skillEditor.name}
                      disabled={Boolean(skillEditor.isEdit) || savingSkill}
                      onChange={(e) =>
                        setSkillEditor((cur) => (cur ? { ...cur, name: e.target.value } : cur))
                      }
                    />
                  </label>
                  <label className="pi-settings-field-wide">
                    <span>触发时机与用途描述</span>
                    <input
                      required
                      placeholder="描述该技能解决什么问题、何时应被调用"
                      value={skillEditor.description}
                      disabled={savingSkill}
                      onChange={(e) =>
                        setSkillEditor((cur) => (cur ? { ...cur, description: e.target.value } : cur))
                      }
                    />
                  </label>
                  <label className="pi-settings-check pi-settings-field-wide">
                    <Switch
                      label="允许模型自动调用"
                      checked={skillEditor.allowModelInvocation}
                      onChange={(next) =>
                        setSkillEditor((cur) => (cur ? { ...cur, allowModelInvocation: next } : cur))
                      }
                    />
                    <span>允许模型按需自动加载（关闭后仅支持 `/skill:名称` 手动调用）</span>
                  </label>
                  <label className="pi-settings-field-wide">
                    <span>技能指令正文 (Markdown)</span>
                    <textarea
                      rows={8}
                      placeholder="# 执行步骤与约束..."
                      value={skillEditor.body}
                      disabled={savingSkill}
                      onChange={(e) =>
                        setSkillEditor((cur) => (cur ? { ...cur, body: e.target.value } : cur))
                      }
                    />
                  </label>
                </div>
                <div className="pi-settings-actions pi-settings-save-actions">
                  <button type="button" disabled={savingSkill} onClick={() => setSkillEditor(null)}>
                    取消
                  </button>
                  <button type="submit" className="is-primary" disabled={savingSkill}>
                    {savingSkill ? "正在保存…" : "保存技能"}
                  </button>
                </div>
              </form>
            )}

            {[
              { key: "project", title: "当前项目技能", items: projectSkills },
              { key: "global", title: "全局技能", items: globalSkills },
            ].map((section) => {
              if (section.items.length === 0) return null;
              return (
                <div className="pi-settings-group" key={section.key}>
                  <div className="pi-settings-section-title">
                    <h2>{section.title}</h2>
                  </div>
                  <div className="pi-settings-card">
                    {section.items.map((skill) => {
                      const installKey = skill.install
                        ? `${skill.install.scope}:${skill.install.package}`
                        : "";
                      const updateInfo = installKey ? updates[installKey] : undefined;
                      const isEditableCustom = Boolean(skill.editable && client.saveCustomSkill);
                      const canRemove = Boolean(skill.removable && client.uninstallSkill);
                      const removingThisSkill = mutations.isPending(`rm-skill:${skill.filePath}`);

                      return (
                        <div className="pi-resource-item-block" key={skill.filePath}>
                          <div className="pi-resource-row">
                            <div className="pi-settings-row-info">
                              <div className="pi-resource-title-line">
                                <strong>{skill.name}</strong>
                                <span className="pi-badge-tag">
                                  {skill.install ? skill.install.package : skill.sourceInfo.source}
                                </span>
                                {skill.disableModelInvocation && (
                                  <span className="pi-badge-tag">仅手动调用</span>
                                )}
                                {updateInfo?.state === "update-available" && (
                                  <span className="pi-badge-tag is-accent">有可用更新</span>
                                )}
                              </div>
                              <small>{skill.description}</small>
                            </div>
                            <div className="pi-settings-row-controls">
                              {updateInfo?.state === "update-available" && skill.install && (
                                <button
                                  type="button"
                                  className="pi-mini-action-btn is-primary"
                                  disabled={updatingKey === installKey}
                                  onClick={() =>
                                    void runSkillUpdate(skill.install!.package, skill.install!.scope)
                                  }
                                >
                                  {updatingKey === installKey ? "更新中…" : "更新"}
                                </button>
                              )}
                              {isEditableCustom ? (
                                <button
                                  type="button"
                                  className="pi-mini-action-btn"
                                  onClick={() => void openEditSkill(skill)}
                                >
                                  <Pencil size={12} /> 编辑
                                </button>
                              ) : (
                                client.readPromptResource && (
                                  <button
                                    type="button"
                                    className="pi-mini-action-btn"
                                    onClick={() => void openViewer(`技能 · ${skill.name}`, skill.filePath)}
                                  >
                                    <Eye size={12} /> 查看
                                  </button>
                                )
                              )}
                              {canRemove && (
                                <button
                                  type="button"
                                  className="pi-icon-button"
                                  aria-label={`移除技能 ${skill.name}`}
                                  disabled={removingThisSkill}
                                  onClick={() => setRemovingSkillPath(skill.filePath)}
                                >
                                  <Trash2 size={14} />
                                </button>
                              )}
                              {client.setSkillModelInvocation && (
                                <Switch
                                  label={`允许模型自动调用 ${skill.name}`}
                                  checked={!skill.disableModelInvocation}
                                  onChange={(next) => toggleSkillInvocation(skill, next)}
                                />
                              )}
                            </div>
                          </div>
                          {removingSkillPath === skill.filePath && (
                            <InlineConfirmation
                              className="pi-settings-remove-confirm"
                              message={`移除技能 ${skill.name}？`}
                              working={removingThisSkill}
                              onCancel={() => setRemovingSkillPath("")}
                              onConfirm={() =>
                                void mutations.enqueue(
                                  async () => {
                                    await client.uninstallSkill!(cwd, skill.filePath, environmentId);
                                    setRemovingSkillPath("");
                                  },
                                  { scope: `rm-skill:${skill.filePath}` },
                                )
                              }
                            />
                          )}
                        </div>
                      );
                    })}
                  </div>
                </div>
              );
            })}

            {filteredSkills.length === 0 && !skillEditor && (
              <div className="pi-settings-card pi-empty-resource-card">
                <p>{skillSearch.trim() ? "没有匹配的技能" : "当前未加载任何技能"}</p>
                {!skillSearch.trim() && (
                  <div className="pi-settings-actions">
                    {client.searchSkills && (
                      <button type="button" onClick={() => setTab("market")}>
                        浏览技能市场
                      </button>
                    )}
                    {client.saveCustomSkill && (
                      <button
                        type="button"
                        className="is-primary"
                        onClick={() =>
                          setSkillEditor({
                            scope: canUseProjectScope ? "project" : "global",
                            name: "",
                            description: "",
                            allowModelInvocation: true,
                            body: "",
                          })
                        }
                      >
                        <Plus size={13} /> 新建自定义技能
                      </button>
                    )}
                  </div>
                )}
              </div>
            )}

            {client.saveRuntimeSettings && settingsSnap && (
              <ExtraPathsDetails
                title="附加技能路径"
                paths={settingsSnap.global.skills ?? []}
                placeholder="输入本地技能目录或 SKILL.md 路径"
                disabled={false}
                onSave={async (nextPaths) => {
                  setSettingsSnap((cur) =>
                    cur ? { ...cur, global: { ...cur.global, skills: nextPaths } } : cur,
                  );
                  await mutations.enqueue(async () => {
                    await client.saveRuntimeSettings!(
                      "global",
                      { ...settingsSnap.global, skills: nextPaths },
                      cwd,
                      environmentId,
                    );
                  });
                }}
              />
            )}
          </>
        ) : tab === "market" ? (
          <>
            <div className="pi-settings-card pi-settings-padded-card pi-market-install-card">
              <div className="pi-market-scope-row">
                <span>安装目标位置</span>
                <div className="pi-segmented-pills" role="group" aria-label="安装位置">
                  <button
                    type="button"
                    className={installScope === "global" ? "is-active" : ""}
                    onClick={() => setInstallScope("global")}
                  >
                    全局
                  </button>
                  {cwd && (
                    <button
                      type="button"
                      className={installScope === "project" ? "is-active" : ""}
                      onClick={() => setInstallScope("project")}
                    >
                      当前项目
                    </button>
                  )}
                </div>
              </div>
              {client.installSkill && (
                <form
                  className="pi-settings-inline-form"
                  onSubmit={(e) => {
                    e.preventDefault();
                    void installFromPackage(directPkg);
                  }}
                >
                  <input
                    type="text"
                    placeholder="按包标识直接安装，例如 vercel-labs/agent-skills@web-design-guidelines"
                    value={directPkg}
                    disabled={Boolean(installingPkg)}
                    onChange={(e) => setDirectPkg(e.target.value)}
                  />
                  <button
                    type="submit"
                    className="is-primary"
                    disabled={!directPkg.trim() || Boolean(installingPkg)}
                  >
                    <Download size={13} />
                    {installingPkg && installingPkg === directPkg.trim() ? "安装中…" : "安装"}
                  </button>
                </form>
              )}
            </div>

            <form className="pi-settings-toolbar pi-market-search-bar" onSubmit={(e) => void searchMarket(e)}>
              <div className="pi-settings-search">
                <Search size={15} />
                <input
                  aria-label="搜索技能市场"
                  placeholder="搜索 skills.sh 社区技能（如 go、react、security、playwright）"
                  value={marketQuery}
                  onChange={(e) => setMarketQuery(e.target.value)}
                />
              </div>
              <div className="pi-settings-actions">
                <button
                  type="submit"
                  className="is-primary"
                  disabled={marketSearching || !marketQuery.trim()}
                >
                  {marketSearching ? "搜索中…" : "搜索"}
                </button>
              </div>
            </form>

            {marketResults.length > 0 ? (
              <div className="pi-settings-card">
                {marketResults.map((item) => {
                  const installed = installedPackages.has(item.package);
                  const working = installingPkg === item.package;
                  return (
                    <div className="pi-resource-row" key={item.package}>
                      <div className="pi-settings-row-info">
                        <div className="pi-resource-title-line">
                          <Package size={14} />
                          <strong>{item.package}</strong>
                          {item.installs && <span className="pi-badge-tag">{item.installs} 安装</span>}
                        </div>
                      </div>
                      <div className="pi-settings-row-controls">
                        {item.url && (
                          <a
                            href={item.url}
                            target="_blank"
                            rel="noopener noreferrer"
                            className="pi-mini-action-btn"
                          >
                            <ExternalLink size={12} /> 详情
                          </a>
                        )}
                        <button
                          type="button"
                          className={`pi-mini-action-btn ${installed ? "" : "is-primary"}`}
                          disabled={installed || Boolean(installingPkg)}
                          onClick={() => void installFromPackage(item.package)}
                        >
                          {installed ? "已安装" : working ? "安装中…" : "安装"}
                        </button>
                      </div>
                    </div>
                  );
                })}
              </div>
            ) : marketSearched && !marketSearching ? (
              <p className="pi-settings-empty">未找到匹配的社区技能</p>
            ) : null}
          </>
        ) : (
          <>
            <DiagnosticsBanner diagnostics={promptsView?.diagnostics ?? []} />

            <div className="pi-settings-group">
              <div className="pi-settings-section-title">
                <h2>系统提示词与项目规则</h2>
              </div>
              <div className="pi-settings-card">
                {(promptsView?.systemFiles ?? [])
                  .filter((item) => item.exists)
                  .map((sys) => (
                    <div className="pi-resource-row" key={sys.filePath}>
                      <div className="pi-settings-row-info">
                        <div className="pi-resource-title-line">
                          <FileCode2 size={14} />
                          <strong>{fileBaseName(sys.filePath)}</strong>
                          <span className="pi-badge-tag">{scopeLabel(sys.scope)}</span>
                          <span className="pi-badge-tag">
                            {sys.kind === "system" ? "替换系统提示词" : "追加系统提示词"}
                          </span>
                          <span className="pi-badge-tag">{formatBytes(sys.bytes)}</span>
                        </div>
                        <small>{sys.filePath}</small>
                      </div>
                      {client.readPromptResource && (
                        <div className="pi-settings-row-controls">
                          <button
                            type="button"
                            className="pi-mini-action-btn"
                            onClick={() => void openViewer(fileBaseName(sys.filePath), sys.filePath)}
                          >
                            <Eye size={12} /> 查看
                          </button>
                        </div>
                      )}
                    </div>
                  ))}
                {(promptsView?.instructions ?? []).map((ins) => (
                  <div className="pi-resource-row" key={ins.filePath}>
                    <div className="pi-settings-row-info">
                      <div className="pi-resource-title-line">
                        <FileCode2 size={14} />
                        <strong>{fileBaseName(ins.filePath)}</strong>
                        <span className="pi-badge-tag">{scopeLabel(ins.scope)}</span>
                        <span className="pi-badge-tag">{formatBytes(ins.bytes)}</span>
                      </div>
                      <small>{ins.filePath}</small>
                    </div>
                    {client.readPromptResource && (
                      <div className="pi-settings-row-controls">
                        <button
                          type="button"
                          className="pi-mini-action-btn"
                          onClick={() => void openViewer(fileBaseName(ins.filePath), ins.filePath)}
                        >
                          <Eye size={12} /> 查看
                        </button>
                      </div>
                    )}
                  </div>
                ))}
                {(promptsView?.systemFiles ?? []).filter((f) => f.exists).length === 0 &&
                  (promptsView?.instructions ?? []).length === 0 && (
                    <div className="pi-empty-inline-row">
                      未发现自定义指令文件（支持 AGENTS.md、CLAUDE.md、SYSTEM.md 与 APPEND_SYSTEM.md）
                    </div>
                  )}
              </div>
            </div>

            <div className="pi-settings-group">
              <div className="pi-settings-section-title">
                <h2>斜杠提示词模板</h2>
                {client.savePromptTemplate && (
                  <div className="pi-settings-actions">
                    <button
                      type="button"
                      className="is-primary"
                      onClick={() =>
                        setTemplateEditor({
                          scope: canUseProjectScope ? "project" : "global",
                          name: "",
                          description: "",
                          argumentHint: "",
                          content: "",
                        })
                      }
                    >
                      <Plus size={13} /> 新建模板
                    </button>
                  </div>
                )}
              </div>

              {templateEditor && (
                <form className="pi-inline-subpanel pi-resource-editor" onSubmit={submitTemplateEditor}>
                  <div className="pi-inline-subpanel-header">
                    <strong>
                      {templateEditor.isEdit ? `编辑模板 · /${templateEditor.name}` : "新建提示词模板"}
                    </strong>
                    <button
                      type="button"
                      className="pi-icon-button"
                      aria-label="关闭模板编辑器"
                      onClick={() => setTemplateEditor(null)}
                    >
                      <X size={14} />
                    </button>
                  </div>
                  <div className="pi-settings-field-grid">
                    <label>
                      <span>存放位置</span>
                      <select
                        value={templateEditor.scope}
                        disabled={Boolean(templateEditor.isEdit) || savingTemplate}
                        onChange={(e) =>
                          setTemplateEditor((cur) =>
                            cur ? { ...cur, scope: e.target.value as "global" | "project" } : cur,
                          )
                        }
                      >
                        <option value="global">全局 (~/.pi-go/agent/prompts)</option>
                        {cwd && (
                          <option value="project" disabled={!canUseProjectScope}>
                            当前项目 (.pi-go/prompts){!canUseProjectScope ? " — 需先信任项目" : ""}
                          </option>
                        )}
                      </select>
                    </label>
                    <label>
                      <span>命令名</span>
                      <input
                        required
                        placeholder="review-pr"
                        value={templateEditor.name}
                        disabled={Boolean(templateEditor.isEdit) || savingTemplate}
                        onChange={(e) =>
                          setTemplateEditor((cur) => (cur ? { ...cur, name: e.target.value } : cur))
                        }
                      />
                    </label>
                    <label>
                      <span>用途简述（可选）</span>
                      <input
                        placeholder="在斜杠菜单中显示的说明"
                        value={templateEditor.description}
                        disabled={savingTemplate}
                        onChange={(e) =>
                          setTemplateEditor((cur) => (cur ? { ...cur, description: e.target.value } : cur))
                        }
                      />
                    </label>
                    <label>
                      <span>参数提示（可选）</span>
                      <input
                        placeholder="<文件路径或说明>"
                        value={templateEditor.argumentHint}
                        disabled={savingTemplate}
                        onChange={(e) =>
                          setTemplateEditor((cur) => (cur ? { ...cur, argumentHint: e.target.value } : cur))
                        }
                      />
                    </label>
                    <label className="pi-settings-field-wide">
                      <span>模板内容（支持 $ARGUMENTS、$1 等占位符）</span>
                      <textarea
                        required
                        rows={7}
                        placeholder="请审查以下改动并指出潜在风险：\n$ARGUMENTS"
                        value={templateEditor.content}
                        disabled={savingTemplate}
                        onChange={(e) =>
                          setTemplateEditor((cur) => (cur ? { ...cur, content: e.target.value } : cur))
                        }
                      />
                    </label>
                  </div>
                  <div className="pi-settings-actions pi-settings-save-actions">
                    <button type="button" disabled={savingTemplate} onClick={() => setTemplateEditor(null)}>
                      取消
                    </button>
                    <button type="submit" className="is-primary" disabled={savingTemplate}>
                      {savingTemplate ? "正在保存…" : "保存模板"}
                    </button>
                  </div>
                </form>
              )}

              <div className="pi-settings-card">
                {(promptsView?.templates ?? []).map((tpl) => {
                  const removingThisTpl = mutations.isPending(`rm-tpl:${tpl.filePath}`);
                  return (
                    <div className="pi-resource-item-block" key={tpl.filePath}>
                      <div className="pi-resource-row">
                        <div className="pi-settings-row-info">
                          <div className="pi-resource-title-line">
                            <code>/{tpl.name}</code>
                            {tpl.argumentHint && <span className="pi-template-arg">{tpl.argumentHint}</span>}
                            <span className="pi-badge-tag">{scopeLabel(tpl.scope)}</span>
                          </div>
                          <small>{tpl.description || tpl.filePath}</small>
                        </div>
                        <div className="pi-settings-row-controls">
                          {tpl.editable && client.savePromptTemplate ? (
                            <button
                              type="button"
                              className="pi-mini-action-btn"
                              onClick={() => void openEditTemplate(tpl)}
                            >
                              <Pencil size={12} /> 编辑
                            </button>
                          ) : (
                            client.readPromptResource && (
                              <button
                                type="button"
                                className="pi-mini-action-btn"
                                onClick={() => void openViewer(`/${tpl.name}`, tpl.filePath)}
                              >
                                <Eye size={12} /> 查看
                              </button>
                            )
                          )}
                          {tpl.editable && client.deletePromptTemplate && (
                            <button
                              type="button"
                              className="pi-icon-button"
                              aria-label={`移除模板 ${tpl.name}`}
                              disabled={removingThisTpl}
                              onClick={() => setRemovingTemplatePath(tpl.filePath)}
                            >
                              <Trash2 size={14} />
                            </button>
                          )}
                        </div>
                      </div>
                      {removingTemplatePath === tpl.filePath && (
                        <InlineConfirmation
                          className="pi-settings-remove-confirm"
                          message={`移除提示词模板 /${tpl.name}？`}
                          working={removingThisTpl}
                          onCancel={() => setRemovingTemplatePath("")}
                          onConfirm={() =>
                            void mutations.enqueue(
                              async () => {
                                await client.deletePromptTemplate!(cwd, tpl.filePath, environmentId);
                                setRemovingTemplatePath("");
                              },
                              { scope: `rm-tpl:${tpl.filePath}` },
                            )
                          }
                        />
                      )}
                    </div>
                  );
                })}
                {(promptsView?.templates ?? []).length === 0 && (
                  <div className="pi-empty-inline-row">暂无自定义斜杠提示词模板</div>
                )}
              </div>

              {client.saveRuntimeSettings && settingsSnap && (
                <ExtraPathsDetails
                  title="附加模板路径"
                  paths={settingsSnap.global.prompts ?? []}
                  placeholder="输入本地模板目录或 .md 文件路径"
                  disabled={false}
                  onSave={async (nextPaths) => {
                    setSettingsSnap((cur) =>
                      cur ? { ...cur, global: { ...cur.global, prompts: nextPaths } } : cur,
                    );
                    await mutations.enqueue(async () => {
                      await client.saveRuntimeSettings!(
                        "global",
                        { ...settingsSnap.global, prompts: nextPaths },
                        cwd,
                        environmentId,
                      );
                    });
                  }}
                />
              )}
            </div>
          </>
        )}
      </section>
    </>
  );
}

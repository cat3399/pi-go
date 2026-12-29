import { FormEvent, useEffect, useMemo, useState } from "react";
import { Check, Copy, Info, KeyRound, Pencil, Plus, RotateCw, Server, Terminal, Trash2 } from "lucide-react";
import type {
  ApplicationClient,
  EnvironmentConfig,
  EnvironmentDriverKind,
  EnvironmentInfo,
  WorkerPairingResult,
} from "../contracts";
import {
  LOCAL_ENVIRONMENT_ID,
  environmentStatusLabel,
  formatWorkerPairingCommand,
  sortEnvironments,
} from "../environments";
import { writeClipboardText } from "../clipboard";
import { InlineConfirmation } from "../primitives/InlineConfirmation";

interface EnvironmentsSettingsProps {
  client: ApplicationClient;
  environments: EnvironmentInfo[];
  hubEndpoint?: string;
  onRefresh?(): Promise<EnvironmentInfo[]>;
}

type EditableDriver = Exclude<EnvironmentDriverKind, "local">;

interface EnvironmentFormDraft {
  editingId: string | null;
  driver: EditableDriver;
  id: string;
  name: string;
  description: string;
  defaultCwd: string;
  shellPath: string;
  commandPrefix: string;
  envText: string;
  sshHost: string;
  sshPort: string;
  sshUser: string;
  sshIdentityFile: string;
  sshPassword: string;
  sshHasPassword: boolean;
  sshKnownHosts: string;
  sshUseSshConfig: boolean;
  sshInsecureIgnoreHostKey: boolean;
  dockerContainer: string;
  dockerHost: string;
  dockerUser: string;
  dockerBinary: string;
  workerAllowedRoots: string;
}

const DRIVER_LABELS: Record<EnvironmentDriverKind, string> = {
  local: "Local",
  ssh: "SSH",
  docker: "Docker",
  worker: "Worker",
};

function emptyDraft(driver: EditableDriver = "ssh"): EnvironmentFormDraft {
  return {
    editingId: null,
    driver,
    id: "",
    name: "",
    description: "",
    defaultCwd: "",
    shellPath: "",
    commandPrefix: "",
    envText: "",
    sshHost: "",
    sshPort: "",
    sshUser: "",
    sshIdentityFile: "",
    sshPassword: "",
    sshHasPassword: false,
    sshKnownHosts: "",
    sshUseSshConfig: true,
    sshInsecureIgnoreHostKey: false,
    dockerContainer: "",
    dockerHost: "",
    dockerUser: "",
    dockerBinary: "",
    workerAllowedRoots: "",
  };
}

function draftFromInfo(info: EnvironmentInfo): EnvironmentFormDraft {
  const cfg = info.config;
  const driver: EditableDriver = info.driver === "docker" || info.driver === "worker" ? info.driver : "ssh";
  const envEntries = Object.entries(cfg.env ?? {}).map(([k, v]) => `${k}=${v}`).join("\n");
  return {
    editingId: info.id,
    driver,
    id: info.id,
    name: cfg.name ?? info.name ?? "",
    description: cfg.description ?? info.description ?? "",
    defaultCwd: cfg.defaultCwd ?? info.defaultCwd ?? "",
    shellPath: cfg.shellPath ?? "",
    commandPrefix: cfg.commandPrefix ?? "",
    envText: envEntries,
    sshHost: cfg.ssh?.host ?? "",
    sshPort: cfg.ssh?.port ? String(cfg.ssh.port) : "",
    sshUser: cfg.ssh?.user ?? "",
    sshIdentityFile: cfg.ssh?.identityFile ?? "",
    sshPassword: "",
    sshHasPassword: Boolean(cfg.ssh?.hasPassword),
    sshKnownHosts: cfg.ssh?.knownHosts ?? "",
    sshUseSshConfig: cfg.ssh?.useSshConfig ?? true,
    sshInsecureIgnoreHostKey: Boolean(cfg.ssh?.insecureIgnoreHostKey),
    dockerContainer: cfg.docker?.container ?? "",
    dockerHost: cfg.docker?.host ?? "",
    dockerUser: cfg.docker?.user ?? "",
    dockerBinary: cfg.docker?.binary ?? "",
    workerAllowedRoots: (cfg.worker?.allowedRoots ?? []).join("\n"),
  };
}

function parseEnvLines(text: string): Record<string, string> | undefined {
  const lines = text.split(/\r?\n/).map((line) => line.trim()).filter(Boolean);
  if (lines.length === 0) return undefined;
  const result: Record<string, string> = {};
  for (const line of lines) {
    const separator = line.indexOf("=");
    if (separator <= 0) {
      throw new Error(`环境变量格式无效（应为 KEY=VALUE）：${line}`);
    }
    const key = line.slice(0, separator).trim();
    const value = line.slice(separator + 1);
    if (!key) throw new Error(`环境变量名不能为空：${line}`);
    result[key] = value;
  }
  return result;
}

function buildConfigFromDraft(draft: EnvironmentFormDraft): EnvironmentConfig {
  const id = draft.id.trim();
  if (!id) throw new Error("请填写环境 ID");
  if (id === LOCAL_ENVIRONMENT_ID) throw new Error("环境 ID 不能使用保留名称 local");
  if (!/^[a-zA-Z0-9._-]{1,64}$/.test(id) || id === "." || id === "..") {
    throw new Error("环境 ID 仅支持 1-64 位字母、数字、点、下划线和连字符");
  }

  const envMap = parseEnvLines(draft.envText);
  const config: EnvironmentConfig = {
    id,
    driver: draft.driver,
    ...(draft.name.trim() ? { name: draft.name.trim() } : {}),
    ...(draft.description.trim() ? { description: draft.description.trim() } : {}),
    ...(draft.defaultCwd.trim() ? { defaultCwd: draft.defaultCwd.trim() } : {}),
    ...(draft.shellPath.trim() ? { shellPath: draft.shellPath.trim() } : {}),
    ...(draft.commandPrefix.trim() ? { commandPrefix: draft.commandPrefix.trim() } : {}),
    ...(envMap ? { env: envMap } : {}),
  };

  if (draft.driver === "ssh") {
    const host = draft.sshHost.trim();
    if (!host) throw new Error("请填写 SSH 主机地址");
    let port: number | undefined;
    if (draft.sshPort.trim()) {
      const parsed = Number.parseInt(draft.sshPort.trim(), 10);
      if (!Number.isInteger(parsed) || parsed < 1 || parsed > 65535) {
        throw new Error("SSH 端口必须为 1-65535 的整数");
      }
      port = parsed;
    }
    config.ssh = {
      host,
      ...(port !== undefined ? { port } : {}),
      ...(draft.sshUser.trim() ? { user: draft.sshUser.trim() } : {}),
      ...(draft.sshIdentityFile.trim() ? { identityFile: draft.sshIdentityFile.trim() } : {}),
      ...(draft.sshPassword ? { password: draft.sshPassword } : {}),
      ...(draft.sshKnownHosts.trim() ? { knownHosts: draft.sshKnownHosts.trim() } : {}),
      useSshConfig: draft.sshUseSshConfig,
      ...(draft.sshInsecureIgnoreHostKey ? { insecureIgnoreHostKey: true } : {}),
    };
  } else if (draft.driver === "docker") {
    const container = draft.dockerContainer.trim();
    if (!container) throw new Error("请填写 Docker 容器名称或 ID");
    config.docker = {
      container,
      ...(draft.dockerHost.trim() ? { host: draft.dockerHost.trim() } : {}),
      ...(draft.dockerUser.trim() ? { user: draft.dockerUser.trim() } : {}),
      ...(draft.dockerBinary.trim() ? { binary: draft.dockerBinary.trim() } : {}),
    };
  } else {
    const allowedRoots = draft.workerAllowedRoots
      .split(/\r?\n/)
      .map((line) => line.trim())
      .filter(Boolean);
    config.worker = allowedRoots.length > 0 ? { allowedRoots } : {};
  }

  return config;
}

function defaultHubOrigin(client: ApplicationClient, hubEndpoint?: string): string {
  if (client.kind === "local") return "";
  const candidates = [hubEndpoint, client.kind === "remote" ? client.endpoint : ""];
  for (const candidate of candidates) {
    if (candidate && /^https?:\/\//i.test(candidate.trim())) {
      return candidate.trim().replace(/\/+$/, "");
    }
  }
  if (typeof window !== "undefined" && /^https?:\/\//i.test(window.location.origin)) {
    const origin = window.location.origin;
    if (!/\.localhost\b/i.test(origin) || !origin.startsWith("http://wails.")) {
      return origin.replace(/\/+$/, "");
    }
  }
  return "";
}

function environmentSummary(item: EnvironmentInfo): string[] {
  const parts: string[] = [];
  if (item.os || item.arch) {
    parts.push([item.os, item.arch].filter(Boolean).join("/"));
  }
  if (item.driver === "ssh" && item.config.ssh?.host) {
    const user = item.config.ssh.user ? `${item.config.ssh.user}@` : "";
    const port = item.config.ssh.port && item.config.ssh.port !== 22 ? `:${item.config.ssh.port}` : "";
    parts.push(`${user}${item.config.ssh.host}${port}`);
  } else if (item.driver === "docker" && item.config.docker?.container) {
    const user = item.config.docker.user ? `${item.config.docker.user}@` : "";
    parts.push(`${user}${item.config.docker.container}`);
  } else if (item.driver === "worker") {
    const roots = item.config.worker?.allowedRoots;
    if (roots && roots.length > 0) parts.push(`根目录：${roots.join(", ")}`);
    else parts.push("反向 WebSocket 连接");
  }
  const cwd = item.defaultCwd || item.config.defaultCwd;
  if (cwd) parts.push(`默认目录：${cwd}`);
  return parts;
}

export function EnvironmentsSettings({
  client,
  environments: liveEnvironments,
  hubEndpoint,
  onRefresh,
}: EnvironmentsSettingsProps) {
  const isLocalStandalone = client.kind === "local";
  const [localList, setLocalList] = useState<EnvironmentInfo[]>(liveEnvironments);
  const [loading, setLoading] = useState(liveEnvironments.length === 0);
  const [error, setError] = useState("");
  const [testingId, setTestingId] = useState("");
  const [removingId, setRemovingId] = useState("");
  const [rotatingWorkerId, setRotatingWorkerId] = useState("");
  const [deleting, setDeleting] = useState(false);

  const [formOpen, setFormOpen] = useState(false);
  const [draft, setDraft] = useState<EnvironmentFormDraft>(() => emptyDraft("ssh"));
  const [formBusy, setFormBusy] = useState<"" | "save" | "test" | "pair">("");
  const [formError, setFormError] = useState("");
  const [testFeedback, setTestFeedback] = useState<EnvironmentInfo | null>(null);

  const [pairing, setPairing] = useState<WorkerPairingResult | null>(null);
  const [pairingHubOrigin, setPairingHubOrigin] = useState(() => defaultHubOrigin(client, hubEndpoint));
  const [copiedCommand, setCopiedCommand] = useState<"desktop" | "cli" | null>(null);

  useEffect(() => {
    setPairingHubOrigin(defaultHubOrigin(client, hubEndpoint));
  }, [client, hubEndpoint]);

  useEffect(() => {
    if (liveEnvironments.length > 0) {
      setLocalList(liveEnvironments);
      setLoading(false);
    }
  }, [liveEnvironments]);

  useEffect(() => {
    let active = true;
    if (!client.environments) {
      setLoading(false);
      return;
    }
    setError("");
    const load = onRefresh ? onRefresh() : client.environments();
    void load
      .then((items) => {
        if (active) setLocalList(sortEnvironments(items));
      })
      .catch((loadError) => {
        if (active) setError(loadError instanceof Error ? loadError.message : String(loadError));
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => { active = false; };
  }, [client, onRefresh]);

  const items = useMemo(
    () => sortEnvironments(liveEnvironments.length > 0 ? liveEnvironments : localList),
    [liveEnvironments, localList],
  );

  const upsertLocal = (updated: EnvironmentInfo) => {
    setLocalList((current) => sortEnvironments([...current.filter((item) => item.id !== updated.id), updated]));
  };

  const refreshList = async () => {
    if (onRefresh) {
      const next = await onRefresh();
      setLocalList(sortEnvironments(next));
    } else if (client.environments) {
      const next = await client.environments();
      setLocalList(sortEnvironments(next));
    }
  };

  const openNewForm = (driver: EditableDriver = "ssh") => {
    if (driver === "worker" && isLocalStandalone) return;
    setDraft(emptyDraft(driver));
    setFormError("");
    setTestFeedback(null);
    setFormOpen(true);
  };

  const openEditForm = (item: EnvironmentInfo) => {
    setDraft(draftFromInfo(item));
    setFormError("");
    setTestFeedback(null);
    setFormOpen(true);
  };

  const closeForm = () => {
    setFormOpen(false);
    setFormError("");
    setTestFeedback(null);
  };

  const runTestExisting = async (id: string) => {
    if (!client.testEnvironment) return;
    setTestingId(id);
    setError("");
    try {
      const result = await client.testEnvironment(id);
      upsertLocal(result);
      await refreshList().catch(() => undefined);
    } catch (testError) {
      setError(testError instanceof Error ? testError.message : String(testError));
      void refreshList().catch(() => undefined);
    } finally {
      setTestingId("");
    }
  };

  const runDelete = async (id: string) => {
    if (!client.deleteEnvironment) return;
    setDeleting(true);
    setError("");
    try {
      await client.deleteEnvironment(id);
      setRemovingId("");
      setRotatingWorkerId((current) => (current === id ? "" : current));
      setLocalList((current) => current.filter((item) => item.id !== id));
      if (draft.editingId === id) closeForm();
      if (pairing?.environment.id === id) setPairing(null);
      await refreshList().catch(() => undefined);
    } catch (deleteError) {
      setError(deleteError instanceof Error ? deleteError.message : String(deleteError));
    } finally {
      setDeleting(false);
    }
  };

  const runTestDraft = async () => {
    if (!client.testEnvironmentConfig) return;
    setFormError("");
    setTestFeedback(null);
    let config: EnvironmentConfig;
    try {
      config = buildConfigFromDraft(draft);
    } catch (validationError) {
      setFormError(validationError instanceof Error ? validationError.message : String(validationError));
      return;
    }
    setFormBusy("test");
    try {
      const result = await client.testEnvironmentConfig(config);
      setTestFeedback(result);
    } catch (testError) {
      setFormError(testError instanceof Error ? testError.message : String(testError));
    } finally {
      setFormBusy("");
    }
  };

  const runPairExistingWorker = async (item: EnvironmentInfo) => {
    if (isLocalStandalone || !client.createWorkerPairingToken) return;
    setTestingId(item.id);
    setError("");
    try {
      const result = await client.createWorkerPairingToken({
        ...item.config,
        id: item.id,
        driver: "worker",
      });
      setRotatingWorkerId("");
      setPairing(result);
      setCopiedCommand(null);
      upsertLocal(result.environment);
      await refreshList().catch(() => undefined);
    } catch (pairError) {
      setError(pairError instanceof Error ? pairError.message : String(pairError));
    } finally {
      setTestingId("");
    }
  };

  const submitForm = async (event: FormEvent) => {
    event.preventDefault();
    setFormError("");
    setTestFeedback(null);
    let config: EnvironmentConfig;
    try {
      config = buildConfigFromDraft(draft);
    } catch (validationError) {
      setFormError(validationError instanceof Error ? validationError.message : String(validationError));
      return;
    }

    if (draft.driver === "worker") {
      if (!draft.editingId && localList.some(item => item.id === config.id)) {
        setFormError("该环境 ID 已存在。请更换 ID，或在原环境中选择「重新配对」。");
        return;
      }
      if (!draft.editingId && isLocalStandalone) {
        setFormError("请先连接服务器，再为其他设备生成配对信息");
        return;
      }
      if (!draft.editingId && !client.createWorkerPairingToken) {
        setFormError("当前服务端不支持生成 Worker 配对令牌");
        return;
      }
      setFormBusy("pair");
      try {
        if (draft.editingId && client.saveEnvironment) {
          const saved = await client.saveEnvironment(config);
          upsertLocal(saved);
          closeForm();
          await refreshList().catch(() => undefined);
        } else if (client.createWorkerPairingToken) {
          const result = await client.createWorkerPairingToken(config);
          setPairing(result);
          setCopiedCommand(null);
          upsertLocal(result.environment);
          closeForm();
          await refreshList().catch(() => undefined);
        }
      } catch (saveError) {
        setFormError(saveError instanceof Error ? saveError.message : String(saveError));
      } finally {
        setFormBusy("");
      }
      return;
    }

    if (!client.saveEnvironment) {
      setFormError("当前服务端不支持保存执行环境");
      return;
    }
    setFormBusy("save");
    try {
      const saved = await client.saveEnvironment(config);
      upsertLocal(saved);
      closeForm();
      await refreshList().catch(() => undefined);
    } catch (saveError) {
      setFormError(saveError instanceof Error ? saveError.message : String(saveError));
    } finally {
      setFormBusy("");
    }
  };

  const pairingCommand = pairing
    ? formatWorkerPairingCommand(pairingHubOrigin, pairing.token, pairing.environment.id)
    : "";

  const copyPairingCommand = async (kind: "desktop" | "cli") => {
    if (!pairing || !pairingCommand) return;
    try {
      await writeClipboardText(kind === "cli" ? pairingCommand : JSON.stringify({
        endpoint: pairingHubOrigin.trim(), id: pairing.environment.id, token: pairing.token,
      }));
      setCopiedCommand(kind);
      window.setTimeout(() => setCopiedCommand(null), 1800);
    } catch (copyError) {
      setError(copyError instanceof Error ? copyError.message : String(copyError));
    }
  };

  return (
    <>
      <h1>执行环境</h1>
      <section className="pi-settings-content-section pi-model-management pi-agent-settings pi-env-settings">
        <p>管理 Agent 可以使用的设备和容器。{!isLocalStandalone && "Local 指当前服务器。"}</p>

        <div className="pi-env-toolbar">
          <button type="button" className="pi-env-primary-btn" onClick={() => openNewForm("ssh")}>
            <Plus size={14} />
            <span>添加 SSH</span>
          </button>
          <button type="button" onClick={() => openNewForm("docker")}>
            <Plus size={14} />
            <span>添加 Docker</span>
          </button>
          {client.createWorkerPairingToken && (
            <button
              type="button"
              disabled={isLocalStandalone}
              title={isLocalStandalone ? "请先连接服务器，再为其他设备生成配对信息" : undefined}
              onClick={() => openNewForm("worker")}
            >
              <KeyRound size={14} />
              <span>配对 Worker</span>
            </button>
          )}
        </div>

        {isLocalStandalone && (
          <div className="pi-env-local-notice" role="note">
            <Info size={14} aria-hidden="true" />
            <span>
              要共享这台电脑，请前往「连接」开启共享或粘贴配对信息。要为其他电脑生成配对信息，请先连接服务器。
            </span>
          </div>
        )}

        {error && <span role="alert" className="pi-settings-error">{error}</span>}

        {pairing && !isLocalStandalone && (
          <div className="pi-settings-card pi-agent-card pi-env-pairing-card" role="status">
            <div className="pi-model-section-title">
              <strong>Worker 配对 · {pairing.environment.name || pairing.environment.id}</strong>
              <button type="button" onClick={() => setPairing(null)}>关闭</button>
            </div>
            <small>在目标电脑打开桌面端「设置 → 连接 → 使用配对信息共享本机」，粘贴配对信息。配对信息包含可重复使用的令牌，请妥善保管。</small>
            <label>
              服务器地址
              <input
                type="url"
                aria-label="Worker 服务器地址"
                value={pairingHubOrigin}
                onChange={(event) => {
                  setPairingHubOrigin(event.target.value);
                  setCopiedCommand(null);
                }}
              />
            </label>
            <div className="pi-env-toolbar">
              <button className="pi-env-primary-btn" type="button" disabled={!pairingHubOrigin.trim()}
                onClick={() => void copyPairingCommand("desktop")}>
                {copiedCommand === "desktop" ? <Check size={14} /> : <Copy size={14} />}
                {copiedCommand === "desktop" ? "已复制" : "复制配对信息"}
              </button>
            </div>
            <details>
              <summary>在终端中连接</summary>
              <div className="pi-env-command-box">
                <code>{pairingCommand}</code>
                <button type="button" onClick={() => void copyPairingCommand("cli")}>
                  {copiedCommand === "cli" ? <Check size={14} /> : <Copy size={14} />}
                  <span>{copiedCommand === "cli" ? "已复制" : "复制命令"}</span>
                </button>
              </div>
            </details>
          </div>
        )}

        {formOpen && (
          <form className="pi-settings-card pi-agent-card pi-env-form" onSubmit={(event) => void submitForm(event)}>
            <div className="pi-model-section-title">
              <strong>{draft.editingId ? `编辑环境 · ${draft.editingId}` : "新增执行环境"}</strong>
              <button type="button" disabled={Boolean(formBusy)} onClick={closeForm}>取消</button>
            </div>

            {!draft.editingId && (
              <div className="pi-env-driver-tabs" role="radiogroup" aria-label="环境驱动类型">
                {(["ssh", "docker", "worker"] as EditableDriver[]).map((driver) => {
                  const driverDisabled = driver === "worker" && isLocalStandalone;
                  return (
                    <button
                      key={driver}
                      type="button"
                      role="radio"
                      aria-checked={draft.driver === driver}
                      disabled={driverDisabled}
                      title={driverDisabled ? "反向 Worker 需要连接到远程 pi-go web Hub" : undefined}
                      className={draft.driver === driver ? "is-active" : ""}
                      onClick={() => {
                        if (driverDisabled) return;
                        setDraft((current) => ({ ...current, driver }));
                        setFormError("");
                        setTestFeedback(null);
                      }}
                    >
                      {DRIVER_LABELS[driver]}
                    </button>
                  );
                })}
              </div>
            )}

            <div className="pi-env-form-grid">
              <label>
                环境 ID
                <input
                  required
                  disabled={Boolean(draft.editingId) || Boolean(formBusy)}
                  aria-label="环境 ID"
                  placeholder="例如 gpu-box 或 win-dev"
                  value={draft.id}
                  onChange={(event) => setDraft((current) => ({ ...current, id: event.target.value }))}
                />
              </label>
              <label>
                显示名称（可选）
                <input
                  disabled={Boolean(formBusy)}
                  aria-label="环境名称"
                  placeholder="例如 RTX 4090 开发机"
                  value={draft.name}
                  onChange={(event) => setDraft((current) => ({ ...current, name: event.target.value }))}
                />
              </label>
            </div>

            <label>
              环境说明 / 已安装工具备注（可选）
              <textarea
                rows={2}
                disabled={Boolean(formBusy)}
                aria-label="环境说明"
                placeholder="例如：Ubuntu 24.04，已安装 CUDA 12.4、Python 3.12、Docker，适合训练与构建任务"
                value={draft.description}
                onChange={(event) => setDraft((current) => ({ ...current, description: event.target.value }))}
              />
            </label>

            <label>
              默认工作目录（可选）
              <input
                disabled={Boolean(formBusy)}
                aria-label="默认工作目录"
                placeholder={draft.driver === "worker" ? "/workspace 或 C:\\Projects" : "/workspace"}
                value={draft.defaultCwd}
                onChange={(event) => setDraft((current) => ({ ...current, defaultCwd: event.target.value }))}
              />
            </label>

            {draft.driver === "ssh" && (
              <>
                <div className="pi-env-form-grid">
                  <label>
                    主机地址 (Host)
                    <input
                      required
                      disabled={Boolean(formBusy)}
                      aria-label="SSH 主机"
                      placeholder="192.168.1.50 或 ssh config 别名"
                      value={draft.sshHost}
                      onChange={(event) => setDraft((current) => ({ ...current, sshHost: event.target.value }))}
                    />
                  </label>
                  <label>
                    端口 (Port)
                    <input
                      type="number"
                      min={1}
                      max={65535}
                      disabled={Boolean(formBusy)}
                      aria-label="SSH 端口"
                      placeholder="22"
                      value={draft.sshPort}
                      onChange={(event) => setDraft((current) => ({ ...current, sshPort: event.target.value }))}
                    />
                  </label>
                </div>
                <div className="pi-env-form-grid">
                  <label>
                    用户名 (User)
                    <input
                      disabled={Boolean(formBusy)}
                      aria-label="SSH 用户名"
                      placeholder="dev"
                      value={draft.sshUser}
                      onChange={(event) => setDraft((current) => ({ ...current, sshUser: event.target.value }))}
                    />
                  </label>
                  <label>
                    私钥路径 (Identity File)
                    <input
                      disabled={Boolean(formBusy)}
                      aria-label="SSH 私钥路径"
                      placeholder="~/.ssh/id_ed25519"
                      value={draft.sshIdentityFile}
                      onChange={(event) => setDraft((current) => ({ ...current, sshIdentityFile: event.target.value }))}
                    />
                  </label>
                </div>
                <label>
                  密码（可选，优先使用密钥或 ssh-agent）
                  <input
                    type="password"
                    autoComplete="off"
                    disabled={Boolean(formBusy)}
                    aria-label="SSH 密码"
                    placeholder={draft.sshHasPassword ? "已保存密码，留空保持不变" : "留空使用密钥 / ssh-agent"}
                    value={draft.sshPassword}
                    onChange={(event) => setDraft((current) => ({ ...current, sshPassword: event.target.value }))}
                  />
                </label>
                <div className="pi-env-checkbox-row">
                  <label className="pi-agent-check">
                    <input
                      type="checkbox"
                      disabled={Boolean(formBusy)}
                      checked={draft.sshUseSshConfig}
                      onChange={(event) => setDraft((current) => ({ ...current, sshUseSshConfig: event.target.checked }))}
                    />
                    <span>读取 ~/.ssh/config</span>
                  </label>
                  <label className="pi-agent-check">
                    <input
                      type="checkbox"
                      disabled={Boolean(formBusy)}
                      checked={draft.sshInsecureIgnoreHostKey}
                      onChange={(event) => setDraft((current) => ({ ...current, sshInsecureIgnoreHostKey: event.target.checked }))}
                    />
                    <span>跳过主机密钥校验 (insecureIgnoreHostKey)</span>
                  </label>
                </div>
              </>
            )}

            {draft.driver === "docker" && (
              <>
                <div className="pi-env-form-grid">
                  <label>
                    容器名称或 ID
                    <input
                      required
                      disabled={Boolean(formBusy)}
                      aria-label="Docker 容器"
                      placeholder="例如 dev-sandbox"
                      value={draft.dockerContainer}
                      onChange={(event) => setDraft((current) => ({ ...current, dockerContainer: event.target.value }))}
                    />
                  </label>
                  <label>
                    容器用户（可选）
                    <input
                      disabled={Boolean(formBusy)}
                      aria-label="Docker 用户"
                      placeholder="root 或 dev"
                      value={draft.dockerUser}
                      onChange={(event) => setDraft((current) => ({ ...current, dockerUser: event.target.value }))}
                    />
                  </label>
                </div>
                <div className="pi-env-form-grid">
                  <label>
                    Docker Host（可选）
                    <input
                      disabled={Boolean(formBusy)}
                      aria-label="Docker Host"
                      placeholder="unix:///var/run/docker.sock"
                      value={draft.dockerHost}
                      onChange={(event) => setDraft((current) => ({ ...current, dockerHost: event.target.value }))}
                    />
                  </label>
                  <label>
                    Docker 命令路径（可选）
                    <input
                      disabled={Boolean(formBusy)}
                      aria-label="Docker Binary"
                      placeholder="docker"
                      value={draft.dockerBinary}
                      onChange={(event) => setDraft((current) => ({ ...current, dockerBinary: event.target.value }))}
                    />
                  </label>
                </div>
              </>
            )}

            {draft.driver === "worker" && (
              <>
                <label>
                  允许访问的根目录（可选，每行一个路径）
                  <textarea
                    rows={2}
                    disabled={Boolean(formBusy)}
                    aria-label="Worker 允许根目录"
                    placeholder={"/workspace\n/data/projects"}
                    value={draft.workerAllowedRoots}
                    onChange={(event) => setDraft((current) => ({ ...current, workerAllowedRoots: event.target.value }))}
                  />
                </label>
                <small>
                  {draft.editingId
                    ? "保存配置不会轮换现有配对令牌；如需重新配对请使用卡片上的「重新配对」。"
                    : "可在目标电脑的桌面端粘贴配对信息，或使用终端命令连接。"}
                </small>
              </>
            )}

            <details>
              <summary>高级选项</summary>
              <div className="pi-env-form-grid">
                <label>
                  Shell 路径（可选）
                  <input
                    disabled={Boolean(formBusy)}
                    placeholder="/bin/bash"
                    value={draft.shellPath}
                    onChange={(event) => setDraft((current) => ({ ...current, shellPath: event.target.value }))}
                  />
                </label>
                <label>
                  命令前缀（可选）
                  <input
                    disabled={Boolean(formBusy)}
                    placeholder="例如 nix develop -c"
                    value={draft.commandPrefix}
                    onChange={(event) => setDraft((current) => ({ ...current, commandPrefix: event.target.value }))}
                  />
                </label>
              </div>
              {draft.driver === "ssh" && (
                <label>
                  Known Hosts 文件路径（可选）
                  <input
                    disabled={Boolean(formBusy)}
                    placeholder="~/.ssh/known_hosts"
                    value={draft.sshKnownHosts}
                    onChange={(event) => setDraft((current) => ({ ...current, sshKnownHosts: event.target.value }))}
                  />
                </label>
              )}
              <label>
                附加环境变量（每行 KEY=VALUE）
                <textarea
                  rows={2}
                  disabled={Boolean(formBusy)}
                  placeholder={"CUDA_VISIBLE_DEVICES=0\nLANG=C.UTF-8"}
                  value={draft.envText}
                  onChange={(event) => setDraft((current) => ({ ...current, envText: event.target.value }))}
                />
              </label>
            </details>

            <div className="pi-model-actions pi-translation-actions">
              {draft.driver !== "worker" && client.testEnvironmentConfig && (
                <button type="button" disabled={Boolean(formBusy)} onClick={() => void runTestDraft()}>
                  <RotateCw size={14} className={formBusy === "test" ? "pi-loading-spinner" : undefined} />
                  <span>{formBusy === "test" ? "正在测试…" : "测试配置"}</span>
                </button>
              )}
              <button type="submit" className="pi-translation-save" disabled={Boolean(formBusy)}>
                {draft.driver === "worker"
                  ? (formBusy === "pair" ? "正在处理…" : (draft.editingId ? "保存配置" : "生成配对信息"))
                  : (formBusy === "save" ? "正在保存…" : "保存环境")}
              </button>
            </div>

            {formError && <span role="alert" className="pi-settings-error">{formError}</span>}
            {testFeedback && (
              <div className="pi-translation-preview" role="status">
                <small>
                  测试结果：{environmentStatusLabel(testFeedback.status)}
                  {testFeedback.os || testFeedback.arch ? ` · ${[testFeedback.os, testFeedback.arch].filter(Boolean).join("/")}` : ""}
                  {testFeedback.homeDir ? ` · Home: ${testFeedback.homeDir}` : ""}
                </small>
                {testFeedback.lastError && <p className="pi-settings-error">{testFeedback.lastError}</p>}
              </div>
            )}
          </form>
        )}

        {loading && items.length === 0 ? (
          <div className="pi-settings-card pi-agent-card"><span role="status">正在加载执行环境…</span></div>
        ) : (
          <div className="pi-env-list">
            {items.map((item) => {
              const isLocal = item.id === LOCAL_ENVIRONMENT_ID || item.driver === "local";
              const summary = environmentSummary(item);
              const busy = testingId === item.id;
              return (
                <article className="pi-settings-card pi-agent-card pi-env-card" key={item.id}>
                  <div className="pi-env-card-header">
                    <div className="pi-env-card-title">
                      <span className={`pi-env-dot is-${item.status}`} aria-hidden="true" />
                      <strong>{item.name || item.id}</strong>
                      {item.name && item.name !== item.id && <code className="pi-env-id-code">{item.id}</code>}
                      <span className="pi-env-driver-pill">{DRIVER_LABELS[item.driver] ?? item.driver}</span>
                      <span className={`pi-env-status-label is-${item.status}`}>{environmentStatusLabel(item.status)}</span>
                    </div>
                    <div className="pi-env-card-actions">
                      {client.testEnvironment && (
                        <button
                          type="button"
                          disabled={busy || deleting}
                          onClick={() => void runTestExisting(item.id)}
                          title="检测环境连通性"
                        >
                          <RotateCw size={13} className={busy ? "pi-loading-spinner" : undefined} />
                          <span>{busy ? "检测中…" : "测试"}</span>
                        </button>
                      )}
                      {!isLocal && item.driver === "worker" && client.createWorkerPairingToken && (
                        <button
                          type="button"
                          disabled={busy || deleting || isLocalStandalone}
                          onClick={() => {
                            setRemovingId("");
                            setRotatingWorkerId(item.id);
                          }}
                          title={isLocalStandalone
                            ? "请先连接服务器再重新配对"
                            : "重新生成配对令牌（会断开当前已连接的 Worker）"}
                        >
                          <Terminal size={13} />
                          <span>重新配对</span>
                        </button>
                      )}
                      {!isLocal && (
                        <button
                          type="button"
                          disabled={busy || deleting}
                          aria-label={`编辑环境 ${item.name || item.id}`}
                          onClick={() => openEditForm(item)}
                        >
                          <Pencil size={13} />
                          <span>编辑</span>
                        </button>
                      )}
                      {!isLocal && client.deleteEnvironment && (
                        <button
                          type="button"
                          disabled={busy || deleting}
                          aria-label={`删除环境 ${item.name || item.id}`}
                          onClick={() => {
                            setRotatingWorkerId("");
                            setRemovingId(item.id);
                          }}
                        >
                          <Trash2 size={13} />
                        </button>
                      )}
                    </div>
                  </div>

                  {item.description && <p className="pi-env-description">{item.description}</p>}

                  {summary.length > 0 && (
                    <div className="pi-env-meta">
                      <Server size={12} aria-hidden="true" />
                      <span>{summary.join(" · ")}</span>
                    </div>
                  )}

                  {item.lastError && (
                    <span role="alert" className="pi-settings-error">{item.lastError}</span>
                  )}

                  {rotatingWorkerId === item.id && !isLocalStandalone && (
                    <InlineConfirmation
                      message={`重新生成“${item.name || item.id}”的配对令牌？旧令牌将立即失效，当前已连接的 Worker 会立即断开。`}
                      confirmLabel="确认重新配对"
                      cancelLabel="取消重新配对"
                      working={busy}
                      onConfirm={() => void runPairExistingWorker(item)}
                      onCancel={() => setRotatingWorkerId("")}
                    />
                  )}

                  {removingId === item.id && (
                    <InlineConfirmation
                      message={`删除执行环境“${item.name || item.id}”？`}
                      working={deleting}
                      onConfirm={() => void runDelete(item.id)}
                      onCancel={() => setRemovingId("")}
                    />
                  )}
                </article>
              );
            })}
          </div>
        )}
      </section>
    </>
  );
}

import { FormEvent, useEffect, useRef, useState } from "react";
import { ArrowLeft, Bot, Box, Info, Languages, Pencil, Radio, Server, Settings, SlidersHorizontal, Sparkles, Trash2 } from "lucide-react";
import type { ApplicationClient, ClientKind, EnvironmentInfo, TranslationSettingsView } from "../contracts";
import { useDialogFocus } from "../primitives/useDialogFocus";
import { InlineConfirmation } from "../primitives/InlineConfirmation";
import type { StreamingInputBehavior } from "../streaming-input-behavior";
import type { RemoteConnection } from "../remote-connections";
import type { HostSharing } from "../host-sharing";
import { ShareManager, ShareOptions, ShareRow, useShareAction, useSharing } from "./DeviceSharing";
import type { HostUpdater } from "../host-update";
import { HostUpdatePanel } from "./HostUpdatePanel";
import { useBackNavigation } from "../primitives/useBackNavigation";
import { EnvironmentsSettings } from "./EnvironmentsSettings";
import { ExternalAgents } from "./ExternalAgents";
import { ModelManagement } from "./ModelManagement";
import { RuntimeSettings } from "./RuntimeSettings";
import { SkillsAndPromptsSettings } from "./SkillsAndPromptsSettings";
import { TranslationSettings } from "./TranslationSettings";

export type SettingsPage =
  | "models"
  | "runtime"
  | "skills"
  | "agents"
  | "environments"
  | "translation"
  | "connection"
  | "about";

interface SettingsDrawerProps {
  open: boolean;
  requestedPage?: { page: SettingsPage; nonce: number } | null;
  client: ApplicationClient;
  cwd: string;
  environmentId?: string;
  kind: ClientKind;
  endpoint: string;
  hubEndpoint?: string;
  environments?: EnvironmentInfo[];
  nodes: RemoteConnection[];
  version: string;
  hostUpdater?: HostUpdater;
  hostSharing?: HostSharing;
  localAvailable: boolean;
  localError?: string;
  hostKind: "desktop" | "web" | "mobile";
  streamingInputBehavior: StreamingInputBehavior;
  onClose(): void;
  onUseLocal(): void;
  onUseRemote(endpoint: string): void;
  onSaveRemote(node: RemoteConnection, previousEndpoint?: string): void;
  onRemoveRemote(endpoint: string): void;
  onStreamingInputBehaviorChange(value: StreamingInputBehavior): void;
  onTranslationSettingsChange?(value: TranslationSettingsView): void;
  onRefreshEnvironments?(): Promise<EnvironmentInfo[]>;
  onSettingsChanged?(): void;
}

export function SettingsDrawer(props: SettingsDrawerProps) {
  const [endpoint, setEndpoint] = useState("");
  const [name, setName] = useState("");
  const [editingEndpoint, setEditingEndpoint] = useState<string | undefined>();
  const [removingEndpoint, setRemovingEndpoint] = useState("");
  const [error, setError] = useState("");
  const defaultInitialPage: SettingsPage =
    props.hostKind === "mobile" && !props.endpoint && props.kind === "remote"
      ? "connection"
      : "models";
  const [page, setPage] = useState<SettingsPage>(props.requestedPage?.page ?? defaultInitialPage);
  const shares = useSharing(props.open && page === "connection" ? props.hostSharing : undefined);
  const [unpairOnRemove, setUnpairOnRemove] = useState(false);
  const removal = useShareAction();
  const nodes = props.hostSharing && props.kind === "remote" && props.endpoint &&
    !props.nodes.some(node => node.endpoint === props.endpoint)
    ? [...props.nodes, { endpoint: props.endpoint, name: props.endpoint }] : props.nodes;
  const dialogRef = useRef<HTMLElement>(null);
  const backRef = useRef<HTMLButtonElement>(null);
  const removeButtonRef = useRef<HTMLButtonElement | null>(null);

  useDialogFocus(props.open, dialogRef, backRef);
  useBackNavigation(props.open, props.onClose, 30);

  useEffect(() => {
    if (!props.open) {
      setError("");
      setRemovingEndpoint("");
    }
  }, [props.open]);

  useEffect(() => {
    if (props.requestedPage) {
      setPage(props.requestedPage.page);
    }
  }, [props.requestedPage]);

  const cancelRemove = () => {
    setRemovingEndpoint("");
    removeButtonRef.current?.focus();
  };

  const remove = (target: string) => removal.run(async () => {
    if (unpairOnRemove && shares.find(target)) await props.hostSharing?.unpair(target, false);
    props.onRemoveRemote(target);
    setRemovingEndpoint("");
    if (editingEndpoint === target) {
      setEditingEndpoint(undefined);
      setName("");
      setEndpoint("");
    }
  });
  const remoteOnly = props.hostKind !== "desktop";
  const remoteLabel = props.hostKind === "mobile"
    ? "Agent Core 地址"
    : props.hostKind === "web"
      ? "Web 服务地址"
      : "服务器地址";
  const remoteDescription = props.hostKind === "web"
    ? "连接提供当前工作区的 pi-go Web API。"
    : props.hostKind === "mobile"
      ? "连接运行 pi-go Web API 的设备。"
      : "输入 pi-go 服务器地址，连接后可选择共享本机。";

  const connectRemote = (event: FormEvent) => {
    event.preventDefault();
    try {
      props.onSaveRemote({ name, endpoint }, editingEndpoint);
      setName("");
      setEndpoint("");
      setEditingEndpoint(undefined);
      setError("");
    } catch (connectError) {
      setError(connectError instanceof Error ? connectError.message : String(connectError));
    }
  };

  if (!props.open) return null;

  return (
    <section ref={dialogRef} className="pi-settings-page" role="dialog" aria-modal="true" aria-label="设置" tabIndex={-1}>
      <aside className="pi-settings-navigation">
        <button ref={backRef} className="pi-settings-back" type="button" onClick={props.onClose}>
          <ArrowLeft size={17} />
          <span>返回应用</span>
        </button>
        <div className="pi-settings-nav-group">
          <div className="pi-settings-nav-label">pi</div>
          <button
            type="button"
            className={page === "models" ? "is-active" : ""}
            aria-label="模型"
            onClick={() => setPage("models")}
          >
            <Box size={17} />
            <span>模型</span>
          </button>
          <button
            type="button"
            className={page === "runtime" ? "is-active" : ""}
            aria-label="运行参数"
            onClick={() => setPage("runtime")}
          >
            <SlidersHorizontal size={17} />
            <span>运行参数</span>
          </button>
          {(props.client.skills || props.client.promptResources) && (
            <button
              type="button"
              className={page === "skills" ? "is-active" : ""}
              aria-label="技能与指令"
              onClick={() => setPage("skills")}
            >
              <Sparkles size={17} />
              <span>技能与指令</span>
            </button>
          )}
          {props.client.backends && <button
            type="button"
            className={page === "agents" ? "is-active" : ""}
            aria-label="外部 Agent"
            onClick={() => setPage("agents")}
          >
            <Bot size={17} />
            <span>外部 Agent</span>
          </button>}
          {props.client.environments && <button
            type="button"
            className={page === "environments" ? "is-active" : ""}
            aria-label="执行环境"
            onClick={() => setPage("environments")}
          >
            <Server size={17} />
            <span>执行环境</span>
          </button>}
          {props.client.translationSettings && <button
            type="button"
            className={page === "translation" ? "is-active" : ""}
            aria-label="翻译"
            onClick={() => setPage("translation")}
          >
            <Languages size={17} />
            <span>翻译</span>
          </button>}
          <button
            type="button"
            className={page === "connection" ? "is-active" : ""}
            aria-label="连接"
            onClick={() => setPage("connection")}
          >
            <Radio size={17} />
            <span>连接</span>
          </button>
          <button
            type="button"
            className={page === "about" ? "is-active" : ""}
            aria-label="关于"
            onClick={() => setPage("about")}
          >
            <Info size={17} />
            <span>关于</span>
          </button>
        </div>
      </aside>

      <main className="pi-settings-content">
        {page === "connection" && shares.managed && shares.host ? (
          <ShareManager key={shares.managed.endpoint} device={shares.managed} host={shares.host} shares={shares} />
        ) : page === "connection" ? (
          <>
            <h1>连接</h1>
            <section className="pi-settings-content-section">
              <h2>{props.hostSharing ? "服务器" : "Agent Core"}</h2>
              <div className="pi-settings-card">
                {props.hostKind === "desktop" && (
                  <button
                    className={`pi-connection-row ${props.kind === "local" ? "is-selected" : ""}`}
                    type="button"
                    disabled={!props.localAvailable}
                    onClick={props.onUseLocal}
                  >
                    <span className="pi-settings-item-icon"><Settings size={17} /></span>
                    <span>
                      <strong>本地模式</strong>
                      <small>使用此设备运行的 pi-go</small>
                    </span>
                    <span className="pi-selection-dot" aria-hidden="true" />
                  </button>
                )}
                {props.hostKind === "desktop" && props.localError && <p className="pi-settings-error">{props.localError}</p>}
                {nodes.map((node) => (
                  <div
                    className={`pi-saved-connection ${removingEndpoint === node.endpoint ? "is-removing" : ""}`}
                    key={node.endpoint}
                    onKeyDown={(event) => {
                      if (event.key === "Escape" && removingEndpoint === node.endpoint) {
                        event.preventDefault();
                        event.stopPropagation();
                        cancelRemove();
                      }
                    }}
                  >
                    <button
                      className={`pi-connection-row ${props.kind === "remote" && node.endpoint === props.endpoint ? "is-selected" : ""}`}
                      type="button"
                      onClick={() => {
                        setRemovingEndpoint("");
                        props.onUseRemote(node.endpoint);
                      }}
                      aria-label={`连接 ${node.name}`}
                      aria-pressed={props.kind === "remote" && node.endpoint === props.endpoint}
                    >
                      <span className="pi-settings-item-icon"><Radio size={17} /></span>
                      <span><strong>{node.name}</strong><small>{node.endpoint}</small></span>
                      <span className="pi-selection-dot" aria-hidden="true" />
                    </button>
                    <button
                      className="pi-icon-button"
                      type="button"
                      aria-label={`编辑节点 ${node.name}`}
                      title="编辑节点"
                      onClick={() => {
                        setRemovingEndpoint("");
                        setName(node.name);
                        setEndpoint(node.endpoint);
                        setEditingEndpoint(node.endpoint);
                        setError("");
                      }}
                    ><Pencil size={15} /></button>
                    <button
                      className="pi-icon-button"
                      type="button"
                      aria-label={`移除节点 ${node.name}`}
                      aria-expanded={removingEndpoint === node.endpoint}
                      title="移除保存的节点"
                      onClick={(event) => {
                        removal.setError("");
                        setUnpairOnRemove(false);
                        removeButtonRef.current = event.currentTarget;
                        setRemovingEndpoint(node.endpoint);
                      }}
                    ><Trash2 size={15} /></button>
                    {removingEndpoint === node.endpoint ? (
                      <div className="pi-connection-remove-confirm">
                        {shares.find(node.endpoint) && <label>
                          <input type="checkbox" checked={unpairOnRemove} disabled={removal.busy}
                            onChange={e => setUnpairOnRemove(e.target.checked)} />
                          同时停止共享并解除配对
                        </label>}
                        <InlineConfirmation
                          working={removal.busy}
                          message={`移除“${node.name}”的连接记录？${shares.find(node.endpoint) && !unpairOnRemove ? "将保留本机共享设置。" : ""}`}
                          onConfirm={() => void remove(node.endpoint)}
                          onCancel={cancelRemove}
                        />
                        {removal.error && <p className="pi-settings-error" role="alert">{removal.error}</p>}
                      </div>
                    ) : <ShareRow shares={shares} endpoint={node.endpoint} name={node.name} />}
                  </div>
                ))}
                <form className={`pi-remote-form ${remoteOnly ? "is-remote-only" : ""}`} onSubmit={connectRemote}>
                  <div>
                    <label htmlFor="pi-remote-name">{editingEndpoint ? "编辑" : "添加"}{props.hostSharing ? "服务器" : "节点"}</label>
                    <p>{remoteDescription}</p>
                    {editingEndpoint && shares.find(editingEndpoint) && <p>更改地址会保留原服务器的共享，新地址需要单独授权。</p>}
                  </div>
                  <input
                    id="pi-remote-name"
                    aria-label={props.hostSharing ? "服务器名称" : "节点名称"}
                    placeholder={props.hostSharing ? "服务器名称（可选）" : "节点名称（可选）"}
                    value={name}
                    onChange={(event) => setName(event.target.value)}
                  />
                  <div className="pi-remote-controls">
                    <input
                      id="pi-remote-endpoint"
                      aria-label={remoteLabel}
                      type="url"
                      inputMode="url"
                      required
                      placeholder={remoteOnly ? "https://pi.example.com" : "http://192.168.1.10:30141"}
                      value={endpoint}
                      onChange={(event) => setEndpoint(event.target.value)}
                    />
                    <button type="submit">{editingEndpoint ? "保存并连接" : "添加并连接"}</button>
                  </div>
                  {editingEndpoint && <button className="pi-secondary-button" type="button" onClick={() => {
                    setEditingEndpoint(undefined);
                    setName("");
                    setEndpoint("");
                    setError("");
                  }}>取消编辑</button>}
                  {error && <p className="pi-settings-error">{error}</p>}
                </form>
              </div>
              {shares.error && <p className="pi-settings-error" role="alert">{shares.error}</p>}
            </section>
            <ShareOptions shares={shares} saved={nodes.map(node => node.endpoint)} />
          </>
        ) : page === "environments" ? (
          <EnvironmentsSettings
            key={`${props.client.kind}:${props.client.endpoint}`}
            client={props.client}
            environments={props.environments ?? []}
            hubEndpoint={props.hubEndpoint}
            onRefresh={props.onRefreshEnvironments}
          />
        ) : page === "agents" ? (
          <ExternalAgents key={props.client.endpoint} client={props.client} />
        ) : page === "models" ? (
          <ModelManagement
            key={`${props.client.kind}:${props.client.endpoint}:${props.cwd}`}
            client={props.client}
            cwd={props.cwd}
            environmentId={props.environmentId}
            onChanged={props.onSettingsChanged}
          />
        ) : page === "runtime" ? (
          <RuntimeSettings
            key={`${props.client.kind}:${props.client.endpoint}:${props.cwd}:${props.environmentId ?? ""}`}
            client={props.client}
            cwd={props.cwd}
            environmentId={props.environmentId}
            streamingInputBehavior={props.streamingInputBehavior}
            onStreamingInputBehaviorChange={props.onStreamingInputBehaviorChange}
            onSettingsSaved={props.onSettingsChanged}
          />
        ) : page === "skills" ? (
          <SkillsAndPromptsSettings
            key={`${props.client.kind}:${props.client.endpoint}:${props.cwd}:${props.environmentId ?? ""}`}
            client={props.client}
            cwd={props.cwd}
            environmentId={props.environmentId}
            onChanged={props.onSettingsChanged}
          />
        ) : page === "translation" ? (
          <TranslationSettings
            key={`${props.client.kind}:${props.client.endpoint}:${props.cwd}`}
            client={props.client}
            cwd={props.cwd}
            onChange={props.onTranslationSettingsChange}
          />
        ) : (
          <>
            <h1>关于</h1>
            <section className="pi-settings-content-section">
              <h2>pi</h2>
              <div className="pi-settings-card">
                <div className="pi-settings-about-row">
                  <span>
                    <strong>{props.hostKind === "mobile" ? "pi Mobile" : props.hostKind === "web" ? "pi Web" : "pi GUI"}</strong>
                    <small>{props.hostKind === "mobile" ? "连接远程 pi-go Agent Core 的移动端" : props.hostKind === "web" ? "浏览器中的 pi-go Agent 工作区" : "内嵌完整 pi-go Agent Core 的独立桌面端"}</small>
                  </span>
                  <code>{props.version}</code>
                </div>
              </div>
            </section>
            {props.hostUpdater && <HostUpdatePanel updater={props.hostUpdater} />}
          </>
        )}
      </main>
    </section>
  );
}

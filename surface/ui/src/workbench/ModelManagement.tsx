import { FormEvent, useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  ArrowLeft,
  Check,
  ChevronDown,
  ChevronRight,
  ExternalLink,
  Globe,
  KeyRound,
  LoaderCircle,
  Pencil,
  Play,
  Plus,
  RefreshCw,
  RotateCcw,
  Search,
  SlidersHorizontal,
  Trash2,
  X,
} from "lucide-react";
import type {
  ApplicationClient,
  DiscoveredModel,
  ModelCatalogEntry,
  ModelCostRates,
  ModelDefinition,
  ModelListItem,
  ModelPresetRequest,
  ModelProbeResult,
  ModelProviderConfig,
  ModelProviderInfo,
  ModelSyncResult,
  OAuthLoginBegin,
  ProviderModelInfo,
  RuntimeSettingsSnapshot,
} from "../contracts";
import {
  currentPreset,
  matchModelPreset,
  modelFromService,
  modelPresetRequest,
  resolveModelDraft,
  type ModelDraftRow,
} from "./model-discovery";
import { editorThinking, thinkingLevels, type ThinkingLevel } from "./model-thinking";
import { thinkingLevelLabel } from "./ModelConfigControl";
import { useBackNavigation } from "../primitives/useBackNavigation";
import { Switch } from "../primitives/Switch";
import { InlineConfirmation } from "../primitives/InlineConfirmation";
import { useMutationCoordinator } from "./mutation-queue";

const errorText = (error: unknown) => (error instanceof Error ? error.message : String(error));
const numberText = (value: number) => {
  if (value >= 1_000_000 && value % 1_000_000 === 0) return `${value / 1_000_000}M`;
  return value >= 1000 ? `${Math.round(value / 1000)}k` : String(value);
};

function formatPriceBadge(cost?: ModelCostRates): string {
  if (!cost) return "";
  const inp = cost.input ?? 0;
  const out = cost.output ?? 0;
  if (inp <= 0 && out <= 0) return "";
  const fmt = (n: number) => (Number.isInteger(n) ? String(n) : n.toFixed(2).replace(/\.?0+$/, ""));
  return `$${fmt(inp)}/$${fmt(out)}`;
}

interface HeaderPair {
  key: string;
  value: string;
}

function recordToHeaderPairs(headers?: Record<string, string>): HeaderPair[] {
  if (!headers) return [];
  return Object.entries(headers).map(([key, value]) => ({ key, value }));
}

function headerPairsToRecord(pairs: HeaderPair[]): Record<string, string> | undefined {
  const out: Record<string, string> = {};
  for (const pair of pairs) {
    const k = pair.key.trim();
    if (k) out[k] = pair.value;
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

function cleanOptionalNumber(raw: string): number | undefined {
  const trimmed = raw.trim();
  if (!trimmed) return undefined;
  const parsed = Number(trimmed);
  return Number.isFinite(parsed) && parsed >= 0 ? parsed : undefined;
}

function cleanCostRates(cost?: ModelCostRates): ModelCostRates | undefined {
  if (!cost) return undefined;
  const hasAny = [cost.input, cost.output, cost.cacheRead, cost.cacheWrite].some(
    (v) => v !== undefined && Number.isFinite(v),
  );
  return hasAny ? cost : undefined;
}

function DefaultModelCard({
  client,
  cwd,
  environmentId,
  refreshToken,
  onChanged,
}: {
  client: ApplicationClient;
  cwd: string;
  environmentId?: string;
  refreshToken: number;
  onChanged?(): void;
}) {
  const [settingsSnap, setSettingsSnap] = useState<RuntimeSettingsSnapshot | null>(null);
  const [availableModels, setAvailableModels] = useState<ModelListItem[]>([]);
  const [error, setError] = useState("");
  const latestGlobalRef = useRef<RuntimeSettingsSnapshot["global"]>({});

  const mutations = useMutationCoordinator({
    onError: (cause) => setError(errorText(cause)),
    revalidate: async (isCurrent) => {
      if (!client.runtimeSettings) return;
      const [snap, models] = await Promise.all([
        client.runtimeSettings(cwd, environmentId),
        client.models(cwd, environmentId).catch(() => null),
      ]);
      if (!isCurrent()) return;
      latestGlobalRef.current = snap.global;
      setSettingsSnap(snap);
      if (models) setAvailableModels(models.modelList);
      onChanged?.();
    },
  });

  // Initial hydration for (client, cwd, environmentId)
  useEffect(() => {
    if (!client.runtimeSettings) return;
    let active = true;
    const isCurrent = mutations.beginRead();
    Promise.all([
      client.runtimeSettings(cwd, environmentId),
      client.models(cwd, environmentId).catch(() => null),
    ])
      .then(([snap, models]) => {
        if (!active || !isCurrent()) return;
        latestGlobalRef.current = snap.global;
        setSettingsSnap(snap);
        setAvailableModels(models?.modelList ?? []);
      })
      .catch((cause) => {
        if (active) setError(errorText(cause));
      });
    return () => {
      active = false;
    };
  }, [client, cwd, environmentId, mutations]);

  // Quietly refresh available model options when providers/models below change
  useEffect(() => {
    if (refreshToken === 0) return;
    let active = true;
    client
      .models(cwd, environmentId)
      .then((models) => {
        if (active) setAvailableModels(models.modelList);
      })
      .catch(() => undefined);
    return () => {
      active = false;
    };
  }, [client, cwd, environmentId, refreshToken]);

  if (!client.runtimeSettings || !client.saveRuntimeSettings || !settingsSnap) return null;

  const globalCfg = settingsSnap.global;
  const currentModelValue =
    globalCfg.defaultProvider && globalCfg.defaultModel
      ? `${globalCfg.defaultProvider}/${globalCfg.defaultModel}`
      : "";
  const currentThinking = globalCfg.defaultThinkingLevel || "";

  const groupedModels = new Map<string, { label: string; items: ModelListItem[] }>();
  for (const item of availableModels) {
    const group = groupedModels.get(item.provider) ?? {
      label: item.providerName?.trim() || item.provider,
      items: [],
    };
    group.items.push(item);
    groupedModels.set(item.provider, group);
  }
  const hasSavedMissing =
    Boolean(currentModelValue) &&
    !availableModels.some((m) => `${m.provider}/${m.id}` === currentModelValue);

  const savePatch = (patch: Partial<typeof globalCfg>) => {
    setError("");
    const nextGlobal = { ...latestGlobalRef.current, ...patch };
    latestGlobalRef.current = nextGlobal;
    setSettingsSnap((cur) => (cur ? { ...cur, global: nextGlobal } : cur));
    void mutations.enqueue(async () => {
      await client.saveRuntimeSettings!("global", nextGlobal, cwd, environmentId);
    });
  };

  return (
    <div className="pi-settings-group">
      <div className="pi-settings-section-title">
        <h2>新会话默认</h2>
      </div>
      <div className="pi-settings-card pi-settings-padded-card">
        <div className="pi-settings-field-grid">
          <label className="pi-field-label">
            <span>默认模型</span>
            <select
              aria-label="默认模型"
              value={currentModelValue}
              onChange={(event) => {
                const val = event.target.value;
                if (!val) {
                  savePatch({ defaultProvider: "", defaultModel: "" });
                  return;
                }
                const slash = val.indexOf("/");
                if (slash > 0) {
                  savePatch({
                    defaultProvider: val.slice(0, slash),
                    defaultModel: val.slice(slash + 1),
                  });
                }
              }}
            >
              <option value="">
                {availableModels.length === 0 ? "自动（请先在下方渠道启用模型）" : "自动选择可用模型"}
              </option>
              {hasSavedMissing && (
                <option value={currentModelValue}>{currentModelValue}（当前不可用）</option>
              )}
              {[...groupedModels.entries()].map(([providerId, group]) => (
                <optgroup key={providerId} label={group.label}>
                  {group.items.map((item) => (
                    <option key={`${item.provider}/${item.id}`} value={`${item.provider}/${item.id}`}>
                      {item.name || item.id}
                    </option>
                  ))}
                </optgroup>
              ))}
            </select>
          </label>
          <label className="pi-field-label">
            <span>默认推理强度</span>
            <select
              aria-label="默认推理强度"
              value={currentThinking}
              onChange={(event) => savePatch({ defaultThinkingLevel: event.target.value })}
            >
              <option value="">默认（中）</option>
              {thinkingLevels.map((level) => (
                <option key={level} value={level}>
                  {thinkingLevelLabel(level)}
                </option>
              ))}
            </select>
          </label>
        </div>
        {error && <p className="pi-settings-error" role="alert">{error}</p>}
      </div>
    </div>
  );
}

function BuiltinGatewayEditor({
  client,
  provider,
  onSaved,
  onClose,
}: {
  client: ApplicationClient;
  provider: ModelProviderInfo;
  onSaved(): Promise<void>;
  onClose(): void;
}) {
  const isCustomBase =
    Boolean(provider.baseUrl) && provider.baseUrl !== (provider.defaultBaseUrl ?? "");
  const [baseUrl, setBaseUrl] = useState(isCustomBase ? provider.baseUrl ?? "" : "");
  const [wsMode, setWsMode] = useState<"default" | "true" | "false">(
    provider.supportsWebsockets === true
      ? "true"
      : provider.supportsWebsockets === false
        ? "false"
        : "default",
  );
  const [headers, setHeaders] = useState<HeaderPair[]>(() => recordToHeaderPairs(provider.headers));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const showWebsockets = provider.id === "openai" || provider.id === "azure-openai-responses" || provider.id === "openai-codex";

  const save = async (reset = false) => {
    if (!client.patchBuiltinProvider) return;
    setBusy(true);
    setError("");
    try {
      if (reset) {
        await client.patchBuiltinProvider(provider.id, {
          baseUrl: "",
          headers: {},
          headersSet: true,
          clearWebsockets: true,
        });
      } else {
        await client.patchBuiltinProvider(provider.id, {
          baseUrl: baseUrl.trim(),
          headers: headerPairsToRecord(headers) ?? {},
          headersSet: true,
          ...(wsMode === "default"
            ? { clearWebsockets: true }
            : { supportsWebsockets: wsMode === "true" }),
        });
      }
      await onSaved();
      onClose();
    } catch (cause) {
      setError(errorText(cause));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="pi-inline-subpanel">
      <div className="pi-inline-subpanel-header">
        <strong>网关与请求头覆盖</strong>
        <button type="button" className="pi-icon-button" aria-label="关闭网关配置" onClick={onClose}>
          <X size={14} />
        </button>
      </div>
      <div className="pi-settings-field-grid">
        <label className={showWebsockets ? "" : "pi-settings-field-wide"}>
          <span>自定义 API 地址</span>
          <input
            type="url"
            value={baseUrl}
            disabled={busy}
            placeholder={provider.defaultBaseUrl || "留空使用官方默认地址"}
            onChange={(e) => setBaseUrl(e.target.value)}
          />
        </label>
        {showWebsockets && (
          <label>
            <span>Responses WebSocket</span>
            <select
              value={wsMode}
              disabled={busy}
              onChange={(e) => setWsMode(e.target.value as "default" | "true" | "false")}
            >
              <option value="default">跟随内置默认</option>
              <option value="true">声明支持</option>
              <option value="false">强制关闭（仅 SSE）</option>
            </select>
          </label>
        )}
      </div>
      <div className="pi-kv-editor">
        <div className="pi-kv-header">
          <span>附加请求头</span>
          <button
            type="button"
            disabled={busy}
            onClick={() => setHeaders((cur) => [...cur, { key: "", value: "" }])}
          >
            <Plus size={13} /> 添加请求头
          </button>
        </div>
        {headers.map((pair, idx) => (
          <div className="pi-kv-row" key={idx}>
            <input
              placeholder="Header 名称"
              value={pair.key}
              disabled={busy}
              onChange={(e) =>
                setHeaders((cur) => cur.map((item, i) => (i === idx ? { ...item, key: e.target.value } : item)))
              }
            />
            <input
              placeholder="值（支持 ${ENV_VAR}）"
              value={pair.value}
              disabled={busy}
              onChange={(e) =>
                setHeaders((cur) => cur.map((item, i) => (i === idx ? { ...item, value: e.target.value } : item)))
              }
            />
            <button
              type="button"
              className="pi-icon-button"
              aria-label="删除请求头"
              disabled={busy}
              onClick={() => setHeaders((cur) => cur.filter((_, i) => i !== idx))}
            >
              <Trash2 size={14} />
            </button>
          </div>
        ))}
      </div>
      {error && <p className="pi-settings-error" role="alert">{error}</p>}
      <div className="pi-settings-actions pi-settings-save-actions">
        {(isCustomBase || (provider.headers && Object.keys(provider.headers).length > 0) || provider.supportsWebsockets !== undefined) && (
          <button type="button" disabled={busy} onClick={() => void save(true)}>
            <RotateCcw size={13} /> 恢复默认
          </button>
        )}
        <button type="button" disabled={busy} onClick={onClose}>
          取消
        </button>
        <button type="button" className="is-primary" disabled={busy} onClick={() => void save(false)}>
          {busy ? "正在保存…" : "保存"}
        </button>
      </div>
    </div>
  );
}

function BuiltinModelOverrideEditor({
  client,
  providerId,
  model,
  onSaved,
  onClose,
}: {
  client: ApplicationClient;
  providerId: string;
  model: ProviderModelInfo;
  onSaved(): Promise<void>;
  onClose(): void;
}) {
  const [contextWindow, setContextWindow] = useState(String(model.contextWindow || ""));
  const [maxTokens, setMaxTokens] = useState(String(model.maxTokens || ""));
  const [reasoning, setReasoning] = useState(model.reasoning);
  const [imageInput, setImageInput] = useState(model.imageInput);
  const [levels, setLevels] = useState<Partial<Record<ThinkingLevel, boolean>>>({});
  const [defaultThinkingLevel, setDefaultThinkingLevel] = useState(model.defaultThinkingLevel ?? "");
  const [costInput, setCostInput] = useState(model.cost?.input !== undefined ? String(model.cost.input) : "");
  const [costOutput, setCostOutput] = useState(model.cost?.output !== undefined ? String(model.cost.output) : "");
  const [costCacheRead, setCostCacheRead] = useState(
    model.cost?.cacheRead !== undefined ? String(model.cost.cacheRead) : "",
  );
  const [costCacheWrite, setCostCacheWrite] = useState(
    model.cost?.cacheWrite !== undefined ? String(model.cost.cacheWrite) : "",
  );
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const draftRow: ModelDraftRow = {
    model: {
      id: model.id,
      reasoning,
      thinkingLevelMap: model.thinkingLevelMap,
      defaultThinkingLevel: defaultThinkingLevel || undefined,
    },
    levels,
  };
  const resolvedDraft = resolveModelDraft(draftRow);
  const thinking = editorThinking(resolvedDraft);

  const save = async (reset = false) => {
    if (!client.writeModelOverride) return;
    setBusy(true);
    setError("");
    try {
      if (reset) {
        await client.writeModelOverride(providerId, model.id, null);
      } else {
        const cw = cleanOptionalNumber(contextWindow);
        const mt = cleanOptionalNumber(maxTokens);
        if (!cw || cw < 1 || !mt || mt < 1) {
          setError("上下文长度与最大输出必须为正整数");
          setBusy(false);
          return;
        }
        if (!thinking.level) {
          setError("请至少保留一个思考强度，或关闭支持推理");
          setBusy(false);
          return;
        }
        const cost = cleanCostRates({
          input: cleanOptionalNumber(costInput),
          output: cleanOptionalNumber(costOutput),
          cacheRead: cleanOptionalNumber(costCacheRead),
          cacheWrite: cleanOptionalNumber(costCacheWrite),
        });
        const overridePayload: ModelDefinition = {
          id: model.id,
          contextWindow: cw,
          maxTokens: mt,
          reasoning,
          input: imageInput ? ["text", "image"] : ["text"],
          ...(resolvedDraft.thinkingLevelMap ? { thinkingLevelMap: resolvedDraft.thinkingLevelMap } : {}),
          ...(thinking.level ? { defaultThinkingLevel: thinking.level } : {}),
          ...(cost ? { cost } : {}),
        };
        await client.writeModelOverride(providerId, model.id, overridePayload);
      }
      await onSaved();
      onClose();
    } catch (cause) {
      setError(errorText(cause));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="pi-inline-subpanel pi-model-override-panel">
      <div className="pi-inline-subpanel-header">
        <strong>参数覆写 · {model.name || model.id}</strong>
        <button type="button" className="pi-icon-button" aria-label="关闭参数覆写" onClick={onClose}>
          <X size={14} />
        </button>
      </div>
      <div className="pi-settings-field-grid">
        <label>
          <span>上下文长度</span>
          <input
            type="number"
            min="1"
            value={contextWindow}
            disabled={busy}
            onChange={(e) => setContextWindow(e.target.value)}
          />
        </label>
        <label>
          <span>最大输出</span>
          <input
            type="number"
            min="1"
            value={maxTokens}
            disabled={busy}
            onChange={(e) => setMaxTokens(e.target.value)}
          />
        </label>
        <label className="pi-settings-check">
          <Switch label="支持推理" checked={reasoning} onChange={setReasoning} />
          <span>支持推理</span>
        </label>
        <label className="pi-settings-check">
          <Switch label="支持图片" checked={imageInput} onChange={setImageInput} />
          <span>支持图片</span>
        </label>
      </div>
      <div className="pi-model-thinking-row">
        <div className="pi-model-levels" role="group" aria-label="可选思考强度">
          <span>可选思考强度</span>
          <div>
            {thinkingLevels.map((level) => {
              const checked = thinking.choices.includes(level);
              return (
                <button
                  key={level}
                  type="button"
                  aria-pressed={checked}
                  disabled={!reasoning || busy}
                  onClick={() => setLevels((cur) => ({ ...cur, [level]: !checked }))}
                >
                  {thinkingLevelLabel(level)}
                </button>
              );
            })}
          </div>
        </div>
        <label className="pi-model-default-thinking">
          <span>默认强度</span>
          <select
            value={thinking.level ?? ""}
            disabled={thinking.choices.length < 2 || busy}
            onChange={(e) => setDefaultThinkingLevel(e.target.value)}
          >
            {thinking.choices.map((level) => (
              <option key={level} value={level}>
                {thinkingLevelLabel(level)}
              </option>
            ))}
          </select>
        </label>
      </div>
      <div className="pi-settings-field-grid pi-cost-grid">
        <label>
          <span>输入单价 ($/1M)</span>
          <input type="number" min="0" step="any" value={costInput} disabled={busy} onChange={(e) => setCostInput(e.target.value)} />
        </label>
        <label>
          <span>输出单价 ($/1M)</span>
          <input type="number" min="0" step="any" value={costOutput} disabled={busy} onChange={(e) => setCostOutput(e.target.value)} />
        </label>
        <label>
          <span>缓存读 ($/1M)</span>
          <input type="number" min="0" step="any" value={costCacheRead} disabled={busy} onChange={(e) => setCostCacheRead(e.target.value)} />
        </label>
        <label>
          <span>缓存写 ($/1M)</span>
          <input type="number" min="0" step="any" value={costCacheWrite} disabled={busy} onChange={(e) => setCostCacheWrite(e.target.value)} />
        </label>
      </div>
      {error && <p className="pi-settings-error" role="alert">{error}</p>}
      <div className="pi-settings-actions pi-settings-save-actions">
        {model.overridden && (
          <button type="button" disabled={busy} onClick={() => void save(true)}>
            <RotateCcw size={13} /> 恢复内置默认
          </button>
        )}
        <button type="button" disabled={busy} onClick={onClose}>
          取消
        </button>
        <button type="button" className="is-primary" disabled={busy} onClick={() => void save(false)}>
          {busy ? "正在保存…" : "保存覆写"}
        </button>
      </div>
    </div>
  );
}

function OAuthLoginPanel({
  client,
  provider,
  onSuccess,
  onClose,
}: {
  client: ApplicationClient;
  provider: ModelProviderInfo;
  onSuccess(): Promise<void>;
  onClose(): void;
}) {
  const [session, setSession] = useState<OAuthLoginBegin | null>(null);
  const [code, setCode] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState("");
  const activeRef = useRef(true);
  const tokenRef = useRef("");

  useEffect(() => {
    activeRef.current = true;
    let cancelled = false;
    const runLoop = async () => {
      if (!client.beginProviderOAuth || !client.waitProviderOAuth) return;
      try {
        const started = await client.beginProviderOAuth(provider.id);
        if (cancelled) {
          void client.cancelProviderOAuth?.(provider.id, started.token);
          return;
        }
        tokenRef.current = started.token;
        setSession(started);
        window.open(started.url, "_blank", "noopener,noreferrer");
        while (!cancelled && activeRef.current) {
          const result = await client.waitProviderOAuth(provider.id, started.token);
          if (cancelled || !activeRef.current) return;
          if (result.status === "success") {
            tokenRef.current = "";
            await onSuccess();
            onClose();
            return;
          }
          if (result.status === "error") {
            tokenRef.current = "";
            setError(result.error || "授权未完成");
            return;
          }
        }
      } catch (cause) {
        if (!cancelled) setError(errorText(cause));
      }
    };
    void runLoop();
    return () => {
      cancelled = true;
      activeRef.current = false;
      if (tokenRef.current) {
        const tok = tokenRef.current;
        tokenRef.current = "";
        void client.cancelProviderOAuth?.(provider.id, tok);
      }
    };
  }, [client, provider.id, onSuccess, onClose]);

  const submitManual = async (event: FormEvent) => {
    event.preventDefault();
    if (!session || !code.trim() || !client.submitProviderOAuth) return;
    setSubmitting(true);
    setError("");
    try {
      await client.submitProviderOAuth(provider.id, session.token, code.trim());
      setCode("");
    } catch (cause) {
      setError(errorText(cause));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className="pi-inline-subpanel">
      <div className="pi-inline-subpanel-header">
        <strong>{provider.oauthName || provider.name} 账号授权</strong>
        <button type="button" className="pi-icon-button" aria-label="取消登录" onClick={onClose}>
          <X size={14} />
        </button>
      </div>
      {session ? (
        <>
          <div className="pi-oauth-status-row">
            <LoaderCircle className="pi-loading-spinner" size={15} />
            <span>正在等待浏览器完成登录授权…</span>
            <a href={session.url} target="_blank" rel="noopener noreferrer" className="pi-link-btn">
              <ExternalLink size={13} /> 打开授权页
            </a>
          </div>
          <form className="pi-settings-inline-form" onSubmit={(e) => void submitManual(e)}>
            <input
              type="text"
              value={code}
              disabled={submitting}
              placeholder="若回调未自动完成，在此粘贴完整重定向 URL 或授权码"
              onChange={(e) => setCode(e.target.value)}
            />
            <button type="submit" disabled={submitting || !code.trim()}>
              提交
            </button>
          </form>
        </>
      ) : !error ? (
        <div className="pi-oauth-status-row">
          <LoaderCircle className="pi-loading-spinner" size={15} />
          <span>正在初始化授权会话…</span>
        </div>
      ) : null}
      {error && <p className="pi-settings-error" role="alert">{error}</p>}
    </div>
  );
}

function countEnabledModels(items: ProviderModelInfo[]): number {
  let count = 0;
  for (const item of items) {
    if (item.enabled !== false && Boolean(item.enabled)) count += 1;
  }
  return count;
}

function ProviderDetails({
  client,
  cwd,
  provider,
  catalogRevision,
  onEdit,
  onRemoveCustom,
  onOnlyBuiltin,
  onOptimisticEnabledCount,
  onRevalidateParent,
}: {
  client: ApplicationClient;
  cwd: string;
  provider: ModelProviderInfo;
  catalogRevision: number;
  onEdit(): void;
  onRemoveCustom?(): void;
  onOnlyBuiltin?(): void;
  onOptimisticEnabledCount(enabledCount: number): void;
  onRevalidateParent(): Promise<void>;
}) {
  const [models, setModels] = useState<ProviderModelInfo[]>([]);
  const modelsRef = useRef<ProviderModelInfo[]>([]);
  const [hydratedIdentity, setHydratedIdentity] = useState("");
  const identity = `${cwd}\u0000${provider.id}`;
  const hydrated = hydratedIdentity === identity;
  const [error, setError] = useState("");
  const [search, setSearch] = useState("");
  const [filterMode, setFilterMode] = useState<"all" | "enabled">("all");
  const [key, setKey] = useState("");
  const [removingCredential, setRemovingCredential] = useState(false);
  const [showGateway, setShowGateway] = useState(false);
  const [showOAuth, setShowOAuth] = useState(false);
  const [editingModelId, setEditingModelId] = useState("");
  const [probes, setProbes] = useState<Record<string, { loading?: boolean; result?: ModelProbeResult }>>({});

  const applyModels = useCallback((next: ProviderModelInfo[]) => {
    modelsRef.current = next;
    setModels(next);
  }, []);

  const revalidateInPlace = useCallback(
    async (isCurrent: () => boolean) => {
      const [freshModels] = await Promise.all([
        client.providerModels(cwd, provider.id),
        onRevalidateParent(),
      ]);
      if (!isCurrent()) return;
      applyModels(freshModels);
      setHydratedIdentity(identity);
    },
    [applyModels, client, cwd, identity, onRevalidateParent, provider.id],
  );

  const mutations = useMutationCoordinator({
    revalidate: revalidateInPlace,
    onError: (cause) => setError(errorText(cause)),
  });

  useEffect(() => {
    let active = true;
    const isCurrent = mutations.beginRead();
    setError("");
    client
      .providerModels(cwd, provider.id)
      .then((loaded) => {
        if (!active || !isCurrent()) return;
        applyModels(loaded);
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
  }, [applyModels, catalogRevision, client, cwd, identity, mutations, provider.id]);

  const enabledCount = useMemo(() => countEnabledModels(models), [models]);

  const visible = useMemo(() => {
    const q = search.trim().toLocaleLowerCase();
    return models.filter((m) => {
      if (filterMode === "enabled" && !m.enabled) return false;
      if (!q) return true;
      return `${m.name} ${m.id}`.toLocaleLowerCase().includes(q);
    });
  }, [models, search, filterMode]);

  const savingKey = mutations.isPending("save-key");
  const removingCred = mutations.isPending("remove-cred");

  const submitKey = (event: FormEvent) => {
    event.preventDefault();
    const trimmed = key.trim();
    if (!trimmed) return;
    setError("");
    void mutations.enqueue(
      async () => {
        await client.setProviderAPIKey(provider.id, trimmed);
        setKey("");
      },
      { scope: "save-key" },
    );
  };

  const toggleSingleModel = (modelId: string, nextEnabled: boolean) => {
    if (!client.setProviderModelEnabled) return;
    setError("");
    const nextModels = modelsRef.current.map((m) =>
      m.id === modelId ? { ...m, enabled: nextEnabled } : m,
    );
    applyModels(nextModels);
    onOptimisticEnabledCount(countEnabledModels(nextModels));
    void mutations.enqueue(async () => {
      await client.setProviderModelEnabled!(provider.id, modelId, nextEnabled);
    });
  };

  const batchEnableVisible = () => {
    if (!client.setProviderEnabledModels) return;
    setError("");
    const visibleSet = new Set(visible.map((m) => m.id));
    const nextModels = modelsRef.current.map((m) =>
      visibleSet.has(m.id) ? { ...m, enabled: true } : m,
    );
    const nextIds = nextModels.filter((m) => m.enabled).map((m) => m.id);
    applyModels(nextModels);
    onOptimisticEnabledCount(nextIds.length);
    void mutations.enqueue(async () => {
      await client.setProviderEnabledModels!(provider.id, nextIds);
    });
  };

  const clearAllEnabled = () => {
    if (!client.setProviderEnabledModels) return;
    setError("");
    const nextModels = modelsRef.current.map((m) => ({ ...m, enabled: false }));
    applyModels(nextModels);
    onOptimisticEnabledCount(0);
    void mutations.enqueue(async () => {
      await client.setProviderEnabledModels!(provider.id, []);
    });
  };

  const probeSavedModel = async (modelId: string) => {
    if (!client.testModel) return;
    setProbes((cur) => ({ ...cur, [modelId]: { loading: true } }));
    try {
      const result = await client.testModel(provider.id, { saved: true }, { id: modelId });
      setProbes((cur) => ({ ...cur, [modelId]: { result } }));
    } catch (cause) {
      setProbes((cur) => ({
        ...cur,
        [modelId]: { result: { ok: false, error: errorText(cause) } },
      }));
    }
  };

  return (
    <div className="pi-provider-details">
      <div className="pi-settings-actions">
        {provider.supportsOAuth && client.beginProviderOAuth && (
          <button type="button" onClick={() => setShowOAuth((v) => !v)}>
            <KeyRound size={13} />
            {provider.credentialType === "oauth"
              ? `重新登录 ${provider.oauthName || "OAuth"}`
              : `${provider.oauthName || provider.name} 登录`}
          </button>
        )}
        {provider.builtin ? (
          <>
            {client.patchBuiltinProvider && (
              <button type="button" onClick={() => setShowGateway((v) => !v)}>
                <Globe size={13} /> 网关与请求头
              </button>
            )}
            {onOnlyBuiltin && (
              <button type="button" onClick={onOnlyBuiltin}>
                仅启用此内置渠道
              </button>
            )}
          </>
        ) : (
          <>
            <button type="button" onClick={onEdit}>
              <Pencil size={13} /> 编辑渠道与模型
            </button>
            {onRemoveCustom && (
              <button type="button" onClick={onRemoveCustom}>
                <Trash2 size={13} /> 移除渠道
              </button>
            )}
          </>
        )}
        {provider.credentialType && (
          <button type="button" disabled={removingCred} onClick={() => setRemovingCredential(true)}>
            移除{provider.credentialType === "oauth" ? "登录" : "密钥"}
          </button>
        )}
      </div>

      {removingCredential && (
        <InlineConfirmation
          message={`移除 ${provider.name} 的保存凭据？`}
          working={removingCred}
          onCancel={() => setRemovingCredential(false)}
          onConfirm={() =>
            void mutations.enqueue(
              async () => {
                await client.deleteProviderCredential(provider.id, provider.credentialType!);
                setRemovingCredential(false);
              },
              { scope: "remove-cred" },
            )
          }
        />
      )}

      {showOAuth && (
        <OAuthLoginPanel
          client={client}
          provider={provider}
          onClose={() => setShowOAuth(false)}
          onSuccess={async () => {
            await revalidateInPlace(() => true);
          }}
        />
      )}

      {showGateway && provider.builtin && (
        <BuiltinGatewayEditor
          client={client}
          provider={provider}
          onClose={() => setShowGateway(false)}
          onSaved={async () => {
            await revalidateInPlace(() => true);
          }}
        />
      )}

      {provider.supportsApiKey && (
        <form className="pi-settings-inline-form" onSubmit={submitKey}>
          <input
            type="password"
            aria-label={`${provider.name} API Key`}
            placeholder={provider.configured ? "输入新 API Key 替换现有凭据" : "填写 API Key"}
            value={key}
            disabled={savingKey}
            autoComplete="off"
            onChange={(event) => setKey(event.target.value)}
          />
          <button type="submit" disabled={savingKey || !key.trim()}>
            {savingKey ? "正在保存…" : "保存密钥"}
          </button>
        </form>
      )}

      <div className="pi-provider-models-bar">
        <div className="pi-settings-search">
          <Search size={15} />
          <input
            aria-label={`搜索 ${provider.name} 模型`}
            placeholder="搜索模型…"
            value={search}
            onChange={(event) => setSearch(event.target.value)}
          />
        </div>
        <div className="pi-segmented-pills" role="tablist" aria-label="模型筛选">
          <button
            type="button"
            role="tab"
            aria-selected={filterMode === "all"}
            className={filterMode === "all" ? "is-active" : ""}
            onClick={() => setFilterMode("all")}
          >
            全部 ({models.length})
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={filterMode === "enabled"}
            className={filterMode === "enabled" ? "is-active" : ""}
            onClick={() => setFilterMode("enabled")}
          >
            已启用 ({enabledCount})
          </button>
        </div>
        {client.setProviderEnabledModels && models.length > 0 && (
          <div className="pi-settings-actions">
            {visible.some((m) => !m.enabled) && (
              <button type="button" onClick={batchEnableVisible}>
                {search.trim() ? `启用筛选 (${visible.length})` : "全部启用"}
              </button>
            )}
            {enabledCount > 0 && (
              <button type="button" onClick={clearAllEnabled}>
                清空已启用
              </button>
            )}
          </div>
        )}
      </div>

      {error && <p className="pi-settings-error" role="alert">{error}</p>}

      {!hydrated ? (
        <LoaderCircle className="pi-loading-spinner" size={16} aria-label="加载模型" />
      ) : (
        <div className="pi-provider-models">
          {visible.map((model) => {
            const probe = probes[model.id];
            const priceText = formatPriceBadge(model.cost);
            const isEditingOverride = editingModelId === model.id;
            return (
              <div className="pi-provider-model-block" key={model.id}>
                <div className="pi-provider-model">
                  <span className="pi-settings-row-info">
                    <strong>
                      {model.name || model.id}
                      {model.overridden && <em className="pi-badge-tag">已覆写</em>}
                    </strong>
                    <small>
                      {[
                        model.id !== model.name ? model.id : "",
                        model.imageInput ? "视觉" : "",
                        model.reasoning ? "推理" : "",
                        numberText(model.contextWindow),
                        priceText,
                      ]
                        .filter(Boolean)
                        .join(" · ")}
                    </small>
                    {probe?.result && (
                      <small className={probe.result.ok ? "pi-probe-ok" : "pi-probe-err"}>
                        {probe.result.ok
                          ? `连通正常${probe.result.latencyMs ? ` (${probe.result.latencyMs} ms)` : ""}`
                          : `测试失败：${probe.result.error || "请求异常"}`}
                      </small>
                    )}
                  </span>
                  <div className="pi-settings-row-controls">
                    {client.testModel && provider.configured && (
                      <button
                        type="button"
                        className="pi-mini-action-btn"
                        disabled={Boolean(probe?.loading)}
                        title="测试模型连通性"
                        onClick={() => void probeSavedModel(model.id)}
                      >
                        {probe?.loading ? <LoaderCircle className="pi-loading-spinner" size={13} /> : <Play size={12} />}
                        <span>测试</span>
                      </button>
                    )}
                    {provider.builtin && client.writeModelOverride && (
                      <button
                        type="button"
                        className={`pi-mini-action-btn ${isEditingOverride ? "is-active" : ""}`}
                        title="覆写模型参数"
                        onClick={() => setEditingModelId(isEditingOverride ? "" : model.id)}
                      >
                        <SlidersHorizontal size={12} />
                        <span>参数</span>
                      </button>
                    )}
                    {client.setProviderModelEnabled && (
                      <Switch
                        label={`启用 ${model.name || model.id}`}
                        checked={Boolean(model.enabled)}
                        onChange={(next) => toggleSingleModel(model.id, next)}
                      />
                    )}
                  </div>
                </div>
                {isEditingOverride && provider.builtin && (
                  <BuiltinModelOverrideEditor
                    client={client}
                    providerId={provider.id}
                    model={model}
                    onClose={() => setEditingModelId("")}
                    onSaved={async () => {
                      await revalidateInPlace(() => true);
                    }}
                  />
                )}
              </div>
            );
          })}
          {!visible.length && (
            <p className="pi-settings-empty">
              {filterMode === "enabled"
                ? "当前渠道尚未启用模型，切换到「全部」勾选需要使用的模型。"
                : search.trim()
                  ? "没有匹配的模型"
                  : "暂无模型，可点击「编辑渠道与模型」添加。"}
            </p>
          )}
        </div>
      )}
    </div>
  );
}

function ProviderEditor({
  client,
  initialId,
  initial,
  existingIds,
  onSave,
  onCancel,
}: {
  client: ApplicationClient;
  initialId: string;
  initial: ModelProviderConfig;
  existingIds: string[];
  onSave(id: string, config: ModelProviderConfig): Promise<void>;
  onCancel(): void;
}) {
  const [id, setId] = useState(initialId);
  const [config, setConfig] = useState<ModelProviderConfig>(() => ({ ...initial, models: undefined }));
  const [headers, setHeaders] = useState<HeaderPair[]>(() => recordToHeaderPairs(initial.headers));
  const [rows, setRows] = useState<ModelDraftRow[]>(() =>
    (initial.models ?? []).map((model) => ({ model })),
  );
  const [matching, setMatching] = useState<number | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  // Multi-select discovery state (/v1/models)
  const [discovery, setDiscovery] = useState<DiscoveredModel[] | null>(null);
  const [discovering, setDiscovering] = useState(false);
  const [discoveryFilter, setDiscoveryFilter] = useState("");
  const [discoverySelected, setDiscoverySelected] = useState<Set<string>>(() => new Set());

  // Online models.dev catalog search modal/panel state
  const [catalogOpen, setCatalogOpen] = useState(false);
  const [catalogQuery, setCatalogQuery] = useState("");
  const [catalogSearching, setCatalogSearching] = useState(false);
  const [catalogResults, setCatalogResults] = useState<ModelCatalogEntry[]>([]);

  // Per-draft connectivity test state
  const [draftProbes, setDraftProbes] = useState<
    Record<number, { loading?: boolean; result?: ModelProbeResult }>
  >({});

  useBackNavigation(true, onCancel, 40);

  const drafts = rows.map((row) => {
    const request = modelPresetRequest(id, config, row.model, rows[0]?.model);
    const preset = currentPreset(row, request);
    const model = resolveModelDraft(row, preset);
    return { model, request, preset, thinking: editorThinking(model) };
  });

  const existingIdsInDraft = useMemo(
    () => new Set(drafts.map(({ model }) => model.id.trim()).filter(Boolean)),
    [drafts],
  );

  const updateRow = (index: number, change: (row: ModelDraftRow) => ModelDraftRow) =>
    setRows((current) => current.map((row, i) => (i === index ? change(row) : row)));

  const updateModel = (index: number, patch: Partial<ModelDefinition>) =>
    updateRow(index, (row) => ({
      ...row,
      match:
        patch.id !== undefined && patch.id.trim() !== row.model.id.trim() ? undefined : row.match,
      model: { ...row.model, ...patch },
    }));

  const matchPresetAndPrice = async (index: number, request: ModelPresetRequest) => {
    setMatching(index);
    setError("");
    try {
      let matchedPreset: DiscoveredModel | undefined;
      try {
        const matched = await matchModelPreset(client, request);
        matchedPreset = matched.preset;
        updateRow(index, (row) => ({ ...row, match: matched }));
      } catch {
        // Fallback to online catalog recommendation if not in local builtin snapshot.
      }
      if (client.queryModelCatalog) {
        const modelId = request.models[0]?.id ?? "";
        const online = await client.queryModelCatalog(modelId, id.trim(), config.baseUrl ?? "", 10);
        const rec = online.recommendation;
        if (rec.exactMatches > 0) {
          const patch: Partial<ModelDefinition> = {};
          const current = rows[index]?.model;
          if (!matchedPreset) {
            if (!current?.name && rec.preset.name) patch.name = rec.preset.name;
            if (current?.contextWindow === undefined && rec.preset.contextWindow)
              patch.contextWindow = rec.preset.contextWindow;
            if (current?.maxTokens === undefined && rec.preset.maxTokens)
              patch.maxTokens = rec.preset.maxTokens;
            if (current?.reasoning === undefined && rec.preset.reasoning !== undefined)
              patch.reasoning = rec.preset.reasoning;
            if (!current?.input && rec.preset.input?.length) patch.input = rec.preset.input;
          }
          if (!cleanCostRates(current?.cost) && rec.preset.cost) {
            patch.cost = rec.preset.cost;
          }
          if (Object.keys(patch).length > 0) updateModel(index, patch);
        }
      }
    } catch (cause) {
      setError(`补全模型参数失败：${errorText(cause)}`);
    } finally {
      setMatching(null);
    }
  };

  const field = (name: string, value: unknown) =>
    setConfig((current) => ({ ...current, [name]: value }));

  const updateCompat = (name: string, value: unknown) => {
    setConfig((current) => {
      const compat = { ...(current.compat ?? {}) };
      if (value === undefined || value === "") delete compat[name];
      else compat[name] = value;
      return {
        ...current,
        compat: Object.keys(compat).length > 0 ? compat : undefined,
      };
    });
  };

  const discover = async () => {
    setDiscovering(true);
    setError("");
    try {
      const res = await client.discoverModels(id.trim(), {
        ...config,
        headers: headerPairsToRecord(headers),
      });
      setDiscovery(res.models);
      setDiscoverySelected(new Set());
      setDiscoveryFilter("");
    } catch (cause) {
      setError(errorText(cause));
    } finally {
      setDiscovering(false);
    }
  };

  const filteredDiscovery = useMemo(() => {
    if (!discovery) return [];
    const q = discoveryFilter.trim().toLocaleLowerCase();
    if (!q) return discovery;
    return discovery.filter((m) => `${m.name ?? ""} ${m.id}`.toLocaleLowerCase().includes(q));
  }, [discovery, discoveryFilter]);

  const importSelectedDiscovery = () => {
    if (!discovery || discoverySelected.size === 0) return;
    const toAdd = discovery
      .filter((m) => discoverySelected.has(m.id) && !existingIdsInDraft.has(m.id))
      .map((m) => ({ model: modelFromService(m) }));
    if (toAdd.length > 0) {
      setRows((cur) => [...cur, ...toAdd]);
    }
    setDiscoverySelected(new Set());
  };

  const searchOnlineCatalog = async (event?: FormEvent) => {
    event?.preventDefault();
    if (!client.queryModelCatalog || !catalogQuery.trim()) return;
    setCatalogSearching(true);
    setError("");
    try {
      const res = await client.queryModelCatalog(
        catalogQuery.trim(),
        id.trim(),
        config.baseUrl ?? "",
        30,
      );
      setCatalogResults(res.models);
    } catch (cause) {
      setError(errorText(cause));
    } finally {
      setCatalogSearching(false);
    }
  };

  const addFromCatalogEntry = (entry: ModelCatalogEntry) => {
    if (existingIdsInDraft.has(entry.id)) return;
    const model: ModelDefinition = {
      id: entry.id,
      name: entry.name || undefined,
      ...(entry.contextWindow ? { contextWindow: entry.contextWindow } : {}),
      ...(entry.maxTokens ? { maxTokens: entry.maxTokens } : {}),
      ...(entry.reasoning !== undefined ? { reasoning: entry.reasoning } : {}),
      ...(entry.input?.length ? { input: entry.input } : {}),
      ...(cleanCostRates(entry.cost) ? { cost: entry.cost } : {}),
    };
    setRows((cur) => [...cur, { model }]);
  };

  const testDraftModel = async (index: number) => {
    if (!client.testModel) return;
    const item = drafts[index];
    if (!item || !item.model.id.trim()) return;
    const providerId = id.trim() || "draft-provider";
    setDraftProbes((cur) => ({ ...cur, [index]: { loading: true } }));
    try {
      const providerDraft: Record<string, unknown> = {
        ...config,
        api: config.api || "openai-completions",
        baseUrl: config.baseUrl?.trim() || undefined,
        apiKey: config.apiKey?.trim() || undefined,
        headers: headerPairsToRecord(headers),
      };
      const modelDraft: Record<string, unknown> = {
        ...item.model,
        id: item.model.id.trim(),
        name: item.model.name?.trim() || undefined,
        defaultThinkingLevel: item.thinking.level,
      };
      const result = await client.testModel(providerId, providerDraft, modelDraft);
      setDraftProbes((cur) => ({ ...cur, [index]: { result } }));
    } catch (cause) {
      setDraftProbes((cur) => ({
        ...cur,
        [index]: { result: { ok: false, error: errorText(cause) } },
      }));
    }
  };

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    setError("");
    const providerId = id.trim();
    if (!providerId || /[/\\\s]/.test(providerId)) {
      setError("渠道 ID 不能包含空格或斜线");
      return;
    }
    if (!initialId && existingIds.includes(providerId)) {
      setError("渠道 ID 已存在");
      return;
    }
    const ids = drafts.map(({ model }) => model.id.trim());
    if (ids.some((mid) => !mid) || new Set(ids).size !== ids.length) {
      setError("模型 ID 不能为空或重复");
      return;
    }
    if (drafts.some(({ thinking }) => !thinking.level)) {
      setError("请至少选择一个可选思考强度，或关闭支持推理");
      return;
    }
    setBusy(true);
    try {
      await onSave(providerId, {
        ...config,
        name: config.name?.trim() || undefined,
        api: config.api || (initialId ? undefined : "openai-completions"),
        apiKey: config.apiKey?.trim() || undefined,
        baseUrl: config.baseUrl?.trim() || undefined,
        headers: headerPairsToRecord(headers),
        models: drafts.map(({ model, thinking }) => ({
          ...model,
          id: model.id.trim(),
          name: model.name?.trim() || undefined,
          cost: cleanCostRates(model.cost),
          defaultThinkingLevel: thinking.level,
        })),
      });
    } catch (cause) {
      setError(errorText(cause));
    } finally {
      setBusy(false);
    }
  };

  const compat = config.compat ?? {};

  return (
    <form onSubmit={(event) => void submit(event)}>
      <fieldset className="pi-model-form" disabled={busy || matching !== null}>
        <div className="pi-settings-field-grid">
          <label>
            <span>渠道 ID</span>
            <input
              required
              value={id}
              disabled={Boolean(initialId)}
              onChange={(event) => setId(event.target.value)}
              placeholder="my-provider"
            />
          </label>
          <label>
            <span>显示名称</span>
            <input
              value={config.name ?? ""}
              onChange={(event) => field("name", event.target.value)}
              placeholder="可选"
            />
          </label>
          <label className="pi-settings-field-wide">
            <span>API 地址</span>
            <input
              required={!drafts.some(({ model }) => typeof model.baseUrl === "string")}
              type="url"
              value={config.baseUrl ?? ""}
              onChange={(event) => field("baseUrl", event.target.value)}
              placeholder="https://api.example.com/v1"
            />
          </label>
          <label>
            <span>接口协议</span>
            <select
              value={config.api ?? "openai-completions"}
              onChange={(event) => field("api", event.target.value)}
            >
              <option value="openai-completions">OpenAI Chat Completions</option>
              <option value="openai-responses">OpenAI Responses</option>
              <option value="anthropic-messages">Anthropic Messages</option>
              <option value="azure-openai-responses">Azure OpenAI Responses</option>
              {config.api &&
                ![
                  "openai-completions",
                  "openai-responses",
                  "anthropic-messages",
                  "azure-openai-responses",
                ].includes(config.api) && <option value={config.api}>{config.api}</option>}
            </select>
          </label>
          <label>
            <span>API Key</span>
            <input
              type="password"
              autoComplete="off"
              value={config.apiKey ?? ""}
              onChange={(event) => field("apiKey", event.target.value)}
              placeholder="支持直接填写或 ${ENV_VAR}"
            />
          </label>
        </div>

        <details className="pi-clean-details">
          <summary>请求头与协议兼容项</summary>
          <div className="pi-clean-details-body">
            <div className="pi-settings-field-grid">
              <label>
                <span>Max Tokens 字段（Chat Completions）</span>
                <select
                  value={typeof compat.maxTokensField === "string" ? compat.maxTokensField : ""}
                  onChange={(e) => updateCompat("maxTokensField", e.target.value || undefined)}
                >
                  <option value="">默认自动</option>
                  <option value="max_completion_tokens">max_completion_tokens</option>
                  <option value="max_tokens">max_tokens</option>
                </select>
              </label>
              <label>
                <span>思考格式（Thinking Format）</span>
                <select
                  value={typeof compat.thinkingFormat === "string" ? compat.thinkingFormat : ""}
                  onChange={(e) => updateCompat("thinkingFormat", e.target.value || undefined)}
                >
                  <option value="">默认自动</option>
                  <option value="openai">openai (reasoning_effort)</option>
                  <option value="deepseek">deepseek</option>
                  <option value="openrouter">openrouter</option>
                  <option value="qwen">qwen</option>
                  <option value="zai">zai</option>
                  <option value="together">together</option>
                </select>
              </label>
              <label>
                <span>WebSocket 能力声明</span>
                <select
                  value={
                    compat.supportsWebsockets === true
                      ? "true"
                      : compat.supportsWebsockets === false
                        ? "false"
                        : ""
                  }
                  onChange={(e) =>
                    updateCompat(
                      "supportsWebsockets",
                      e.target.value === "" ? undefined : e.target.value === "true",
                    )
                  }
                >
                  <option value="">未声明</option>
                  <option value="true">支持 WebSocket</option>
                  <option value="false">不支持（仅 SSE）</option>
                </select>
              </label>
              <label>
                <span>Authorization 请求头</span>
                <select
                  value={
                    config.authHeader === true
                      ? "true"
                      : config.authHeader === false
                        ? "false"
                        : ""
                  }
                  onChange={(e) =>
                    field(
                      "authHeader",
                      e.target.value === "" ? undefined : e.target.value === "true",
                    )
                  }
                >
                  <option value="">协议默认</option>
                  <option value="true">始终附带 Bearer</option>
                  <option value="false">不自动附带</option>
                </select>
              </label>
            </div>
            <div className="pi-kv-editor">
              <div className="pi-kv-header">
                <span>自定义请求头</span>
                <button
                  type="button"
                  onClick={() => setHeaders((cur) => [...cur, { key: "", value: "" }])}
                >
                  <Plus size={13} /> 添加请求头
                </button>
              </div>
              {headers.map((pair, idx) => (
                <div className="pi-kv-row" key={idx}>
                  <input
                    placeholder="Header 名称"
                    value={pair.key}
                    onChange={(e) =>
                      setHeaders((cur) =>
                        cur.map((item, i) => (i === idx ? { ...item, key: e.target.value } : item)),
                      )
                    }
                  />
                  <input
                    placeholder="值"
                    value={pair.value}
                    onChange={(e) =>
                      setHeaders((cur) =>
                        cur.map((item, i) =>
                          i === idx ? { ...item, value: e.target.value } : item,
                        ),
                      )
                    }
                  />
                  <button
                    type="button"
                    className="pi-icon-button"
                    aria-label="删除请求头"
                    onClick={() => setHeaders((cur) => cur.filter((_, i) => i !== idx))}
                  >
                    <Trash2 size={14} />
                  </button>
                </div>
              ))}
            </div>
          </div>
        </details>

        <div className="pi-settings-section-title">
          <h2>模型 ({drafts.length})</h2>
          <div className="pi-settings-actions">
            <button
              type="button"
              disabled={busy || discovering || !id.trim() || !config.baseUrl?.trim()}
              onClick={() => void discover()}
            >
              {discovering ? "正在获取…" : "从服务获取"}
            </button>
            {client.queryModelCatalog && (
              <button type="button" disabled={busy} onClick={() => setCatalogOpen((v) => !v)}>
                models.dev 检索
              </button>
            )}
            <button
              type="button"
              disabled={busy}
              onClick={() => setRows((current) => [...current, { model: { id: "" } }])}
            >
              <Plus size={14} /> 手动添加
            </button>
          </div>
        </div>

        {discovery !== null && (
          <div className="pi-inline-subpanel">
            <div className="pi-inline-subpanel-header">
              <strong>服务端返回模型 ({discovery.length})</strong>
              <button
                type="button"
                className="pi-icon-button"
                aria-label="关闭导入列表"
                onClick={() => setDiscovery(null)}
              >
                <X size={14} />
              </button>
            </div>
            <div className="pi-provider-models-bar">
              <div className="pi-settings-search">
                <Search size={14} />
                <input
                  placeholder="筛选需要导入的模型…"
                  value={discoveryFilter}
                  onChange={(e) => setDiscoveryFilter(e.target.value)}
                />
              </div>
              <div className="pi-settings-actions">
                <button
                  type="button"
                  onClick={() => {
                    const next = new Set(discoverySelected);
                    for (const item of filteredDiscovery) {
                      if (!existingIdsInDraft.has(item.id)) next.add(item.id);
                    }
                    setDiscoverySelected(next);
                  }}
                >
                  全选筛选
                </button>
                {discoverySelected.size > 0 && (
                  <button type="button" onClick={() => setDiscoverySelected(new Set())}>
                    清空选择
                  </button>
                )}
                <button
                  type="button"
                  className="is-primary"
                  disabled={discoverySelected.size === 0}
                  onClick={importSelectedDiscovery}
                >
                  导入已选 ({discoverySelected.size})
                </button>
              </div>
            </div>
            <div className="pi-discovery-checklist">
              {filteredDiscovery.map((item) => {
                const added = existingIdsInDraft.has(item.id);
                const checked = added || discoverySelected.has(item.id);
                return (
                  <label key={item.id} className={`pi-discovery-check-row ${added ? "is-added" : ""}`}>
                    <input
                      type="checkbox"
                      checked={checked}
                      disabled={added}
                      onChange={(e) => {
                        setDiscoverySelected((cur) => {
                          const next = new Set(cur);
                          if (e.target.checked) next.add(item.id);
                          else next.delete(item.id);
                          return next;
                        });
                      }}
                    />
                    <span>
                      <strong>{item.name || item.id}</strong>
                      {item.name && item.name !== item.id && <small>{item.id}</small>}
                    </span>
                    {added && <small className="pi-added-tag">已添加</small>}
                  </label>
                );
              })}
              {filteredDiscovery.length === 0 && <p className="pi-settings-empty">无匹配模型</p>}
            </div>
          </div>
        )}

        {catalogOpen && client.queryModelCatalog && (
          <div className="pi-inline-subpanel">
            <div className="pi-inline-subpanel-header">
              <strong>从 models.dev 目录检索添加</strong>
              <button
                type="button"
                className="pi-icon-button"
                aria-label="关闭目录检索"
                onClick={() => setCatalogOpen(false)}
              >
                <X size={14} />
              </button>
            </div>
            <div className="pi-settings-inline-form">
              <input
                placeholder="输入模型名称或 ID（如 claude-sonnet、deepseek-v3、qwen3）"
                value={catalogQuery}
                onChange={(e) => setCatalogQuery(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    void searchOnlineCatalog();
                  }
                }}
              />
              <button
                type="button"
                disabled={catalogSearching || !catalogQuery.trim()}
                onClick={() => void searchOnlineCatalog()}
              >
                {catalogSearching ? "检索中…" : "搜索"}
              </button>
            </div>
            {catalogResults.length > 0 && (
              <div className="pi-discovery-checklist">
                {catalogResults.map((entry) => {
                  const added = existingIdsInDraft.has(entry.id);
                  return (
                    <div className="pi-catalog-result-row" key={entry.key}>
                      <span>
                        <strong>{entry.name}</strong>
                        <small>
                          {[
                            `${entry.providerName} (${entry.id})`,
                            entry.contextWindow ? numberText(entry.contextWindow) : "",
                            entry.reasoning ? "推理" : "",
                            formatPriceBadge(entry.cost),
                          ]
                            .filter(Boolean)
                            .join(" · ")}
                        </small>
                      </span>
                      <button
                        type="button"
                        disabled={added}
                        onClick={() => addFromCatalogEntry(entry)}
                      >
                        {added ? <><Check size={13} /> 已添加</> : <><Plus size={13} /> 添加</>}
                      </button>
                    </div>
                  );
                })}
              </div>
            )}
          </div>
        )}

        <div className="pi-model-editor-list">
          {drafts.map(({ model, request, preset, thinking }, index) => {
            const probe = draftProbes[index];
            const modelEnabled = model.enabled !== false;
            return (
              <div className="pi-model-editor-item" key={index}>
                <div className="pi-model-editor-heading">
                  <label>
                    <span>模型 ID</span>
                    <input
                      required
                      value={model.id}
                      onChange={(event) => updateModel(index, { id: event.target.value })}
                    />
                  </label>
                  <label>
                    <span>显示名称</span>
                    <input
                      value={model.name ?? ""}
                      onChange={(event) => updateModel(index, { name: event.target.value })}
                    />
                  </label>
                  <div className="pi-model-editor-top-actions">
                    <Switch
                      label={`启用模型 ${model.id || index + 1}`}
                      checked={modelEnabled}
                      onChange={(next) => updateModel(index, { enabled: next ? undefined : false })}
                    />
                    <button
                      className="pi-icon-button"
                      type="button"
                      aria-label={`移除模型 ${model.id || index + 1}`}
                      onClick={() => setRows((current) => current.filter((_, i) => i !== index))}
                    >
                      <Trash2 size={15} />
                    </button>
                  </div>
                </div>

                <div className="pi-model-parameter-title">
                  <strong>能力与参数</strong>
                  <div className="pi-settings-actions">
                    {preset && (
                      <small role="status">
                        {preset.reasoning !== undefined ? "已补全预设" : "无精确内置预设"}
                      </small>
                    )}
                    <button
                      type="button"
                      disabled={!model.id.trim()}
                      onClick={() => void matchPresetAndPrice(index, request)}
                    >
                      {matching === index ? "正在补全…" : "自动补全参数与单价"}
                    </button>
                    {client.testModel && (
                      <button
                        type="button"
                        disabled={!model.id.trim() || Boolean(probe?.loading)}
                        onClick={() => void testDraftModel(index)}
                      >
                        {probe?.loading ? "正在测试…" : "测试连接"}
                      </button>
                    )}
                  </div>
                </div>

                {probe?.result && (
                  <p
                    className={probe.result.ok ? "pi-probe-banner is-ok" : "pi-probe-banner is-err"}
                    role="status"
                  >
                    {probe.result.ok
                      ? `连接成功${probe.result.latencyMs ? ` (${probe.result.latencyMs} ms)` : ""}${probe.result.responseText ? ` · 响应: ${probe.result.responseText}` : ""}`
                      : `测试失败：${probe.result.error || "连接异常"}`}
                  </p>
                )}

                <div className="pi-settings-field-grid">
                  <label>
                    <span>上下文长度</span>
                    <input
                      type="number"
                      min="1"
                      placeholder="128000"
                      value={model.contextWindow ?? ""}
                      onChange={(event) =>
                        updateModel(index, {
                          contextWindow: event.target.value ? Number(event.target.value) : undefined,
                        })
                      }
                    />
                  </label>
                  <label>
                    <span>最大输出</span>
                    <input
                      type="number"
                      min="1"
                      placeholder="16384"
                      value={model.maxTokens ?? ""}
                      onChange={(event) =>
                        updateModel(index, {
                          maxTokens: event.target.value ? Number(event.target.value) : undefined,
                        })
                      }
                    />
                  </label>
                  <label className="pi-settings-check">
                    <Switch
                      label="支持推理"
                      checked={Boolean(model.reasoning)}
                      onChange={(reasoning) => updateModel(index, { reasoning })}
                    />
                    <span>支持推理</span>
                  </label>
                  <label className="pi-settings-check">
                    <Switch
                      label="支持图片"
                      checked={model.input?.includes("image") ?? false}
                      onChange={(enabled) =>
                        updateModel(index, { input: enabled ? ["text", "image"] : ["text"] })
                      }
                    />
                    <span>支持图片</span>
                  </label>
                </div>

                <div className="pi-model-thinking-row">
                  <div className="pi-model-levels" role="group" aria-label="可选思考强度">
                    <span>可选思考强度</span>
                    <div>
                      {thinkingLevels.map((level) => {
                        const checked = thinking.choices.includes(level);
                        return (
                          <button
                            key={level}
                            type="button"
                            aria-pressed={checked}
                            disabled={!model.reasoning}
                            title={level}
                            onClick={() =>
                              updateRow(index, (row) => ({
                                ...row,
                                levels: { ...row.levels, [level]: !checked },
                              }))
                            }
                          >
                            {thinkingLevelLabel(level)}
                          </button>
                        );
                      })}
                    </div>
                  </div>
                  <label className="pi-model-default-thinking">
                    <span>默认强度</span>
                    <select
                      value={thinking.level ?? ""}
                      disabled={thinking.choices.length < 2}
                      onChange={(event) =>
                        updateModel(index, { defaultThinkingLevel: event.target.value })
                      }
                    >
                      {thinking.choices.map((level) => (
                        <option key={level} value={level}>
                          {thinkingLevelLabel(level)}
                        </option>
                      ))}
                    </select>
                  </label>
                </div>

                <details className="pi-clean-details pi-model-price-details">
                  <summary>
                    计费单价{formatPriceBadge(model.cost) ? ` (${formatPriceBadge(model.cost)} / 1M)` : "（可选）"}
                  </summary>
                  <div className="pi-clean-details-body pi-settings-field-grid pi-cost-grid">
                    <label>
                      <span>输入 ($/1M)</span>
                      <input
                        type="number"
                        min="0"
                        step="any"
                        placeholder="0"
                        value={model.cost?.input ?? ""}
                        onChange={(e) =>
                          updateModel(index, {
                            cost: { ...model.cost, input: cleanOptionalNumber(e.target.value) },
                          })
                        }
                      />
                    </label>
                    <label>
                      <span>输出 ($/1M)</span>
                      <input
                        type="number"
                        min="0"
                        step="any"
                        placeholder="0"
                        value={model.cost?.output ?? ""}
                        onChange={(e) =>
                          updateModel(index, {
                            cost: { ...model.cost, output: cleanOptionalNumber(e.target.value) },
                          })
                        }
                      />
                    </label>
                    <label>
                      <span>缓存读 ($/1M)</span>
                      <input
                        type="number"
                        min="0"
                        step="any"
                        placeholder="0"
                        value={model.cost?.cacheRead ?? ""}
                        onChange={(e) =>
                          updateModel(index, {
                            cost: { ...model.cost, cacheRead: cleanOptionalNumber(e.target.value) },
                          })
                        }
                      />
                    </label>
                    <label>
                      <span>缓存写 ($/1M)</span>
                      <input
                        type="number"
                        min="0"
                        step="any"
                        placeholder="0"
                        value={model.cost?.cacheWrite ?? ""}
                        onChange={(e) =>
                          updateModel(index, {
                            cost: { ...model.cost, cacheWrite: cleanOptionalNumber(e.target.value) },
                          })
                        }
                      />
                    </label>
                  </div>
                </details>
              </div>
            );
          })}
          {drafts.length === 0 && (
            <p className="pi-settings-empty">暂未添加模型，可从服务批量导入或手动添加。</p>
          )}
        </div>

        {error && <p className="pi-settings-error" role="alert">{error}</p>}
        <div className="pi-settings-actions pi-settings-save-actions">
          <button type="button" disabled={busy} onClick={onCancel}>
            取消
          </button>
          <button className="is-primary" type="submit" disabled={busy || discovering}>
            {busy ? "正在保存…" : "保存渠道"}
          </button>
        </div>
      </fieldset>
    </form>
  );
}

export function ModelManagement({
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
  const [providers, setProviders] = useState<ModelProviderInfo[]>([]);
  const providersRef = useRef<ModelProviderInfo[]>([]);
  const [hydratedCwd, setHydratedCwd] = useState<string | null>(null);
  const hydrated = hydratedCwd === cwd;
  const [syncResult, setSyncResult] = useState<ModelSyncResult | null>(null);
  const [refreshToken, setRefreshToken] = useState(0);
  const [catalogRevision, setCatalogRevision] = useState(0);
  const [error, setError] = useState("");
  const [search, setSearch] = useState("");
  const [expanded, setExpanded] = useState("");
  const [removing, setRemoving] = useState("");
  const [editor, setEditor] = useState<{ id: string; config: ModelProviderConfig } | null>(null);

  const applyProviders = useCallback((next: ModelProviderInfo[]) => {
    providersRef.current = next;
    setProviders(next);
  }, []);

  const revalidateProviders = useCallback(
    async (isCurrent: () => boolean) => {
      const fresh = await client.modelProviders(cwd);
      if (!isCurrent()) return;
      applyProviders(fresh);
      setHydratedCwd(cwd);
      setRefreshToken((v) => v + 1);
      onChanged?.();
    },
    [applyProviders, client, cwd, onChanged],
  );

  const mutations = useMutationCoordinator({
    revalidate: revalidateProviders,
    onError: (cause) => setError(errorText(cause)),
  });

  useEffect(() => {
    let current = true;
    const isCurrent = mutations.beginRead();
    void client
      .modelProviders(cwd)
      .then((value) => {
        if (!current || !isCurrent()) return;
        applyProviders(value);
        setHydratedCwd(cwd);
      })
      .catch((cause) => {
        if (!current) return;
        setError(errorText(cause));
        setHydratedCwd(cwd);
      });
    return () => {
      current = false;
    };
  }, [applyProviders, client, cwd, mutations]);

  const syncing = mutations.isPending("sync");

  const sync = () => {
    setError("");
    setSyncResult(null);
    void mutations.enqueue(
      async () => {
        const res = await client.syncBuiltinModels();
        setSyncResult(res);
        setCatalogRevision((v) => v + 1);
      },
      { scope: "sync" },
    );
  };

  const edit = async (providerId: string) => {
    setError("");
    try {
      const document = await client.readModelsConfig();
      setEditor({ id: providerId, config: document.providers[providerId] ?? {} });
    } catch (cause) {
      setError(errorText(cause));
    }
  };

  const toggleProvider = (provider: ModelProviderInfo, nextEnabled: boolean) => {
    setError("");
    const nextList = providersRef.current.map((p) =>
      p.id === provider.id ? { ...p, enabled: nextEnabled } : p,
    );
    applyProviders(nextList);
    void mutations.enqueue(async () => {
      if (client.setProviderEnabled) {
        await client.setProviderEnabled(provider.id, nextEnabled);
      } else {
        await client.setBuiltinProviderEnabled(provider.id, nextEnabled);
      }
    });
  };

  const setOnlyBuiltinProvider = (providerId: string) => {
    setError("");
    const nextList = providersRef.current.map((p) =>
      p.builtin ? { ...p, enabled: p.id === providerId } : p,
    );
    applyProviders(nextList);
    void mutations.enqueue(async () => {
      await client.setBuiltinProviderEnabled(providerId, true, true);
    });
  };

  const updateOptimisticEnabledCount = useCallback(
    (providerId: string, count: number) => {
      const nextList = providersRef.current.map((p) =>
        p.id === providerId ? { ...p, enabledModelCount: count } : p,
      );
      applyProviders(nextList);
    },
    [applyProviders],
  );

  const revalidateFromChild = useCallback(async () => {
    const isCurrent = mutations.beginRead();
    const fresh = await client.modelProviders(cwd);
    if (isCurrent()) {
      applyProviders(fresh);
    }
    setRefreshToken((v) => v + 1);
    onChanged?.();
  }, [applyProviders, client, cwd, mutations, onChanged]);

  const query = search.trim().toLocaleLowerCase();
  const visible = providers.filter((provider) =>
    `${provider.id} ${provider.name}`.toLocaleLowerCase().includes(query),
  );

  const providerSubtitle = (provider: ModelProviderInfo): string => {
    const stateLabel = provider.enabled ? "" : "渠道已停用";
    const authLabel =
      provider.credentialType === "oauth" && provider.configured
        ? "已登录"
        : provider.configured
          ? "已配置"
          : "未配置";
    const enabledCount = provider.enabledModelCount ?? 0;
    const countLabel =
      enabledCount > 0
        ? `已启用 ${enabledCount} / ${provider.modelCount}`
        : `未启用模型 · 共 ${provider.modelCount} 个`;
    const customBase =
      provider.builtin && provider.baseUrl && provider.baseUrl !== (provider.defaultBaseUrl ?? "")
        ? "自定义网关"
        : "";
    return [stateLabel, authLabel, countLabel, customBase].filter(Boolean).join(" · ");
  };

  return (
    <>
      <h1>模型</h1>
      <section className="pi-settings-content-section pi-settings-fields pi-model-management">
        {editor ? (
          <>
            <div className="pi-settings-section-title">
              <button className="pi-settings-back-link" type="button" onClick={() => setEditor(null)}>
                <ArrowLeft size={16} />
                {editor.id ? "编辑自定义渠道" : "添加自定义渠道"}
              </button>
            </div>
            <ProviderEditor
              key={editor.id}
              client={client}
              initialId={editor.id}
              initial={editor.config}
              existingIds={providers.map((provider) => provider.id)}
              onCancel={() => setEditor(null)}
              onSave={async (providerId, nextConfig) => {
                await client.writeModelProvider(providerId, nextConfig);
                setEditor(null);
                setExpanded(providerId);
                setCatalogRevision((v) => v + 1);
                await revalidateProviders(() => true);
              }}
            />
          </>
        ) : (
          <>
            <DefaultModelCard
              client={client}
              cwd={cwd}
              environmentId={environmentId}
              refreshToken={refreshToken}
              onChanged={onChanged}
            />

            <div className="pi-settings-toolbar">
              <div className="pi-settings-search">
                <Search size={15} />
                <input
                  aria-label="搜索渠道"
                  placeholder="搜索渠道"
                  value={search}
                  onChange={(event) => setSearch(event.target.value)}
                />
              </div>
              <button
                className="pi-settings-button"
                type="button"
                disabled={syncing}
                onClick={() =>
                  setEditor({ id: "", config: { api: "openai-completions", models: [] } })
                }
              >
                <Plus size={15} />
                添加渠道
              </button>
            </div>

            {error && <p className="pi-settings-error" role="alert">{error}</p>}

            {!hydrated ? (
              <LoaderCircle className="pi-loading-spinner" size={18} aria-label="加载渠道" />
            ) : (
              [true, false].map((builtin) => {
                const group = visible.filter((provider) => provider.builtin === builtin);
                if (!group.length && (!builtin || query)) return null;
                return (
                  <div className="pi-settings-group" key={String(builtin)}>
                    <div className="pi-settings-section-title">
                      <h2>{builtin ? "内置渠道" : "自定义渠道"}</h2>
                      {builtin && (
                        <div className="pi-settings-actions">
                          <button
                            type="button"
                            disabled={syncing}
                            onClick={sync}
                            title="从 models.dev 同步内置模型基线"
                          >
                            <RefreshCw size={14} aria-hidden="true" />
                            {syncing ? "正在同步…" : "同步模型"}
                          </button>
                        </div>
                      )}
                    </div>
                    {builtin && syncResult && (
                      <div className="pi-settings-footnote pi-model-sync-result">
                        <div role="status">
                          {syncResult.published ? "内置模型已更新。" : "内置模型已是最新。"}
                          {syncResult.fullOutputPath && (
                            <div>
                              完整记录：<code>{syncResult.fullOutputPath}</code>
                            </div>
                          )}
                        </div>
                        {syncResult.published && (
                          <details>
                            <summary>查看变更</summary>
                            <div className="pi-output-viewport">
                              <pre className="pi-output-text">{syncResult.summary}</pre>
                            </div>
                          </details>
                        )}
                      </div>
                    )}
                    {group.length > 0 && (
                      <div className="pi-settings-card">
                        {group.map((provider) => {
                          const removingThis = mutations.isPending(`remove:${provider.id}`);
                          return (
                            <div className="pi-model-provider" key={provider.id}>
                              <div className="pi-model-provider-row">
                                <button
                                  className="pi-model-provider-title"
                                  type="button"
                                  aria-expanded={expanded === provider.id}
                                  onClick={() => {
                                    setExpanded((current) =>
                                      current === provider.id ? "" : provider.id,
                                    );
                                    setRemoving("");
                                  }}
                                >
                                  {expanded === provider.id ? (
                                    <ChevronDown size={15} />
                                  ) : (
                                    <ChevronRight size={15} />
                                  )}
                                  <span>
                                    <strong>{provider.name || provider.id}</strong>
                                    <small>{providerSubtitle(provider)}</small>
                                  </span>
                                </button>
                                <div className="pi-provider-row-controls">
                                  {!builtin && (
                                    <button
                                      className="pi-icon-button"
                                      type="button"
                                      aria-label={`移除渠道 ${provider.name || provider.id}`}
                                      disabled={removingThis}
                                      onClick={() => setRemoving(provider.id)}
                                    >
                                      <Trash2 size={15} />
                                    </button>
                                  )}
                                  <Switch
                                    label={`启用 ${provider.name || provider.id}`}
                                    checked={provider.enabled}
                                    disabled={removingThis}
                                    onChange={(next) => toggleProvider(provider, next)}
                                  />
                                </div>
                              </div>
                              {removing === provider.id && (
                                <InlineConfirmation
                                  className="pi-settings-remove-confirm"
                                  message={`移除自定义渠道 ${provider.name || provider.id}？`}
                                  working={removingThis}
                                  onCancel={() => setRemoving("")}
                                  onConfirm={() =>
                                    void mutations.enqueue(
                                      async () => {
                                        await client.writeModelProvider(provider.id, null);
                                        if (expanded === provider.id) setExpanded("");
                                        setRemoving("");
                                      },
                                      { scope: `remove:${provider.id}` },
                                    )
                                  }
                                />
                              )}
                              {expanded === provider.id && (
                                <ProviderDetails
                                  client={client}
                                  cwd={cwd}
                                  provider={provider}
                                  catalogRevision={catalogRevision}
                                  onEdit={() => void edit(provider.id)}
                                  onRemoveCustom={!builtin ? () => setRemoving(provider.id) : undefined}
                                  onOnlyBuiltin={
                                    builtin ? () => setOnlyBuiltinProvider(provider.id) : undefined
                                  }
                                  onOptimisticEnabledCount={(count) =>
                                    updateOptimisticEnabledCount(provider.id, count)
                                  }
                                  onRevalidateParent={revalidateFromChild}
                                />
                              )}
                            </div>
                          );
                        })}
                      </div>
                    )}
                  </div>
                );
              })
            )}
            {hydrated && !error && !visible.length && (
              <p className="pi-settings-empty">没有匹配的渠道</p>
            )}
          </>
        )}
      </section>
    </>
  );
}

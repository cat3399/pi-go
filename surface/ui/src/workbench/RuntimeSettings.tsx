import { useCallback, useEffect, useRef, useState } from "react";
import { Clock3, CornerDownRight, LoaderCircle, RotateCcw, ShieldAlert } from "lucide-react";
import type {
  ApplicationClient,
  RuntimeSettingsScope,
  RuntimeSettingsSnapshot,
  RuntimeSettingsView,
} from "../contracts";
import type { StreamingInputBehavior } from "../streaming-input-behavior";
import { Switch } from "../primitives/Switch";

const errorText = (error: unknown) => (error instanceof Error ? error.message : String(error));

function parseUint(raw: string): number | undefined {
  const trimmed = raw.trim();
  if (!trimmed) return undefined;
  const n = Number(trimmed);
  if (!Number.isFinite(n) || n < 0) return undefined;
  return Math.floor(n);
}

export function RuntimeSettings({
  client,
  cwd,
  environmentId,
  streamingInputBehavior,
  onStreamingInputBehaviorChange,
  onSettingsSaved,
}: {
  client: ApplicationClient;
  cwd: string;
  environmentId?: string;
  streamingInputBehavior: StreamingInputBehavior;
  onStreamingInputBehaviorChange(value: StreamingInputBehavior): void;
  onSettingsSaved?(): void;
}) {
  const [snapshot, setSnapshot] = useState<RuntimeSettingsSnapshot | null>(null);
  const [scope, setScope] = useState<RuntimeSettingsScope>("global");
  const scopeRef = useRef<RuntimeSettingsScope>("global");
  scopeRef.current = scope;
  const [draft, setDraft] = useState<RuntimeSettingsView>({});
  const [hydratedIdentity, setHydratedIdentity] = useState<string | null>(null);
  const identity = `${cwd}\u0000${environmentId ?? ""}`;
  const hydrated = hydratedIdentity === identity;
  const [saving, setSaving] = useState(false);
  const [trusting, setTrusting] = useState(false);
  const [dirty, setDirty] = useState(false);
  const [status, setStatus] = useState("");
  const [error, setError] = useState("");

  const fetchSnapshot = useCallback(async () => {
    if (!client.runtimeSettings) {
      setHydratedIdentity(identity);
      return null;
    }
    const loaded = await client.runtimeSettings(cwd, environmentId);
    setSnapshot(loaded);
    setDraft(scopeRef.current === "project" ? loaded.project : loaded.global);
    setDirty(false);
    setHydratedIdentity(identity);
    return loaded;
  }, [client, cwd, environmentId, identity]);

  useEffect(() => {
    let active = true;
    setError("");
    fetchSnapshot().catch((cause) => {
      if (active) {
        setError(errorText(cause));
        setHydratedIdentity(identity);
      }
    });
    return () => {
      active = false;
    };
  }, [fetchSnapshot, identity]);

  const selectScope = (nextScope: RuntimeSettingsScope) => {
    if (nextScope === scope) return;
    setScope(nextScope);
    if (snapshot) {
      setDraft(nextScope === "project" ? snapshot.project : snapshot.global);
      setDirty(false);
      setStatus("");
      setError("");
    }
  };

  const patch = (updater: (current: RuntimeSettingsView) => RuntimeSettingsView) => {
    setDraft((current) => updater(current));
    setDirty(true);
    setStatus("");
  };

  const save = async (overrideDraft?: RuntimeSettingsView) => {
    if (!client.saveRuntimeSettings) return;
    setSaving(true);
    setError("");
    setStatus("");
    try {
      const next = await client.saveRuntimeSettings(
        scope,
        overrideDraft ?? draft,
        cwd,
        environmentId,
      );
      setSnapshot(next);
      setDraft(scope === "project" ? next.project : next.global);
      setDirty(false);
      setStatus("已保存");
      onSettingsSaved?.();
    } catch (cause) {
      setError(errorText(cause));
    } finally {
      setSaving(false);
    }
  };

  const trustCurrentProject = async () => {
    if (!client.trustProject || !cwd) return;
    setTrusting(true);
    setError("");
    try {
      await client.trustProject(cwd, environmentId);
      await fetchSnapshot();
      onSettingsSaved?.();
    } catch (cause) {
      setError(errorText(cause));
    } finally {
      setTrusting(false);
    }
  };

  const effective = snapshot?.effective ?? {};
  const projectLocked = scope === "project" && Boolean(snapshot && !snapshot.projectTrusted);

  const compactionEnabled =
    draft.compaction?.enabled ??
    (scope === "project" ? effective.compaction?.enabled ?? true : true);
  const retryEnabled =
    draft.retry?.enabled ??
    (scope === "project" ? effective.retry?.enabled ?? true : true);
  const autoResizeImages =
    draft.images?.autoResize ??
    (scope === "project" ? effective.images?.autoResize ?? true : true);
  const blockImages =
    draft.images?.blockImages ??
    (scope === "project" ? effective.images?.blockImages ?? false : false);
  const skipBranchPrompt =
    draft.branchSummary?.skipPrompt ??
    (scope === "project" ? effective.branchSummary?.skipPrompt ?? false : false);

  return (
    <>
      <h1>运行参数</h1>
      <section className="pi-settings-content-section pi-settings-fields pi-runtime-settings">
        <div className="pi-settings-group">
          <div className="pi-settings-section-title">
            <h2>任务运行中发送方式</h2>
          </div>
          <div className="pi-settings-card" role="radiogroup" aria-label="任务运行时的消息处理方式">
            <button
              className={`pi-settings-choice-row ${streamingInputBehavior === "steer" ? "is-selected" : ""}`}
              type="button"
              role="radio"
              aria-checked={streamingInputBehavior === "steer"}
              onClick={() => onStreamingInputBehaviorChange("steer")}
            >
              <span className="pi-settings-item-icon">
                <CornerDownRight size={17} />
              </span>
              <span>
                <strong>插入当前运行 (Steer)</strong>
                <small>在下一次模型调用前立即送入当前运行</small>
              </span>
              <span className="pi-selection-dot" aria-hidden="true" />
            </button>
            <button
              className={`pi-settings-choice-row ${streamingInputBehavior === "follow_up" ? "is-selected" : ""}`}
              type="button"
              role="radio"
              aria-checked={streamingInputBehavior === "follow_up"}
              onClick={() => onStreamingInputBehaviorChange("follow_up")}
            >
              <span className="pi-settings-item-icon">
                <Clock3 size={17} />
              </span>
              <span>
                <strong>排到下一轮 (Follow-up)</strong>
                <small>当前任务结束后自动作为下一轮输入</small>
              </span>
              <span className="pi-selection-dot" aria-hidden="true" />
            </button>
          </div>
        </div>

        {client.runtimeSettings && (
          <>
            <div className="pi-runtime-scope-bar">
              <div className="pi-segmented-pills" role="tablist" aria-label="配置作用域">
                <button
                  type="button"
                  role="tab"
                  aria-selected={scope === "global"}
                  className={scope === "global" ? "is-active" : ""}
                  onClick={() => selectScope("global")}
                >
                  全局默认
                </button>
                {cwd && (
                  <button
                    type="button"
                    role="tab"
                    aria-selected={scope === "project"}
                    className={scope === "project" ? "is-active" : ""}
                    onClick={() => selectScope("project")}
                  >
                    当前项目覆盖
                  </button>
                )}
              </div>
              <div className="pi-settings-actions">
                {status && <span className="pi-save-status" role="status">{status}</span>}
                {scope === "project" && snapshot?.projectTrusted && (
                  <button
                    type="button"
                    disabled={saving}
                    onClick={() => void save({})}
                  >
                    <RotateCcw size={13} /> 清空项目覆盖
                  </button>
                )}
                <button
                  type="button"
                  className="is-primary"
                  disabled={saving || !dirty || projectLocked}
                  onClick={() => void save()}
                >
                  {saving ? "正在保存…" : "保存参数"}
                </button>
              </div>
            </div>

            {(snapshot?.globalError || snapshot?.projectError || snapshot?.modelSourceError) && (
              <div className="pi-diagnostic-banner" role="alert">
                <ShieldAlert size={15} />
                <div>
                  {snapshot.globalError && <div>全局配置诊断：{snapshot.globalError}</div>}
                  {snapshot.projectError && <div>项目配置诊断：{snapshot.projectError}</div>}
                  {snapshot.modelSourceError && <div>模型配置诊断：{snapshot.modelSourceError}</div>}
                </div>
              </div>
            )}

            {projectLocked && (
              <div className="pi-trust-callout">
                <div>
                  <strong>当前工作区尚未信任项目级配置</strong>
                  <small>{cwd}</small>
                </div>
                {client.trustProject && snapshot?.requiresTrust && (
                  <button type="button" className="is-primary" disabled={trusting || saving} onClick={() => void trustCurrentProject()}>
                    {trusting ? "正在授权…" : "信任并启用"}
                  </button>
                )}
              </div>
            )}

            {error && <p className="pi-settings-error" role="alert">{error}</p>}

            {!hydrated ? (
              <LoaderCircle className="pi-loading-spinner" size={18} aria-label="加载参数" />
            ) : (
              <fieldset className="pi-runtime-fieldset" disabled={saving || projectLocked}>
                <div className="pi-settings-group">
                  <div className="pi-settings-section-title">
                    <h2>队列、传输与界面</h2>
                  </div>
                  <div className="pi-settings-card pi-setting-rows">
                    <div className="pi-setting-row">
                      <span>模型请求传输</span>
                      <select
                        aria-label="模型请求传输"
                        value={draft.transport ?? ""}
                        onChange={(e) =>
                          patch((cur) => ({
                            ...cur,
                            transport: e.target.value as RuntimeSettingsView["transport"],
                          }))
                        }
                      >
                        <option value="">{scope === "project" ? "继承全局" : "自动 (auto)"}</option>
                        <option value="auto">自动 (auto)</option>
                        <option value="sse">HTTP SSE</option>
                        <option value="websocket">WebSocket 完整上下文</option>
                        <option value="websocket-cached">WebSocket 增量缓存</option>
                      </select>
                    </div>
                    <div className="pi-setting-row">
                      <span>插入队列消费模式 (Steering)</span>
                      <select
                        aria-label="插入队列消费模式"
                        value={draft.steeringMode ?? ""}
                        onChange={(e) =>
                          patch((cur) => ({
                            ...cur,
                            steeringMode: e.target.value as RuntimeSettingsView["steeringMode"],
                          }))
                        }
                      >
                        <option value="">{scope === "project" ? "继承全局" : "默认（全部排空）"}</option>
                        <option value="all">一次排空全部 (all)</option>
                        <option value="one-at-a-time">逐条消费 (one-at-a-time)</option>
                      </select>
                    </div>
                    <div className="pi-setting-row">
                      <span>后续队列消费模式 (Follow-up)</span>
                      <select
                        aria-label="后续队列消费模式"
                        value={draft.followUpMode ?? ""}
                        onChange={(e) =>
                          patch((cur) => ({
                            ...cur,
                            followUpMode: e.target.value as RuntimeSettingsView["followUpMode"],
                          }))
                        }
                      >
                        <option value="">{scope === "project" ? "继承全局" : "默认（逐条消费）"}</option>
                        <option value="one-at-a-time">逐条消费 (one-at-a-time)</option>
                        <option value="all">一次排空全部 (all)</option>
                      </select>
                    </div>
                    <div className="pi-setting-row">
                      <span>终端配色主题</span>
                      <select
                        aria-label="终端配色主题"
                        value={draft.theme ?? ""}
                        onChange={(e) => patch((cur) => ({ ...cur, theme: e.target.value }))}
                      >
                        <option value="">{scope === "project" ? "继承全局" : "自动 (auto)"}</option>
                        <option value="dark">深色 (dark)</option>
                        <option value="light">浅色 (light)</option>
                      </select>
                    </div>
                    <div className="pi-setting-row">
                      <span>自动缩放图片附件</span>
                      <Switch
                        label="自动缩放图片附件"
                        checked={autoResizeImages}
                        onChange={(next) =>
                          patch((cur) => ({
                            ...cur,
                            images: { ...cur.images, autoResize: next },
                          }))
                        }
                      />
                    </div>
                    <div className="pi-setting-row">
                      <span>阻止向模型发送图片</span>
                      <Switch
                        label="阻止向模型发送图片"
                        checked={blockImages}
                        onChange={(next) =>
                          patch((cur) => ({
                            ...cur,
                            images: { ...cur.images, blockImages: next },
                          }))
                        }
                      />
                    </div>
                  </div>
                </div>

                <div className="pi-settings-group">
                  <div className="pi-settings-section-title">
                    <h2>上下文与自动压缩</h2>
                  </div>
                  <div className="pi-settings-card pi-setting-rows">
                    <div className="pi-setting-row">
                      <span>自动压缩上下文</span>
                      <Switch
                        label="自动压缩上下文"
                        checked={compactionEnabled}
                        onChange={(next) =>
                          patch((cur) => ({
                            ...cur,
                            compaction: { ...cur.compaction, enabled: next },
                          }))
                        }
                      />
                    </div>
                    <div className="pi-setting-grid-block">
                      <div className="pi-settings-field-grid">
                        <label>
                          <span>保留输出余量 (Tokens)</span>
                          <input
                            type="number"
                            min="0"
                            placeholder="16384"
                            value={draft.compaction?.reserveTokens ?? ""}
                            onChange={(e) =>
                              patch((cur) => ({
                                ...cur,
                                compaction: {
                                  ...cur.compaction,
                                  reserveTokens: parseUint(e.target.value),
                                },
                              }))
                            }
                          />
                        </label>
                        <label>
                          <span>保留最近对话 (Tokens)</span>
                          <input
                            type="number"
                            min="0"
                            placeholder="20000"
                            value={draft.compaction?.keepRecentTokens ?? ""}
                            onChange={(e) =>
                              patch((cur) => ({
                                ...cur,
                                compaction: {
                                  ...cur.compaction,
                                  keepRecentTokens: parseUint(e.target.value),
                                },
                              }))
                            }
                          />
                        </label>
                        <label>
                          <span>提醒余量阈值 (Tokens)</span>
                          <input
                            type="number"
                            min="0"
                            placeholder="可选"
                            value={draft.compaction?.reminderAtTokens ?? ""}
                            onChange={(e) =>
                              patch((cur) => ({
                                ...cur,
                                compaction: {
                                  ...cur.compaction,
                                  reminderAtTokens: parseUint(e.target.value),
                                },
                              }))
                            }
                          />
                        </label>
                        <label>
                          <span>交接余量阈值 (Tokens)</span>
                          <input
                            type="number"
                            min="0"
                            placeholder="可选"
                            value={draft.compaction?.handoffAtTokens ?? ""}
                            onChange={(e) =>
                              patch((cur) => ({
                                ...cur,
                                compaction: {
                                  ...cur.compaction,
                                  handoffAtTokens: parseUint(e.target.value),
                                },
                              }))
                            }
                          />
                        </label>
                      </div>
                    </div>
                    <div className="pi-setting-row">
                      <span>切换分支时跳过摘要提示</span>
                      <Switch
                        label="切换分支时跳过摘要提示"
                        checked={skipBranchPrompt}
                        onChange={(next) =>
                          patch((cur) => ({
                            ...cur,
                            branchSummary: { ...cur.branchSummary, skipPrompt: next },
                          }))
                        }
                      />
                    </div>
                    <div className="pi-setting-row">
                      <span>分支摘要保留余量 (Tokens)</span>
                      <input
                        className="pi-compact-number-input"
                        type="number"
                        min="0"
                        placeholder="16384"
                        value={draft.branchSummary?.reserveTokens ?? ""}
                        onChange={(e) =>
                          patch((cur) => ({
                            ...cur,
                            branchSummary: {
                              ...cur.branchSummary,
                              reserveTokens: parseUint(e.target.value),
                            },
                          }))
                        }
                      />
                    </div>
                  </div>
                </div>

                <div className="pi-settings-group">
                  <div className="pi-settings-section-title">
                    <h2>思考预算 (Thinking Budgets)</h2>
                  </div>
                  <div className="pi-settings-card pi-settings-padded-card">
                    <div className="pi-settings-field-grid pi-cost-grid">
                      <label>
                        <span>极低 (minimal)</span>
                        <input
                          type="number"
                          min="0"
                          placeholder="默认"
                          value={draft.thinkingBudgets?.minimal ?? ""}
                          onChange={(e) =>
                            patch((cur) => ({
                              ...cur,
                              thinkingBudgets: {
                                ...cur.thinkingBudgets,
                                minimal: parseUint(e.target.value),
                              },
                            }))
                          }
                        />
                      </label>
                      <label>
                        <span>低 (low)</span>
                        <input
                          type="number"
                          min="0"
                          placeholder="默认"
                          value={draft.thinkingBudgets?.low ?? ""}
                          onChange={(e) =>
                            patch((cur) => ({
                              ...cur,
                              thinkingBudgets: {
                                ...cur.thinkingBudgets,
                                low: parseUint(e.target.value),
                              },
                            }))
                          }
                        />
                      </label>
                      <label>
                        <span>中 (medium)</span>
                        <input
                          type="number"
                          min="0"
                          placeholder="默认"
                          value={draft.thinkingBudgets?.medium ?? ""}
                          onChange={(e) =>
                            patch((cur) => ({
                              ...cur,
                              thinkingBudgets: {
                                ...cur.thinkingBudgets,
                                medium: parseUint(e.target.value),
                              },
                            }))
                          }
                        />
                      </label>
                      <label>
                        <span>高 (high)</span>
                        <input
                          type="number"
                          min="0"
                          placeholder="默认"
                          value={draft.thinkingBudgets?.high ?? ""}
                          onChange={(e) =>
                            patch((cur) => ({
                              ...cur,
                              thinkingBudgets: {
                                ...cur.thinkingBudgets,
                                high: parseUint(e.target.value),
                              },
                            }))
                          }
                        />
                      </label>
                    </div>
                  </div>
                </div>

                <div className="pi-settings-group">
                  <div className="pi-settings-section-title">
                    <h2>重试与连接超时</h2>
                  </div>
                  <div className="pi-settings-card pi-setting-rows">
                    <div className="pi-setting-row">
                      <span>请求失败自动重试</span>
                      <Switch
                        label="请求失败自动重试"
                        checked={retryEnabled}
                        onChange={(next) =>
                          patch((cur) => ({
                            ...cur,
                            retry: { ...cur.retry, enabled: next },
                          }))
                        }
                      />
                    </div>
                    <div className="pi-setting-grid-block">
                      <div className="pi-settings-field-grid">
                        <label>
                          <span>最大重试次数</span>
                          <input
                            type="number"
                            min="0"
                            placeholder="3"
                            value={draft.retry?.maxRetries ?? ""}
                            onChange={(e) =>
                              patch((cur) => ({
                                ...cur,
                                retry: { ...cur.retry, maxRetries: parseUint(e.target.value) },
                              }))
                            }
                          />
                        </label>
                        <label>
                          <span>初始退避间隔 (ms)</span>
                          <input
                            type="number"
                            min="0"
                            placeholder="2000"
                            value={draft.retry?.baseDelayMs ?? ""}
                            onChange={(e) =>
                              patch((cur) => ({
                                ...cur,
                                retry: { ...cur.retry, baseDelayMs: parseUint(e.target.value) },
                              }))
                            }
                          />
                        </label>
                        <label>
                          <span>HTTP 空闲超时 (ms)</span>
                          <input
                            type="number"
                            min="0"
                            placeholder="300000"
                            value={draft.httpIdleTimeoutMs ?? ""}
                            onChange={(e) =>
                              patch((cur) => ({
                                ...cur,
                                httpIdleTimeoutMs: parseUint(e.target.value),
                              }))
                            }
                          />
                        </label>
                        <label>
                          <span>WebSocket 连接超时 (ms)</span>
                          <input
                            type="number"
                            min="0"
                            placeholder="默认"
                            value={draft.websocketConnectTimeoutMs ?? ""}
                            onChange={(e) =>
                              patch((cur) => ({
                                ...cur,
                                websocketConnectTimeoutMs: parseUint(e.target.value),
                              }))
                            }
                          />
                        </label>
                      </div>
                    </div>
                  </div>
                </div>

                {scope === "global" && (
                  <div className="pi-settings-group">
                    <div className="pi-settings-section-title">
                      <h2>本机 Shell</h2>
                    </div>
                    <div className="pi-settings-card pi-settings-padded-card">
                      <div className="pi-settings-field-grid">
                        <label>
                          <span>Shell 路径</span>
                          <input
                            type="text"
                            placeholder="/bin/zsh 或留空默认"
                            value={draft.shellPath ?? ""}
                            onChange={(e) => patch((cur) => ({ ...cur, shellPath: e.target.value }))}
                          />
                        </label>
                        <label>
                          <span>命令前置脚本</span>
                          <input
                            type="text"
                            placeholder="例如 source ~/.profile"
                            value={draft.shellCommandPrefix ?? ""}
                            onChange={(e) =>
                              patch((cur) => ({ ...cur, shellCommandPrefix: e.target.value }))
                            }
                          />
                        </label>
                      </div>
                    </div>
                  </div>
                )}
              </fieldset>
            )}
          </>
        )}
      </section>
    </>
  );
}

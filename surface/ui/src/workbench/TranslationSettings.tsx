import { useEffect, useMemo, useState } from "react";
import { Bot, Check, Globe, RotateCw } from "lucide-react";
import type {
  ApplicationClient,
  ModelProviderInfo,
  ProviderModelInfo,
  TranslationCustomFormat,
  TranslationMachineProvider,
  TranslationSettingsUpdate,
  TranslationSettingsView,
  TranslationTestResult,
} from "../contracts";

interface MachineDraft {
  apiKey: string;
  clearApiKey: boolean;
  endpoint: string;
  region: string;
  format: TranslationCustomFormat;
}

const machineProviders: {
  id: TranslationMachineProvider;
  label: string;
  endpointPlaceholder: string;
  endpointHint: string;
  needsKey: boolean;
}[] = [
  {
    id: "google",
    label: "Google Translate",
    endpointPlaceholder: "https://translation.googleapis.com/language/translate/v2",
    endpointHint: "留空使用官方 v2 接口，通过 X-Goog-Api-Key 认证。",
    needsKey: true,
  },
  {
    id: "deepl",
    label: "DeepL",
    endpointPlaceholder: "https://api-free.deepl.com/v2/translate",
    endpointHint: "留空时自动根据 Key 是否以 :fx 结尾切换 Free / Pro 端点。",
    needsKey: true,
  },
  {
    id: "microsoft",
    label: "Microsoft Translator",
    endpointPlaceholder: "https://api.cognitive.microsofttranslator.com/translate",
    endpointHint: "留空使用 Azure Translator v3 默认端点。",
    needsKey: true,
  },
  {
    id: "custom",
    label: "自定义兼容端点（DeepLX 等）",
    endpointPlaceholder: "https://api.deeplx.org/<token>/translate",
    endpointHint: "支持 DeepLX、DeepL 兼容或 LibreTranslate 接口；若凭据已包含在 URL 中，API Key 可留空。",
    needsKey: false,
  },
];

const customFormats: { value: TranslationCustomFormat; label: string }[] = [
  { value: "deeplx", label: "DeepLX" },
  { value: "deepl", label: "DeepL 兼容" },
  { value: "libretranslate", label: "LibreTranslate" },
];

function createMachineDrafts(view: TranslationSettingsView): Record<TranslationMachineProvider, MachineDraft> {
  const result = {} as Record<TranslationMachineProvider, MachineDraft>;
  for (const item of machineProviders) {
    const current = view.providers[item.id];
    result[item.id] = {
      apiKey: "",
      clearApiKey: false,
      endpoint: current?.endpoint ?? "",
      region: current?.region ?? "",
      format: (current?.format as TranslationCustomFormat | undefined) || "deeplx",
    };
  }
  return result;
}

export function TranslationSettings({
  client,
  cwd,
  onChange,
}: {
  client: ApplicationClient;
  cwd: string;
  onChange?(view: TranslationSettingsView): void;
}) {
  const [view, setView] = useState<TranslationSettingsView | null>(null);
  const [enabled, setEnabled] = useState(false);
  const [targetLang, setTargetLang] = useState("zh-CN");
  const [mode, setMode] = useState<"machine" | "llm">("machine");
  const [machineProvider, setMachineProvider] = useState<TranslationMachineProvider>("deepl");
  const [drafts, setDrafts] = useState<Record<TranslationMachineProvider, MachineDraft> | null>(null);
  const [llmProvider, setLlmProvider] = useState("");
  const [llmModelId, setLlmModelId] = useState("");
  const [customPrompt, setCustomPrompt] = useState("");

  const [modelProviders, setModelProviders] = useState<ModelProviderInfo[]>([]);
  const [providerModels, setProviderModels] = useState<ProviderModelInfo[]>([]);
  const [loadingModels, setLoadingModels] = useState(false);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState<"" | "save" | "test">("");
  const [status, setStatus] = useState("");
  const [error, setError] = useState("");
  const [testResult, setTestResult] = useState<TranslationTestResult | null>(null);

  const applyView = (next: TranslationSettingsView) => {
    setView(next);
    setEnabled(next.enabled);
    setTargetLang(next.targetLang);
    setMode(next.mode);
    setMachineProvider(next.machine.provider);
    setDrafts(createMachineDrafts(next));
    setLlmProvider(next.llm.provider ?? "");
    setLlmModelId(next.llm.modelId ?? "");
    setCustomPrompt(next.llm.customPrompt ?? "");
  };

  useEffect(() => {
    let active = true;
    setLoading(true);
    setError("");
    Promise.all([
      client.translationSettings!(),
      client.modelProviders(cwd).catch(() => [] as ModelProviderInfo[]),
    ])
      .then(([loaded, providers]) => {
        if (!active) return;
        applyView(loaded);
        const sorted = [...providers].sort((a, b) => Number(b.configured) - Number(a.configured) || a.name.localeCompare(b.name));
        setModelProviders(sorted);
        if (!loaded.llm.provider) {
          const firstConfigured = sorted.find((item) => item.configured && item.modelCount > 0) ?? sorted[0];
          if (firstConfigured) setLlmProvider(firstConfigured.id);
        }
      })
      .catch((loadError) => {
        if (active) setError(loadError instanceof Error ? loadError.message : String(loadError));
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => { active = false; };
  }, [client, cwd]);

  useEffect(() => {
    if (mode !== "llm" || !llmProvider) {
      setProviderModels([]);
      return;
    }
    let active = true;
    setLoadingModels(true);
    client.providerModels(cwd, llmProvider)
      .then((models) => {
        if (!active) return;
        setProviderModels(models);
        setLlmModelId((current) => {
          if (current && models.some((item) => item.id === current)) return current;
          return models[0]?.id ?? "";
        });
      })
      .catch(() => {
        if (active) setProviderModels([]);
      })
      .finally(() => {
        if (active) setLoadingModels(false);
      });
    return () => { active = false; };
  }, [client, cwd, mode, llmProvider]);

  const activeMeta = useMemo(
    () => machineProviders.find((item) => item.id === machineProvider) ?? machineProviders[0]!,
    [machineProvider],
  );

  const buildUpdate = (overrideEnabled?: boolean): TranslationSettingsUpdate => {
    const providers = {} as TranslationSettingsUpdate["providers"];
    if (drafts) {
      for (const item of machineProviders) {
        const draft = drafts[item.id];
        providers[item.id] = {
          ...(draft.apiKey.trim() ? { apiKey: draft.apiKey.trim() } : {}),
          ...(draft.clearApiKey ? { clearApiKey: true } : {}),
          endpoint: draft.endpoint.trim(),
          region: draft.region.trim(),
          ...(item.id === "custom" ? { format: draft.format } : {}),
        };
      }
    }
    return {
      enabled: overrideEnabled ?? enabled,
      targetLang,
      mode,
      machine: { provider: machineProvider },
      llm: {
        provider: llmProvider.trim(),
        modelId: llmModelId.trim(),
        customPrompt: customPrompt.trim(),
      },
      providers,
    };
  };

  const updateMachineDraft = (patch: Partial<MachineDraft>) => {
    setStatus("");
    setDrafts((current) => {
      if (!current) return current;
      return {
        ...current,
        [machineProvider]: { ...current[machineProvider], ...patch },
      };
    });
  };

  const save = async () => {
    setBusy("save");
    setError("");
    setStatus("");
    try {
      const saved = await client.saveTranslationSettings!(buildUpdate());
      applyView(saved);
      onChange?.(saved);
      setStatus("已保存");
    } catch (saveError) {
      setError(saveError instanceof Error ? saveError.message : String(saveError));
    } finally {
      setBusy("");
    }
  };

  const runTest = async () => {
    setBusy("test");
    setError("");
    setStatus("");
    setTestResult(null);
    try {
      const result = await client.testTranslation!(buildUpdate());
      setTestResult(result);
    } catch (testError) {
      setError(testError instanceof Error ? testError.message : String(testError));
    } finally {
      setBusy("");
    }
  };

  const savedMachine = view?.providers[machineProvider];
  const currentDraft = drafts?.[machineProvider];

  return (
    <>
      <h1>翻译</h1>
      <section className="pi-settings-content-section pi-settings-fields pi-settings-stack">
        <p>启用后，长按（桌面端右键）模型思考段即可按需翻译当前段或整轮可视范围内的思考内容。译文仅替换界面显示，不会修改原始思考记录与模型上下文。</p>
        {loading ? (
          <div className="pi-settings-card pi-settings-form-card"><span role="status">正在加载翻译设置…</span></div>
        ) : view && currentDraft ? (
          <>
            <fieldset className="pi-settings-card pi-settings-form-card" aria-label="思考翻译基础设置" disabled={!!busy}>
              <div className="pi-settings-section-title">
                <strong>思考翻译</strong>
                <label className="pi-settings-form-check">
                  <input
                    type="checkbox"
                    aria-label="启用思考翻译"
                    checked={enabled}
                    onChange={(event) => {
                      setEnabled(event.target.checked);
                      setStatus("");
                    }}
                  />
                  启用
                </label>
              </div>
              <label>
                目标语言
                <select
                  aria-label="目标语言"
                  value={targetLang}
                  onChange={(event) => {
                    setTargetLang(event.target.value);
                    setStatus("");
                  }}
                >
                  {view.languages.map((lang) => (
                    <option key={lang.code} value={lang.code}>{lang.label} ({lang.code})</option>
                  ))}
                </select>
              </label>
              <div className="pi-translation-mode-group" role="radiogroup" aria-label="翻译方式">
                <button
                  type="button"
                  role="radio"
                  aria-checked={mode === "machine"}
                  className={`pi-settings-choice-row ${mode === "machine" ? "is-selected" : ""}`}
                  onClick={() => {
                    setMode("machine");
                    setStatus("");
                    setTestResult(null);
                  }}
                >
                  <span className="pi-settings-item-icon"><Globe size={17} /></span>
                  <span>
                    <strong>机器翻译</strong>
                    <small>使用 Google、DeepL、Microsoft 或 DeepLX 等固定接口。</small>
                  </span>
                  <span className="pi-selection-dot" aria-hidden="true" />
                </button>
                <button
                  type="button"
                  role="radio"
                  aria-checked={mode === "llm"}
                  className={`pi-settings-choice-row ${mode === "llm" ? "is-selected" : ""}`}
                  onClick={() => {
                    setMode("llm");
                    setStatus("");
                    setTestResult(null);
                  }}
                >
                  <span className="pi-settings-item-icon"><Bot size={17} /></span>
                  <span>
                    <strong>大模型翻译</strong>
                    <small>复用已有模型渠道，自动保留 Markdown 与代码术语。</small>
                  </span>
                  <span className="pi-selection-dot" aria-hidden="true" />
                </button>
              </div>
            </fieldset>

            <fieldset className="pi-settings-card pi-settings-form-card" aria-label="翻译渠道配置" disabled={!!busy}>
              {mode === "machine" ? (
                <>
                  <label>
                    翻译渠道
                    <select
                      aria-label="机器翻译渠道"
                      value={machineProvider}
                      onChange={(event) => {
                        setMachineProvider(event.target.value as TranslationMachineProvider);
                        setStatus("");
                        setError("");
                        setTestResult(null);
                      }}
                    >
                      {machineProviders.map((item) => (
                        <option key={item.id} value={item.id}>{item.label}</option>
                      ))}
                    </select>
                  </label>
                  {machineProvider === "custom" && (
                    <label>
                      接口协议
                      <select
                        aria-label="自定义接口协议"
                        value={currentDraft.format}
                        onChange={(event) => updateMachineDraft({ format: event.target.value as TranslationCustomFormat })}
                      >
                        {customFormats.map((item) => (
                          <option key={item.value} value={item.value}>{item.label}</option>
                        ))}
                      </select>
                    </label>
                  )}
                  <label>
                    {machineProvider === "custom" ? "请求地址" : "自定义请求地址（可选）"}
                    <input
                      type="url"
                      aria-label="翻译请求地址"
                      value={currentDraft.endpoint}
                      placeholder={activeMeta.endpointPlaceholder}
                      onChange={(event) => updateMachineDraft({ endpoint: event.target.value })}
                    />
                  </label>
                  <small>{activeMeta.endpointHint}</small>
                  <label>
                    {activeMeta.needsKey ? "API Key" : "API Key（可选）"}
                    <input
                      type="password"
                      autoComplete="off"
                      aria-label="翻译 API Key"
                      value={currentDraft.apiKey}
                      placeholder={
                        currentDraft.clearApiKey
                          ? "保存后将清除已存 Key"
                          : savedMachine?.hasApiKey
                            ? `已保存（${savedMachine.apiKeyHint || "••••"}），留空保持不变`
                            : "填写 API Key 或 ${ENV_VAR}"
                      }
                      onChange={(event) => updateMachineDraft({ apiKey: event.target.value, clearApiKey: false })}
                    />
                  </label>
                  {savedMachine?.hasApiKey && !currentDraft.clearApiKey && (
                    <div className="pi-settings-actions">
                      <small>已保存密钥：{savedMachine.apiKeyHint || "••••"}</small>
                      <button type="button" onClick={() => updateMachineDraft({ apiKey: "", clearApiKey: true })}>
                        清除已存 Key
                      </button>
                    </div>
                  )}
                  {machineProvider === "microsoft" && (
                    <label>
                      区域 Region（可选）
                      <input
                        type="text"
                        aria-label="Microsoft Translator 区域"
                        value={currentDraft.region}
                        placeholder="例如 eastasia 或 global"
                        onChange={(event) => updateMachineDraft({ region: event.target.value })}
                      />
                    </label>
                  )}
                  <small>API Key 仅保存在服务端私有配置中（支持 <code>{"${ENV_VAR}"}</code> 环境变量），不会回传原文。</small>
                </>
              ) : (
                <>
                  <label>
                    模型渠道
                    <select
                      aria-label="翻译模型渠道"
                      value={llmProvider}
                      onChange={(event) => {
                        setLlmProvider(event.target.value);
                        setStatus("");
                        setTestResult(null);
                      }}
                    >
                      {modelProviders.length === 0 && <option value="">暂无可用渠道</option>}
                      {llmProvider && !modelProviders.some((item) => item.id === llmProvider) && (
                        <option value={llmProvider}>{llmProvider}</option>
                      )}
                      {modelProviders.map((item) => (
                        <option key={item.id} value={item.id}>
                          {item.name || item.id}{item.configured ? "（已配置）" : "（未认证）"}
                        </option>
                      ))}
                    </select>
                  </label>
                  <label>
                    模型
                    <select
                      aria-label="翻译模型"
                      value={llmModelId}
                      disabled={loadingModels || !llmProvider}
                      onChange={(event) => {
                        setLlmModelId(event.target.value);
                        setStatus("");
                        setTestResult(null);
                      }}
                    >
                      {loadingModels && <option value="">正在加载模型…</option>}
                      {!loadingModels && llmModelId && !providerModels.some((item) => item.id === llmModelId) && (
                        <option value={llmModelId}>{llmModelId}</option>
                      )}
                      {!loadingModels && providerModels.map((item) => (
                        <option key={item.id} value={item.id}>{item.name && item.name !== item.id ? `${item.name} (${item.id})` : item.id}</option>
                      ))}
                    </select>
                  </label>
                  <small>直接复用「设置 → 模型」中的渠道凭据，调用时关闭思考模式、不携带工具，也不会写入任何会话。</small>
                  <details>
                    <summary>提示词设置</summary>
                    <small>内置技术思考翻译提示词会强制仅做直译、保留 Markdown/代码块/换行，并通过 <code>&lt;translation&gt;</code> 标签提取结果。</small>
                    <label>
                      附加要求（可选）
                      <textarea
                        rows={3}
                        aria-label="翻译附加提示词"
                        value={customPrompt}
                        placeholder="例如：语气更口语简洁；保留 speculative decoding、CUDA graph 等英文术语。"
                        onChange={(event) => {
                          setCustomPrompt(event.target.value);
                          setStatus("");
                        }}
                      />
                    </label>
                  </details>
                </>
              )}

              <div className="pi-settings-actions pi-settings-submit-actions">
                {status && <span role="status" className="pi-translation-status">{status}</span>}
                <button type="button" onClick={() => void runTest()}>
                  <RotateCw size={14} className={busy === "test" ? "pi-loading-spinner" : undefined} />
                  {busy === "test" ? "正在测试…" : "测试翻译"}
                </button>
                <button type="button" className="pi-settings-submit" onClick={() => void save()}>
                  {status === "已保存" ? <Check size={14} /> : null}
                  {busy === "save" ? "正在保存…" : "保存设置"}
                </button>
              </div>
              {error && <span role="alert" className="pi-settings-error">{error}</span>}
              {testResult && (
                <div className="pi-settings-preview" role="status">
                  <small>测试成功 · {testResult.latencyMs} ms</small>
                  <p>{testResult.text}</p>
                </div>
              )}
            </fieldset>
          </>
        ) : (
          error && <span role="alert" className="pi-settings-error">{error}</span>
        )}
      </section>
    </>
  );
}

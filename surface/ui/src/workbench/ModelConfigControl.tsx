import {
  type KeyboardEvent,
  memo,
  useCallback,
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
} from "react";
import { Check, ChevronDown, ChevronLeft, ChevronRight, Search, Settings2 } from "lucide-react";
import type { BackendInfo, ModelListItem, ModelsView, SelectedModel } from "../contracts";
import { modelThinkingChoices } from "./model-thinking";
import { AnchoredPopover } from "../primitives/AnchoredPopover";
import { BackendIcon, hasBackendIcon } from "../primitives/BackendIcon";
import { useInputModality } from "../primitives/useInputModality";

export interface AgentSelection {
  backend: string;
  backends: BackendInfo[];
  onSelect?(id: string): void;
  loading: boolean;
}

interface ModelConfigControlProps {
  agents?: AgentSelection;
  models: ModelsView | null;
  model: SelectedModel | null;
  thinkingLevel: string;
  disabled: boolean;
  onModelChange(model: SelectedModel): Promise<void>;
  onThinkingLevelChange(level: string): Promise<void>;
  onOpenModelSettings?(): void;
}

type ConfigPage = "agents" | "root" | "models" | "thinking";

const thinkingLabels: Record<string, string> = {
  default: "默认",
  off: "关闭",
  minimal: "极低",
  low: "低",
  medium: "中",
  high: "高",
  xhigh: "很高",
  max: "最高",
};

export function thinkingLevelLabel(level: string): string {
  const normalized = level.trim();
  return thinkingLabels[normalized] ?? (normalized || "未设置");
}

function modelKey(model: SelectedModel | null): string {
  return model ? `${model.provider}:${model.modelId}` : "";
}

function routeKey(model: Pick<ModelListItem, "provider" | "id">): string {
  return `${model.provider}\u0000${model.id}`;
}

function channelLabel(model: ModelListItem): string {
  return model.providerName?.trim() || model.provider;
}

function compactContext(tokens?: number): string {
  if (!tokens || tokens <= 0) return "";
  if (tokens >= 1_000_000 && tokens % 1_000_000 === 0) return `${tokens / 1_000_000}M`;
  return tokens >= 1000 ? `${Math.round(tokens / 1000)}k` : String(tokens);
}

export const ModelConfigControl = memo(function ModelConfigControl(props: ModelConfigControlProps) {
  const [open, setOpen] = useState(false);
  const [page, setPage] = useState<ConfigPage>("root");
  const [search, setSearch] = useState("");
  const triggerRef = useRef<HTMLButtonElement>(null);
  const popoverRef = useRef<HTMLDivElement>(null);
  const searchInputRef = useRef<HTMLInputElement>(null);
  const {
    modality,
    modalityRef,
    markKeyboard,
    markPointer,
    suppressPointerFocus,
  } = useInputModality();
  const popoverId = useId();
  const selectedKey = props.model ? `${props.model.provider}\u0000${props.model.modelId}` : "";
  const capabilityKey = modelKey(props.model);
  const modelOptions = props.models?.modelList ?? [];
  const selectedModel = modelOptions.find((candidate) => routeKey(candidate) === selectedKey);
  const selectedModelName = selectedModel?.name?.trim()
    || props.models?.models[capabilityKey]
    || props.model?.modelId
    || (props.agents?.backend ? "跟随 Agent" : "未选择模型");
  const backend = props.agents?.backend;
  const info = props.agents?.backends.find((item) => item.id === backend);
  const enabled = props.agents?.backends.filter((item) => item.settings.enabled) ?? [];
  const canSelectBackend = Boolean(props.agents?.onSelect && (enabled.length || backend));
  const displayName = backend ? `${info?.name ?? backend} · ${selectedModelName}` : selectedModelName;
  const thinkingLevels = backend
    ? props.models?.thinkingLevels[capabilityKey] ?? []
    : modelThinkingChoices(props.models, props.model);
  const disabled = props.disabled || (!canSelectBackend && modelOptions.length === 0 && !props.onOpenModelSettings);

  const filteredOptions = useMemo(() => {
    const q = search.trim().toLocaleLowerCase();
    if (!q) return modelOptions;
    return modelOptions.filter((candidate) =>
      `${candidate.name} ${candidate.id} ${channelLabel(candidate)}`.toLocaleLowerCase().includes(q),
    );
  }, [modelOptions, search]);

  const groups = useMemo(() => {
    const grouped = new Map<string, { id: string; label: string; models: ModelListItem[] }>();
    for (const candidate of filteredOptions) {
      const current = grouped.get(candidate.provider) ?? {
        id: candidate.provider,
        label: channelLabel(candidate),
        models: [],
      };
      current.models.push(candidate);
      grouped.set(candidate.provider, current);
    }
    return [...grouped.values()].sort((left, right) => left.label.localeCompare(right.label));
  }, [filteredOptions]);

  const close = useCallback((restoreFocus = false) => {
    setOpen(false);
    setPage("root");
    setSearch("");
    if (restoreFocus) requestAnimationFrame(() => triggerRef.current?.focus());
  }, []);

  const showPage = (nextPage: ConfigPage) => {
    setPage(nextPage);
    if (nextPage !== "models") setSearch("");
  };

  useEffect(() => {
    if (!open || modality !== "keyboard") return;
    const frame = requestAnimationFrame(() => {
      const selected = popoverRef.current?.querySelector<HTMLElement>("[aria-current='true']");
      const first = popoverRef.current?.querySelector<HTMLElement>("[data-pi-menu-item]:not(:disabled)");
      (selected ?? first ?? popoverRef.current)?.focus({ preventScroll: true });
    });
    return () => cancelAnimationFrame(frame);
  }, [modality, open, page]);

  useEffect(() => {
    if (disabled) close();
  }, [close, disabled]);

  const onMenuKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    markKeyboard();
    const inSearch = document.activeElement === searchInputRef.current;
    if (event.key === "Escape") {
      event.preventDefault();
      event.stopPropagation();
      if (inSearch && search) {
        setSearch("");
        return;
      }
      if (page === "root") close(true); else showPage("root");
      return;
    }
    if (event.key === "ArrowLeft" && page !== "root" && !inSearch) {
      event.preventDefault();
      showPage("root");
      return;
    }
    if (event.key !== "ArrowDown" && event.key !== "ArrowUp" && event.key !== "Home" && event.key !== "End") {
      return;
    }
    if (inSearch && (event.key === "Home" || event.key === "End")) return;
    const items = [...(popoverRef.current?.querySelectorAll<HTMLButtonElement>("[data-pi-menu-item]:not(:disabled)") ?? [])];
    if (items.length === 0) return;
    event.preventDefault();
    const currentIndex = items.indexOf(document.activeElement as HTMLButtonElement);
    let nextIndex = currentIndex;
    if (event.key === "Home") nextIndex = 0;
    if (event.key === "End") nextIndex = items.length - 1;
    if (event.key === "ArrowDown") nextIndex = currentIndex < 0 ? 0 : (currentIndex + 1) % items.length;
    if (event.key === "ArrowUp") nextIndex = (currentIndex <= 0 ? items.length : currentIndex) - 1;
    items[nextIndex]?.focus({ preventScroll: true });
  };

  const fullLabel = `${displayName}，推理强度${thinkingLevelLabel(props.thinkingLevel)}`;

  return (
    <>
      <button
        ref={triggerRef}
        className={`pi-composer-config-trigger ${open ? "is-open" : ""}`}
        type="button"
        aria-label={`模型配置：${fullLabel}`}
        title={fullLabel}
        aria-haspopup="menu"
        aria-expanded={open}
        aria-controls={open ? popoverId : undefined}
        disabled={disabled}
        onPointerDown={markPointer}
        onClick={() => {
          if (open) close();
          else {
            setPage(!canSelectBackend && modelOptions.length === 0 ? "models" : "root");
            setOpen(true);
          }
        }}
        onKeyDown={(event) => {
          markKeyboard();
          if (event.key === "Tab" && open) {
            close();
            return;
          }
          if (event.key !== "ArrowDown" && event.key !== "ArrowUp") return;
          event.preventDefault();
          if (!open) {
            setPage(!canSelectBackend && modelOptions.length === 0 ? "models" : "root");
            setOpen(true);
            return;
          }
          const first = popoverRef.current?.querySelector<HTMLElement>("[data-pi-menu-item]:not(:disabled)");
          first?.focus({ preventScroll: true });
        }}
      >
        <span className="pi-composer-config-summary">
          {backend ? (
            <span className="pi-agent-model">
              <BackendIcon backend={backend} size={13} className="pi-agent-model-icon" />
              {!hasBackendIcon(backend) && <span className="pi-agent-model-name">{info?.name ?? backend}</span>}
              <span className="pi-model-config-model">{selectedModelName}</span>
            </span>
          ) : <span className="pi-model-config-model">{selectedModelName}</span>}
          {(!backend || props.thinkingLevel) && modelOptions.length > 0 && (
            <span className="pi-model-config-thinking">{thinkingLevelLabel(props.thinkingLevel)}</span>
          )}
        </span>
        <ChevronDown className="pi-composer-config-chevron" size={13} strokeWidth={1.7} />
      </button>
      <AnchoredPopover
        ref={popoverRef}
        anchorRef={triggerRef}
        open={open}
        id={popoverId}
        className={`pi-composer-config-popover is-${page}`}
        role="menu"
        aria-label="模型配置"
        tabIndex={-1}
        data-focus-modality={modality}
        placement="above"
        minWidth={280}
        maxHeight={420}
        onDismiss={() => close()}
        onPointerDownCapture={markPointer}
        onMouseDownCapture={suppressPointerFocus}
        onKeyDown={onMenuKeyDown}
      >
        {page === "root" && (
          <div className="pi-model-config-root">
            {canSelectBackend && <button data-pi-menu-item type="button" role="menuitem" onClick={() => showPage("agents")}>
              <span>Agent</span>
              <strong className="pi-backend-label">
                <BackendIcon backend={backend} size={14} />
                <span>{info?.name ?? "默认"}</span>
              </strong>
              <ChevronRight size={16} />
            </button>}
            <button data-pi-menu-item type="button" role="menuitem" onClick={() => showPage("models")}>
              <span>模型</span>
              <strong title={selectedModelName}>{selectedModelName}</strong>
              <ChevronRight size={16} />
            </button>
            <button
              data-pi-menu-item
              type="button"
              role="menuitem"
              disabled={thinkingLevels.length === 0}
              onClick={() => showPage("thinking")}
            >
              <span>推理强度</span>
              <strong>{backend && !props.thinkingLevel ? "跟随 Agent" : thinkingLevelLabel(props.thinkingLevel)}</strong>
              <ChevronRight size={16} />
            </button>
            {props.onOpenModelSettings && (
              <button
                data-pi-menu-item
                type="button"
                role="menuitem"
                className="pi-model-config-manage-link"
                onClick={() => {
                  close();
                  props.onOpenModelSettings?.();
                }}
              >
                <span>管理可用模型</span>
                <Settings2 size={14} />
              </button>
            )}
          </div>
        )}
        {page === "agents" && canSelectBackend && (
          <div className="pi-model-config-options">
            <button className="pi-model-config-back" data-pi-menu-item type="button" role="menuitem" onClick={() => showPage("root")}>
              <ChevronLeft size={15} />Agent
            </button>
            <section>
              {[{ id: "", name: "默认" }, ...enabled].map((item) => (
                <button key={item.id} data-pi-menu-item type="button" role="menuitemradio" aria-checked={item.id === backend}
                  onClick={() => {
                    if (item.id !== backend) props.agents?.onSelect?.(item.id);
                    showPage("models");
                  }}>
                  <span className="pi-backend-label">
                    <BackendIcon backend={item.id} size={14} />
                    <span>{item.name}</span>
                  </span>{item.id === backend && <Check size={14} />}
                </button>
              ))}
            </section>
          </div>
        )}
        {page === "models" && (
          <div className="pi-model-config-options">
            {(canSelectBackend || modelOptions.length > 0) && (
              <button
                className="pi-model-config-back"
                data-pi-menu-item
                type="button"
                role="menuitem"
                onClick={() => showPage("root")}
              >
                <ChevronLeft size={15} />
                <span>模型</span>
              </button>
            )}
            {modelOptions.length > 4 && (
              <div className="pi-popover-search">
                <Search size={13} />
                <input
                  ref={searchInputRef}
                  type="text"
                  aria-label="搜索已启用模型"
                  placeholder="搜索模型…"
                  value={search}
                  onChange={(event) => setSearch(event.target.value)}
                />
              </div>
            )}
            {backend && canSelectBackend && <section>
              <button data-pi-menu-item type="button" role="menuitem" onClick={() => {
                props.agents?.onSelect?.(backend);
                close();
              }}>{info?.settings.defaultModel ? "使用默认模型" : "跟随 Agent"}</button>
              {props.agents?.loading && <h3 role="status">正在获取模型…</h3>}
            </section>}
            {!backend && modelOptions.length === 0 && (
              <div className="pi-popover-empty-state">
                <p>尚未启用任何模型</p>
                {props.onOpenModelSettings && (
                  <button
                    data-pi-menu-item
                    type="button"
                    className="pi-popover-primary-btn"
                    onClick={() => {
                      close();
                      props.onOpenModelSettings?.();
                    }}
                  >
                    前往模型设置启用
                  </button>
                )}
              </div>
            )}
            {!backend && modelOptions.length > 0 && groups.length === 0 && (
              <div className="pi-popover-empty-state">
                <p>无匹配模型</p>
              </div>
            )}
            {groups.map((group) => (
              <section key={group.id}>
                <h3 className={backend && group.id === backend ? "pi-backend-heading" : undefined}>
                  {backend && group.id === backend && <BackendIcon backend={group.id} size={12} />}
                  <span>{group.label}</span>
                </h3>
                {group.models.map((candidate) => {
                  const candidateKey = routeKey(candidate);
                  const selected = candidateKey === selectedKey;
                  const meta = [
                    candidate.imageInput ? "视觉" : "",
                    candidate.reasoning ? "推理" : "",
                    compactContext(candidate.contextWindow),
                  ].filter(Boolean).join(" · ");
                  return (
                    <button
                      data-pi-menu-item
                      type="button"
                      role="menuitemradio"
                      aria-checked={selected}
                      aria-current={selected ? "true" : undefined}
                      key={candidateKey}
                      title={`${channelLabel(candidate)} · ${candidate.name || candidate.id}`}
                      onClick={() => {
                        close(modalityRef.current === "keyboard");
                        if (!selected) {
                          void props.onModelChange({ provider: candidate.provider, modelId: candidate.id })
                            .catch(() => undefined);
                        }
                      }}
                    >
                      <span className="pi-popover-option-main">
                        <span>{candidate.name || candidate.id}</span>
                        {meta && <small className="pi-popover-option-meta">{meta}</small>}
                      </span>
                      {selected && <Check size={14} />}
                    </button>
                  );
                })}
              </section>
            ))}
            {modelOptions.length > 0 && props.onOpenModelSettings && (
              <section className="pi-popover-footer-section">
                <button
                  data-pi-menu-item
                  type="button"
                  role="menuitem"
                  onClick={() => {
                    close();
                    props.onOpenModelSettings?.();
                  }}
                >
                  <span>管理模型与渠道…</span>
                  <Settings2 size={13} />
                </button>
              </section>
            )}
          </div>
        )}
        {page === "thinking" && (
          <div className="pi-model-config-options">
            <button
              className="pi-model-config-back"
              data-pi-menu-item
              type="button"
              role="menuitem"
              onClick={() => showPage("root")}
            >
              <ChevronLeft size={15} />
              <span>推理强度</span>
            </button>
            <section>
              {thinkingLevels.map((level) => {
                const selected = level === props.thinkingLevel;
                return (
                  <button
                    data-pi-menu-item
                    type="button"
                    role="menuitemradio"
                    aria-checked={selected}
                    aria-current={selected ? "true" : undefined}
                    key={level}
                    onClick={() => {
                      close(modalityRef.current === "keyboard");
                      if (!selected) void props.onThinkingLevelChange(level).catch(() => undefined);
                    }}
                  >
                    <span>{thinkingLevelLabel(level)}</span>
                    {selected && <Check size={14} />}
                  </button>
                );
              })}
            </section>
          </div>
        )}
      </AnchoredPopover>
    </>
  );
});

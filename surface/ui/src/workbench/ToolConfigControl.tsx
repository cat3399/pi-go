import { memo, useCallback, useId, useMemo, useRef, useState } from "react";
import { ChevronDown, Wrench } from "lucide-react";
import { AnchoredPopover } from "../primitives/AnchoredPopover";
import { Switch } from "../primitives/Switch";
import {
  DEFAULT_TOOL_CATALOG,
  getToolNamesForPreset,
  matchToolPreset,
  type ToolEntry,
  type ToolPreset,
} from "../tool-presets";

interface ToolConfigControlProps {
  tools: ToolEntry[];
  activeToolNames: string[];
  disabled: boolean;
  onChangeTools(toolNames: string[]): Promise<void>;
}

const PRESET_LABELS: Record<ToolPreset | "custom", string> = {
  default: "默认工具",
  full: "全部工具",
  readonly: "只读",
  none: "无工具",
  custom: "自定义",
};

const TOOL_LABELS: Record<string, string> = {
  read: "读取文件",
  edit: "编辑文件",
  write: "写入文件",
  bash: "执行命令",
  grep: "内容搜索",
  find: "文件查找",
  ls: "目录列表",
  terminal: "交互终端",
  "pi-go": "内置控制",
};

export const ToolConfigControl = memo(function ToolConfigControl(props: ToolConfigControlProps) {
  const [open, setOpen] = useState(false);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const popoverRef = useRef<HTMLDivElement>(null);
  const popoverId = useId();

  const catalog = useMemo(() => {
    if (props.tools.length > 0) return props.tools;
    const activeSet = new Set(props.activeToolNames);
    return DEFAULT_TOOL_CATALOG.map((item) => ({
      ...item,
      active: activeSet.has(item.name),
    }));
  }, [props.tools, props.activeToolNames]);

  const activeSet = useMemo(() => new Set(props.activeToolNames), [props.activeToolNames]);
  const mode = useMemo(() => matchToolPreset(props.activeToolNames), [props.activeToolNames]);
  const summaryLabel =
    mode === "custom" ? `工具 (${props.activeToolNames.length})` : PRESET_LABELS[mode];

  const close = useCallback(() => setOpen(false), []);

  const selectPreset = (preset: ToolPreset) => {
    const allowed = new Set(catalog.map((item) => item.name));
    const names = getToolNamesForPreset(preset).filter((n) => allowed.size === 0 || allowed.has(n));
    void props.onChangeTools(names).catch(() => undefined);
  };

  const toggleTool = (name: string, enabled: boolean) => {
    const next = enabled
      ? [...new Set([...props.activeToolNames, name])]
      : props.activeToolNames.filter((item) => item !== name);
    void props.onChangeTools(next).catch(() => undefined);
  };

  return (
    <>
      <button
        ref={triggerRef}
        type="button"
        className={`pi-composer-config-trigger pi-tool-config-trigger ${open ? "is-open" : ""}`}
        aria-label={`工具配置：${summaryLabel}`}
        title={`可用工具：${summaryLabel}`}
        aria-haspopup="dialog"
        aria-expanded={open}
        aria-controls={open ? popoverId : undefined}
        disabled={props.disabled}
        onClick={() => setOpen((v) => !v)}
      >
        <span className="pi-composer-config-summary">
          <Wrench size={12} strokeWidth={1.8} />
          <span className="pi-tool-config-label">{summaryLabel}</span>
        </span>
        <ChevronDown className="pi-composer-config-chevron" size={13} strokeWidth={1.7} />
      </button>
      <AnchoredPopover
        ref={popoverRef}
        anchorRef={triggerRef}
        open={open}
        id={popoverId}
        className="pi-composer-config-popover pi-tool-config-popover"
        role="dialog"
        aria-label="可用工具"
        placement="above"
        minWidth={270}
        maxHeight={420}
        onDismiss={close}
      >
        <div className="pi-tool-popover-header">
          <div className="pi-segmented-pills" role="group" aria-label="工具预设">
            {(["default", "full", "readonly", "none"] as ToolPreset[]).map((preset) => (
              <button
                key={preset}
                type="button"
                className={mode === preset ? "is-active" : ""}
                onClick={() => selectPreset(preset)}
              >
                {preset === "default"
                  ? "默认"
                  : preset === "full"
                    ? "全部"
                    : preset === "readonly"
                      ? "只读"
                      : "关闭"}
              </button>
            ))}
          </div>
        </div>
        <div className="pi-tool-popover-list">
          {catalog.map((tool) => {
            const checked = activeSet.has(tool.name);
            return (
              <div className="pi-tool-popover-row" key={tool.name}>
                <span className="pi-tool-popover-label">
                  <strong>{TOOL_LABELS[tool.name] ?? tool.name}</strong>
                  <code>{tool.name}</code>
                </span>
                <Switch
                  label={`启用工具 ${tool.name}`}
                  checked={checked}
                  disabled={props.disabled}
                  onChange={(next) => toggleTool(tool.name, next)}
                />
              </div>
            );
          })}
        </div>
      </AnchoredPopover>
    </>
  );
});

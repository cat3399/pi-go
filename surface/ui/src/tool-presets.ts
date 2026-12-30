export interface ToolEntry {
  name: string;
  description: string;
  active: boolean;
}

export type ToolPreset = "none" | "readonly" | "default" | "full";

export const PRESET_NONE: string[] = [];
export const PRESET_READONLY: string[] = ["read", "grep", "find", "ls"];
export const PRESET_DEFAULT: string[] = ["read", "bash", "edit", "write", "terminal", "pi-go"];
export const PRESET_FULL: string[] = ["bash", "read", "edit", "write", "grep", "find", "ls", "terminal", "pi-go"];

export const DEFAULT_TOOL_CATALOG: Omit<ToolEntry, "active">[] = [
  { name: "read", description: "读取文件内容与目录" },
  { name: "edit", description: "精确修改已有文件" },
  { name: "write", description: "创建或覆盖写入文件" },
  { name: "bash", description: "执行 Shell 命令" },
  { name: "grep", description: "按正则或关键字搜索内容" },
  { name: "find", description: "按名称与路径查找文件" },
  { name: "ls", description: "列出目录条目详情" },
  { name: "terminal", description: "管理持久交互式终端会话" },
  { name: "pi-go", description: "读取内置文档、环境与溢出归档" },
];

const BUILTIN_TOOL_NAMES = new Set(PRESET_FULL);

function sortedKey(names: string[]): string {
  return [...new Set(names.filter((n) => BUILTIN_TOOL_NAMES.has(n)))].sort().join(",");
}

export function matchToolPreset(activeNames: string[]): ToolPreset | "custom" {
  if (activeNames.length === 0) return "none";
  const key = sortedKey(activeNames);
  if (key === sortedKey(PRESET_DEFAULT)) return "default";
  if (key === sortedKey(PRESET_FULL)) return "full";
  if (key === sortedKey(PRESET_READONLY)) return "readonly";
  return "custom";
}

export function getPresetFromTools(tools: ToolEntry[]): ToolPreset {
  const activeNames = tools.filter((tool) => tool.active).map((tool) => tool.name);
  const matched = matchToolPreset(activeNames);
  return matched === "custom" ? "default" : matched;
}

export function getToolNamesForPreset(preset: ToolPreset): string[] {
  if (preset === "none") return [...PRESET_NONE];
  if (preset === "readonly") return [...PRESET_READONLY];
  if (preset === "full") return [...PRESET_FULL];
  return [...PRESET_DEFAULT];
}

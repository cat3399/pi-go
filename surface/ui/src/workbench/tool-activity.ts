import type { AgentMessage, MessageContentBlock } from "../contracts";

export function recordValue(value: unknown): Record<string, unknown> | null {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : null;
}

export function inputString(input: Record<string, unknown>, key: string): string {
  return typeof input[key] === "string" ? input[key] as string : "";
}

export type ProcessGroupName = "bash" | "edit" | "read" | "search" | "web";
type Definition = { group: ProcessGroupName | null; verb: string; card: string };
const definitions: Record<string, Definition> = {
  read: { group: "read", verb: "读取", card: "文件" },
  list: { group: "read", verb: "读取目录", card: "目录" },
  write: { group: "edit", verb: "写入", card: "写入" },
  edit: { group: "edit", verb: "编辑", card: "编辑" },
  delete: { group: "edit", verb: "删除", card: "删除" },
  move: { group: "edit", verb: "移动", card: "移动" },
  search: { group: "search", verb: "搜索", card: "搜索" },
  find: { group: "search", verb: "查找", card: "查找" },
  "web-search": { group: "web", verb: "搜索网页", card: "网页搜索" },
  fetch: { group: "web", verb: "访问", card: "网页" },
  execute: { group: "bash", verb: "运行", card: "Shell" },
  terminal: { group: null, verb: "打开终端", card: "终端" },
  think: { group: null, verb: "思考", card: "思考" },
};
const nativeOperations = new Map([["bash", "execute"], ["ls", "list"], ["grep", "search"]]);

export interface FileChange {
  name: string;
  input: Record<string, unknown>;
  details: Record<string, unknown>;
}

function descriptor(block: MessageContentBlock, result?: AgentMessage) {
  const name = String(block.toolName || block.name || "tool");
  const details = recordValue(result?.details) ?? {};
  const activity = recordValue(details.activity) ?? {};
  const operation = inputString(activity, "operation") || nativeOperations.get(name) || name;
  const definition = Object.prototype.hasOwnProperty.call(definitions, operation) ? definitions[operation]! : { group: null, verb: "调用", card: name };
  return { name, details, activity, operation, definition };
}

export function toolGroup(block: MessageContentBlock, result?: AgentMessage) {
  return descriptor(block, result).definition.group;
}

// Resolve one display model for a tool's initial call, progress and final
// result. Older tool records have input and details but no activity metadata.
export function toolActivity(block: MessageContentBlock, result?: AgentMessage) {
  const { name, details, activity, operation, definition } = descriptor(block, result);
  const input = recordValue(activity.input) ?? recordValue(block.input) ?? recordValue(block.arguments) ?? {};
  const field = (key: string) => inputString(activity, key) || inputString(input, key);
  const title = inputString(activity, "title");
  const path = field("path");
  const command = field("command");
  const query = field("query") || field("pattern");
  const terminalId = operation === "terminal" ? inputString(details, "terminalId") || field("id") : "";
  const start = Number(activity.startLine ?? input.offset ?? 0);
  const end = Number(activity.endLine ?? (start > 0 && Number(input.limit) > 0 ? start + Number(input.limit) - 1 : 0));
  const lines = start > 0 ? `:${start}${end > start ? `–${end}` : ""}` : "";
  const location = path && (definition.group === "read" ? path + lines : path);
  const target = command || (field("destination") ? [path, field("destination")].filter(Boolean).join(" → ") : "")
    || [query, location || field("url")].filter(Boolean).join(" · ") || terminalId || title || (operation === "list" ? "." : name);
  const changes: FileChange[] = [];
  if (Array.isArray(activity.changes)) {
    for (const value of activity.changes) {
      const change = recordValue(value);
      if (!change || typeof change.patch !== "string") continue;
      changes.push({ name: "edit", input: { path: change.path || path }, details: { patch: change.patch } });
    }
  }
  if (!changes.length && (typeof details.patch === "string" || typeof details.diff === "string"
      || Array.isArray(input.edits) || (operation === "write" && typeof input.content === "string"))) {
    changes.push({ name: operation, input, details });
  }
  const matches = activity.matches ?? details.matches;
  const exitCode = activity.exitCode ?? details.exitCode;
  const status = inputString(details, "status");
  const background = details.background === true || status === "background";
  return {
    ...definition, target, title, input, command, terminalId, changes, query, path,
    file: operation === "read" ? path : "",
    deferredOutput: activity.deferredOutput === true && !result?.partial && !result?.isError,
    markdownOutput: activity.outputFormat === "markdown",
    background,
    status,
    matches: typeof matches === "number" ? matches : null,
    exitCode: typeof exitCode === "number" ? exitCode : null,
    truncated: Boolean(activity.truncated || details.truncated),
    verb: operation === "terminal"
      ? "终端"
      : result && !result.partial
        ? "已" + definition.verb
        : background
          ? "后台" + definition.verb
          : "正在" + definition.verb,
  };
}

export function orphanToolCallBlock(message: AgentMessage): MessageContentBlock | null {
  if (message.role !== "toolResult") return null;
  const details = recordValue(message.details);
  const activity = recordValue(details?.activity);
  if (!activity) return null;
  return {
    type: "toolCall",
    id: typeof message.toolCallId === "string" ? message.toolCallId : "",
    name: typeof message.toolName === "string" ? message.toolName : "",
    arguments: recordValue(activity.input) ?? {},
  };
}

export type GroupedToolRun =
  | { kind: "group"; group: ProcessGroupName; blocks: MessageContentBlock[]; startIndex: number }
  | { kind: "block"; block: MessageContentBlock; index: number };

// Only fold consecutive same-group tool calls into a secondary ProcessGroup
// when there are at least two calls; a single call renders directly.
export function partitionToolBlocks(
  blocks: MessageContentBlock[],
  resultFor: (block: MessageContentBlock) => AgentMessage | undefined,
): GroupedToolRun[] {
  const runs: GroupedToolRun[] = [];
  for (let index = 0; index < blocks.length;) {
    const block = blocks[index];
    if (!block) {
      index += 1;
      continue;
    }
    const group = block.type === "toolCall" ? toolGroup(block, resultFor(block)) : null;
    if (group) {
      const startIndex = index;
      const grouped: MessageContentBlock[] = [];
      while (index < blocks.length) {
        const candidate = blocks[index];
        if (!candidate || candidate.type !== "toolCall" || toolGroup(candidate, resultFor(candidate)) !== group) break;
        grouped.push(candidate);
        index += 1;
      }
      if (grouped.length > 1) {
        runs.push({ kind: "group", group, blocks: grouped, startIndex });
      } else if (grouped[0]) {
        runs.push({ kind: "block", block: grouped[0], index: startIndex });
      }
      continue;
    }
    runs.push({ kind: "block", block, index });
    index += 1;
  }
  return runs;
}

// Highlight literal hits without evaluating model-supplied regular expressions.
export function matchSegments(value: string, query: string): string[] {
  if (!query || value.length > 64_000) return [value];
  const parts = value.split(query);
  return parts.length > 512 ? [value] : parts;
}

import type { AgentMessage, MessageContentBlock, TokenUsageInfo } from "../contracts";

function validTokenCount(value: unknown): value is number {
  return typeof value === "number" && Number.isFinite(value) && value >= 0;
}

export function assistantUsage(message: AgentMessage | null | undefined): TokenUsageInfo | null {
  if (
    message?.role !== "assistant"
    || message.stopReason === "aborted"
    || message.stopReason === "error"
  ) return null;

  const usage = message.usage;
  if (
    !usage
    || !validTokenCount(usage.input)
    || !validTokenCount(usage.output)
    || !validTokenCount(usage.cacheRead)
    || !validTokenCount(usage.cacheWrite)
  ) return null;

  const componentTotal = usage.input + usage.output + usage.cacheRead + usage.cacheWrite;
  const reportedTotal = validTokenCount(usage.totalTokens) ? usage.totalTokens : componentTotal;
  return reportedTotal > 0 || componentTotal > 0 ? usage : null;
}

export function assistantResponseKey(message: AgentMessage | null | undefined): string | null {
  if (message?.role !== "assistant") return null;
  const timestamp = message.timestamp;
  if (typeof timestamp !== "number" || !Number.isFinite(timestamp)) return null;
  return JSON.stringify([
    timestamp,
    typeof message.provider === "string" ? message.provider : "",
    typeof message.api === "string" ? message.api : "",
    typeof message.model === "string" ? message.model : "",
  ]);
}

export interface LatestAssistantUsageInfo {
  usage: TokenUsageInfo;
  responseKey: string | null;
}

export function latestAssistantUsageInfo(
  messages: AgentMessage[],
  streamingMessage?: AgentMessage | null,
): LatestAssistantUsageInfo | null {
  const streamingUsage = assistantUsage(streamingMessage);
  if (streamingUsage) {
    return { usage: streamingUsage, responseKey: assistantResponseKey(streamingMessage) };
  }
  for (let index = messages.length - 1; index >= 0; index--) {
    const usage = assistantUsage(messages[index]);
    if (usage) return { usage, responseKey: assistantResponseKey(messages[index]) };
  }
  return null;
}

export function latestAssistantUsage(
  messages: AgentMessage[],
  streamingMessage?: AgentMessage | null,
): TokenUsageInfo | null {
  return latestAssistantUsageInfo(messages, streamingMessage)?.usage ?? null;
}

export function messageText(message: AgentMessage | null | undefined): string {
  if (!message) return "";
  if (message.role === "bashExecution" && typeof message.output === "string") return message.output;
  if (typeof message.content === "string") return message.content;
  if (!Array.isArray(message.content)) return "";
  return message.content
    .filter((block): block is MessageContentBlock => block?.type === "text")
    .map((block) => typeof block.text === "string" ? block.text : "")
    .filter(Boolean)
    .join("\n");
}

export function messageToolNames(message: AgentMessage): string[] {
  if (!Array.isArray(message.content)) return [];
  return message.content
    .filter((block) => block?.type === "toolCall")
    .map((block) => {
      if (typeof block.toolName === "string") return block.toolName;
      if (typeof block.name === "string") return block.name;
      return "";
    })
    .filter(Boolean);
}

export const ENVIRONMENT_CHANGE_CUSTOM_TYPE = "pi-go.environment-change.v1";
export const EXECUTION_CONTEXT_CUSTOM_TYPE = "pi-go.execution-context";

export interface EnvironmentChangeRecordData {
  environmentId: string;
  cwd: string;
  source?: string;
  sourceLabel?: string;
}

export function environmentChangeSourceLabel(source: unknown): string | undefined {
  if (typeof source !== "string") return undefined;
  const trimmed = source.trim();
  if (!trimmed) return undefined;
  switch (trimmed.toLowerCase()) {
    case "user":
      return "手动";
    case "agent":
      return "Agent";
    case "fork":
      return "派生";
    default:
      return trimmed;
  }
}

export function parseEnvironmentChangeMessage(message: AgentMessage): EnvironmentChangeRecordData | null {
  if (message.role !== "custom" || message.customType !== ENVIRONMENT_CHANGE_CUSTOM_TYPE) return null;
  const details = message.details && typeof message.details === "object" && !Array.isArray(message.details)
    ? (message.details as Record<string, unknown>)
    : null;
  let environmentId = typeof details?.environmentId === "string" ? details.environmentId.trim() : "";
  let cwd = typeof details?.cwd === "string" ? details.cwd.trim() : "";
  const source = typeof details?.source === "string" ? details.source.trim() : "";
  if (!environmentId && !cwd) {
    const text = messageText(message).trim();
    const match = /^\[?Execution environment switched to ([^\s()]+)(?:\s*\(cwd:\s*(.+?)\))?\]?$/i.exec(text);
    if (match) {
      environmentId = match[1]?.trim() ?? "";
      cwd = match[2]?.trim() ?? "";
    }
  }
  const sourceLabel = environmentChangeSourceLabel(source);
  return {
    environmentId,
    cwd,
    ...(source ? { source } : {}),
    ...(sourceLabel ? { sourceLabel } : {}),
  };
}

export function visibleMessage(message: AgentMessage): boolean {
  if (message.role === "toolResult") return false;
  if (message.role === "custom") {
    if (message.customType === EXECUTION_CONTEXT_CUSTOM_TYPE) return false;
    return message.display !== false;
  }
  return message.role === "user" || message.role === "assistant" || message.role === "bashExecution";
}

export function sameUserText(message: AgentMessage | undefined, text: string): boolean {
  return message?.role === "user" && messageText(message) === text;
}

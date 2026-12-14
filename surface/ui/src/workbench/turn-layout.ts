import type { AgentMessage, HistoryRun, MessageContentBlock } from "../contracts";
import { messageText } from "./message.ts";

export interface TurnMessageItem {
  message: AgentMessage;
  entryId?: string;
  pending?: boolean;
}

export function displayableAssistantBlocks(message: AgentMessage): MessageContentBlock[] {
  const blocks = Array.isArray(message.content) ? message.content : [];
  return blocks.filter((block) => !(
    block.type === "thinking"
    && typeof block.thinking === "string"
    && block.thinking.trim() === ""
  ));
}

function isFinalAnswerBlock(block: MessageContentBlock): boolean {
  return block.type === "text" || block.type === "image";
}

export function splitFinalAssistant(message: AgentMessage): { answer: AgentMessage | null; process: AgentMessage | null } {
  if (!Array.isArray(message.content)) {
    return {
      answer: (messageText(message).trim() || message.stopReason === "error") ? message : null,
      process: null,
    };
  }
  const blocks = displayableAssistantBlocks(message);
  let lastProcessIndex = -1;
  for (let index = blocks.length - 1; index >= 0; index -= 1) {
    const block = blocks[index];
    if (block && !isFinalAnswerBlock(block)) {
      lastProcessIndex = index;
      break;
    }
  }
  const processBlocks = lastProcessIndex < 0 ? [] : blocks.slice(0, lastProcessIndex + 1);
  const answerBlocks = lastProcessIndex < 0 ? blocks : blocks.slice(lastProcessIndex + 1);
  return {
    answer: answerBlocks.length > 0 || message.stopReason === "error"
      ? { ...message, content: answerBlocks }
      : null,
    process: processBlocks.length > 0
      ? { ...message, content: processBlocks }
      : null,
  };
}

export function hasEntriesAfterTurnResult(
  run: HistoryRun | undefined,
  tail: TurnMessageItem[],
  result: TurnMessageItem | undefined,
): boolean {
  if (!result) return false;
  if (run && result.entryId && run.lastEntryId && run.lastEntryId !== result.entryId) {
    return true;
  }
  if (!result.entryId) return false;
  const index = tail.findIndex((item) => item.entryId === result.entryId);
  return index >= 0 && index < tail.length - 1;
}

// A promoted turn.result is only rendered below the process fold when it is
// strictly the latest item of the turn. While an active turn is streaming a
// newer message, compacting, or has appended newer entries after turn.result
// (e.g. async subagent or background task wakeups), keep turn.result inline in
// chronological order inside processMessages so newer content never renders
// above older content.
export function isTurnResultSuperseded(options: {
  active: boolean;
  busy: boolean;
  compacting: boolean;
  showStreaming: boolean;
  run?: HistoryRun;
  tail: TurnMessageItem[];
  result?: TurnMessageItem;
}): boolean {
  if (!options.result || !options.active) return false;
  if (options.showStreaming || options.compacting) return true;
  return options.busy && hasEntriesAfterTurnResult(options.run, options.tail, options.result);
}

export function resolveTurnProcessMessages(
  tail: TurnMessageItem[],
  result: TurnMessageItem | undefined,
  resultSuperseded: boolean,
  hasNewerDetail = false,
): TurnMessageItem[] {
  if (resultSuperseded) {
    if (result && !hasNewerDetail && (!result.entryId || !tail.some((item) => item.entryId === result.entryId))) {
      const firstPending = tail.findIndex((item) => item.pending);
      if (firstPending >= 0) {
        return [...tail.slice(0, firstPending), result, ...tail.slice(firstPending)];
      }
      return [...tail, result];
    }
    return tail;
  }
  const items = tail.filter((item) => item.entryId !== result?.entryId || !item.entryId);
  const fullFinal = result && tail.find((item) => item.entryId === result?.entryId);
  const finalProcess = fullFinal && splitFinalAssistant(fullFinal.message).process;
  if (finalProcess) items.push({ ...fullFinal, message: finalProcess });
  return items;
}

export function isActiveTurnBusy(options: {
  isActiveTurn: boolean;
  busy: boolean;
  compacting: boolean;
  hasStreaming: boolean;
  hasRunningTools: boolean;
  run?: HistoryRun;
  tail: TurnMessageItem[];
  result?: TurnMessageItem;
}): boolean {
  if (!options.isActiveTurn || !options.busy || options.compacting) return false;
  if (!options.result || options.hasStreaming || options.hasRunningTools) return true;
  return hasEntriesAfterTurnResult(options.run, options.tail, options.result);
}

import type { AgentMessage, HistoryRun } from "../contracts";
import type { ApplicationDataStore } from "./application-data";
import type { TurnMessageItem } from "./turn-layout";
import { hasNewer, type HistoryWindow, type RunDetailWindow } from "./timeline-window.ts";

export interface ConversationTurn {
  id: string;
  run?: HistoryRun;
  detail?: RunDetailWindow;
  anchor: TurnMessageItem;
  result?: TurnMessageItem;
  tail: TurnMessageItem[];
  followsLive: boolean;
}

function sameMessage(left: TurnMessageItem | undefined, right: TurnMessageItem | undefined): boolean {
  if (left === right) return true;
  return !!left && !!right && left.message === right.message && left.entryId === right.entryId && left.pending === right.pending;
}

function sameTurn(left: ConversationTurn, right: ConversationTurn): boolean {
  return left.run === right.run && left.detail === right.detail && left.followsLive === right.followsLive
    && sameMessage(left.anchor, right.anchor) && sameMessage(left.result, right.result)
    && left.tail.length === right.tail.length && left.tail.every((item, i) => sameMessage(item, right.tail[i]));
}

// Project both resources into one ordered transcript. Keep the grouping for
// inline disclosure, editing and tool/result matching; wire pages are not rows.
export function projectTimeline(data: ApplicationDataStore, sessionId: string, window: HistoryWindow | null,
  messages: AgentMessage[], entryIds: string[], previous: ReadonlyMap<string, ConversationTurn>) {
  const turns: ConversationTurn[] = [], leading: TurnMessageItem[] = [];
  const generation = window?.version.generation ?? "";
  const messagesByID = new Map(messages.map((message, index) => [entryIds[index], message]));
  const covered = new Set<string>();
  for (const run of window?.pages.flatMap(page => page.runs) ?? []) {
    const header = messagesByID.get(run.header.id);
    if (!header) continue;
    covered.add(run.header.id);
    if (run.result) covered.add(run.result.id);
    const detail = data.runDetails(sessionId, run.id);
    const tail = (detail?.pages.flatMap(page => page.items) ?? []).flatMap(item => {
      covered.add(item.node.id);
      const message = data.messageFor(sessionId, generation, item);
      return message && item.node.id !== run.header.id ? [{ message, entryId: item.node.id }] : [];
    });
    const final = run.result && messagesByID.get(run.result.id);
    turns.push({ id: run.id, run, detail, anchor: { message: header, entryId: run.header.id }, tail,
      result: final && run.result ? { message: final, entryId: run.result.id } : undefined,
      followsLive: data.runFollowsLive(sessionId, run.id) });
  }
  // Only unsettled live messages need provisional groups. A disconnected
  // historical process cannot receive a pending or streaming suffix.
  for (let index = 0; index < messages.length; index++) {
    const entryId = entryIds[index], message = messages[index]!;
    if (entryId && covered.has(entryId)) continue;
    const item = { message, entryId, pending: true };
    const last = turns.at(-1);
    if (message.role === "user") turns.push({ id: entryId || String(message.id ?? `live-${index}`), anchor: item, tail: [], followsLive: true });
    else if (!last) leading.push(item);
    else if (last.followsLive) last.tail.push(item);
  }
  const cache = new Map<string, ConversationTurn>();
  for (const candidate of turns) {
    const old = previous.get(candidate.id);
    cache.set(candidate.id, old && sameTurn(old, candidate) ? old : candidate);
  }
  const atHead = !window?.preview && !hasNewer(window) && !window?.latestAvailable;
  const activeTurnIndex = atHead ? turns.length - 1 : -1;
  const last = turns.at(-1);
  const followsLive = atHead && window?.following !== false && (!last || last.followsLive);
  // A completed answer below a partially expanded process is still the end
  // of the conversation. A gap in that process is not a gap after the answer.
  const finalVisible = last?.result && last.result.entryId === last.run?.lastEntryId;
  const connected = atHead && (!!finalVisible || !hasNewer(last?.detail));
  return { turns: [...cache.values()], cache, leading, activeTurnIndex, followsLive, connected };
}

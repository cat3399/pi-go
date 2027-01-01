import type { ScrollPosition } from "./application-data";

function findVisiblePositionTarget(transcript: HTMLElement, bounds: DOMRect | { top: number; bottom: number }): HTMLElement | undefined {
  const inner = (transcript as { firstElementChild?: Element | null }).firstElementChild;
  const blocks = inner?.children;
  if (blocks && blocks.length > 0 && typeof blocks[0]?.getBoundingClientRect === "function") {
    let lo = 0;
    let hi = blocks.length - 1;
    while (lo < hi) {
      const mid = (lo + hi) >> 1;
      const box = blocks[mid]!.getBoundingClientRect();
      if (box.bottom <= bounds.top + 8) lo = mid + 1;
      else hi = mid;
    }
    for (let index = lo; index < blocks.length; index++) {
      const block = blocks[index] as HTMLElement | undefined;
      if (!block) continue;
      const blockBox = block.getBoundingClientRect();
      if (blockBox.top >= bounds.bottom) break;
      if (blockBox.bottom <= bounds.top + 8) continue;
      if (
        (block.dataset?.entryId || block.dataset?.runSummary)
        && blockBox.bottom > bounds.top + 8
        && blockBox.top < bounds.bottom
      ) {
        return block;
      }
      if (typeof block.querySelectorAll === "function") {
        const candidates = block.querySelectorAll<HTMLElement>("[data-entry-id], [data-run-summary]");
        for (let i = 0; i < candidates.length; i++) {
          const item = candidates[i]!;
          const box = item.getBoundingClientRect();
          if (box.bottom > bounds.top + 8 && box.top < bounds.bottom) return item;
        }
      }
    }
    return undefined;
  }

  const all = transcript.querySelectorAll<HTMLElement>("[data-entry-id], [data-run-summary]");
  for (let i = 0; i < all.length; i++) {
    const item = all[i]!;
    const box = item.getBoundingClientRect();
    if (box.bottom > bounds.top + 8 && box.top < bounds.bottom) return item;
  }
  return undefined;
}

// Sample only at a page commit. Protect both the process entries and their
// enclosing run: the overview may be trimmed while reading deep inside a tool.
export function visibleTranscriptEntries(transcript: HTMLElement, bottom: number, runId?: string, bufferScreens = 0): Set<string> {
  const ids = new Set<string>();
  const top = transcript.getBoundingClientRect().top;
  // Don't evict the opposite read-ahead band as soon as a tall image pushes
  // it just beyond the composer. Reversing direction should not reveal a gap.
  const margin = Math.max(0, bottom - top) * bufferScreens;
  const intersects = (element: Element) => {
    const box = element.getBoundingClientRect();
    return box.bottom > top - margin && box.top < bottom + margin;
  };
  if (runId) {
    // The user header and final answer are independent of body pagination.
    // Treating the header as a visible process row would pin page zero forever.
    const selector = `[data-run-id="${CSS.escape(runId)}"] .pi-turn-process-body :is([data-entry-id], [data-tool-result])`;
    for (const entry of transcript.querySelectorAll<HTMLElement>(selector)) {
      if (!intersects(entry)) continue;
      if (entry.dataset.entryId) ids.add(entry.dataset.entryId);
      if (entry.dataset.toolResult) ids.add(entry.dataset.toolResult);
    }
  } else {
    for (const run of transcript.querySelectorAll<HTMLElement>("[data-run-id]")) {
      if (intersects(run)) ids.add(run.dataset.runId!);
    }
  }
  return ids;
}

// The entry itself does not move when a lazy image *inside* a long answer
// finishes loading. Track the last media boundary above the reading line as
// well. An image still in view grows downwards; don't follow its lower edge.
const mediaSelector = ".pi-message-image-button, .pi-markdown img, .pi-markdown-image-status";

export function captureTranscriptPosition(transcript: HTMLElement, bottom: boolean, preferBody?: HTMLElement): ScrollPosition {
  if (bottom) {
    return { entryId: "", offset: 0, bottom: true };
  }
  const bounds = transcript.getBoundingClientRect();
  const bodyEntry = preferBody && [...preferBody.querySelectorAll<HTMLElement>("[data-entry-id]")].find(el => {
    const box = el.getBoundingClientRect();
    return box.bottom > bounds.top + 8 && box.top < bounds.bottom;
  });
  const element = bodyEntry ?? findVisiblePositionTarget(transcript, bounds);
  const part = element?.dataset.messagePart;
  const offset = (element?.getBoundingClientRect().top ?? bounds.top) - bounds.top;
  let media: ScrollPosition["media"];
  if (element && offset < 0 && element.querySelectorAll) {
    const items = element.querySelectorAll<HTMLElement>(mediaSelector);
    for (let index = 0; index < items.length; index++) {
      const edge = items[index]!.getBoundingClientRect().bottom - bounds.top;
      if (edge > 8) break;
      media = { index, offset: edge };
    }
  }
  return {
    entryId: element?.dataset.entryId ?? element?.dataset.runSummary ?? "",
    target: element?.dataset.runSummary ? "process" : undefined,
    messagePart: part === "process" || part === "message" ? part : undefined,
    offset, media, bottom,
  };
}

export function transcriptPositionTarget(transcript: HTMLElement, position: ScrollPosition): HTMLElement | undefined {
  if (!position.entryId) return undefined;
  if (
    typeof transcript.querySelector === "function"
    && typeof CSS !== "undefined"
    && typeof CSS.escape === "function"
  ) {
    const escapedId = CSS.escape(position.entryId);
    if (position.target === "process") {
      return transcript.querySelector<HTMLElement>(`[data-run-summary="${escapedId}"]`) ?? undefined;
    }
    if (position.messagePart) {
      return transcript.querySelector<HTMLElement>(
        `[data-entry-id="${escapedId}"][data-message-part="${CSS.escape(position.messagePart)}"]`,
      ) ?? undefined;
    }
    return transcript.querySelector<HTMLElement>(`[data-entry-id="${escapedId}"]`) ?? undefined;
  }
  if (position.target === "process") {
    return [...transcript.querySelectorAll<HTMLElement>("[data-run-summary]")]
      .find((element) => element.dataset.runSummary === position.entryId);
  }
  // One durable assistant entry can appear as both a process prefix and its
  // final answer. Restoring by entry ID alone would jump to the earlier copy.
  return [...transcript.querySelectorAll<HTMLElement>("[data-entry-id]")]
    .find((element) => element.dataset.entryId === position.entryId
      && (!position.messagePart || element.dataset.messagePart === position.messagePart));
}

export function restoreTranscriptPosition(transcript: HTMLElement, position: ScrollPosition): boolean {
  if (position.bottom) {
    if (transcript.scrollHeight - transcript.clientHeight - transcript.scrollTop > 0.5) transcript.scrollTop = transcript.scrollHeight;
    return true;
  }
  const element = transcriptPositionTarget(transcript, position);
  if (!element) return false;
  const media = position.media && element.querySelectorAll<HTMLElement>(mediaSelector)[position.media.index];
  const target = media && position.media
    ? media.getBoundingClientRect().bottom - position.media.offset
    : element.getBoundingClientRect().top - position.offset;
  const delta = target - transcript.getBoundingClientRect().top;
  if (Math.abs(delta) > 0.5) transcript.scrollTop += delta;
  return true;
}

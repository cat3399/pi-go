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

export function captureTranscriptPosition(transcript: HTMLElement, bottom: boolean): ScrollPosition {
  if (bottom) {
    return { entryId: "", offset: 0, bottom: true };
  }
  const bounds = transcript.getBoundingClientRect();
  const element = findVisiblePositionTarget(transcript, bounds);
  const part = element?.dataset.messagePart;
  return {
    entryId: element?.dataset.entryId ?? element?.dataset.runSummary ?? "",
    target: element?.dataset.runSummary ? "process" : undefined,
    messagePart: part === "process" || part === "message" ? part : undefined,
    offset: (element?.getBoundingClientRect().top ?? bounds.top) - bounds.top,
    bottom,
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
  const delta = element.getBoundingClientRect().top - transcript.getBoundingClientRect().top - position.offset;
  if (Math.abs(delta) > 0.5) transcript.scrollTop += delta;
  return true;
}

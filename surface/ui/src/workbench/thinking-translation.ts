import { useCallback, useEffect, useMemo, useRef, useState, type RefObject } from "react";
import type { TranslationSettingsView, TranslationTranslateRequest, TranslationTranslateResult } from "../contracts";

export type TranslateThinkingFn = (
  request: TranslationTranslateRequest,
  signal?: AbortSignal,
) => Promise<TranslationTranslateResult>;

export interface RegisteredThinkingBlock {
  node: HTMLElement;
  blockKey: string;
  turnId: string;
  text: string;
  textHash: string;
  streaming: boolean;
}

export interface ThinkingTranslationMenuState {
  blockKey: string;
  turnId: string;
  text: string;
  point?: { x: number; y: number };
  anchor: HTMLElement | null;
}

const maxConcurrentTranslations = 3;
const fencedCodePattern = /```[\s\S]*?```/g;
const inlineCodePattern = /`[^`\n]+`/g;
const urlPattern = /https?:\/\/\S+/g;

export function hashThinkingText(value: string): string {
  let h1 = 0x811c9dc5;
  let h2 = 0x9e3779b9;
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    h1 ^= code;
    h1 = Math.imul(h1, 0x01000193);
    h2 ^= code + i;
    h2 = Math.imul(h2, 0x85ebca6b);
  }
  return `${(h1 >>> 0).toString(16).padStart(8, "0")}${(h2 >>> 0).toString(16).padStart(8, "0")}`;
}

export function thinkingBlockKey(identity: string, textHash: string): string {
  return `${identity || "anon"}::${textHash}`;
}

export function isAbortError(error: unknown): boolean {
  if (!error || typeof error !== "object") return false;
  const candidate = error as { name?: string; message?: string };
  if (candidate.name === "AbortError") return true;
  const message = typeof candidate.message === "string" ? candidate.message.toLowerCase() : "";
  return message.includes("context canceled") || message.includes("aborted") || message.includes("cancelled");
}

export function alreadyInTargetLanguage(text: string, targetLang: string): boolean {
  const stripped = text
    .replace(fencedCodePattern, " ")
    .replace(inlineCodePattern, " ")
    .replace(urlPattern, " ");
  let total = 0;
  let han = 0;
  let kana = 0;
  let hangul = 0;
  let cyrillic = 0;
  let asciiLatin = 0;
  let nonAsciiLatin = 0;
  for (const ch of stripped) {
    if (!/\p{L}/u.test(ch)) continue;
    total += 1;
    if (/\p{Script=Han}/u.test(ch)) han += 1;
    else if (/[\p{Script=Hiragana}\p{Script=Katakana}]/u.test(ch)) kana += 1;
    else if (/\p{Script=Hangul}/u.test(ch)) hangul += 1;
    else if (/\p{Script=Cyrillic}/u.test(ch)) cyrillic += 1;
    else if ((ch >= "a" && ch <= "z") || (ch >= "A" && ch <= "Z")) asciiLatin += 1;
    else if (/\p{Script=Latin}/u.test(ch)) nonAsciiLatin += 1;
  }
  if (total < 8) return false;
  if (targetLang === "zh-CN" || targetLang === "zh-TW") {
    return han / total >= 0.45 && kana / total < 0.08 && hangul / total < 0.08;
  }
  if (targetLang === "ja") return kana / total >= 0.18;
  if (targetLang === "ko") return hangul / total >= 0.35;
  if (targetLang === "ru") return cyrillic / total >= 0.55;
  if (targetLang === "en") return nonAsciiLatin === 0 && asciiLatin / total >= 0.92;
  return false;
}

function isElementInViewport(node: HTMLElement, root: HTMLElement | null): boolean {
  const rect = node.getBoundingClientRect();
  if (rect.width === 0 && rect.height === 0) return false;
  if (!root) {
    return rect.bottom > 0 && rect.top < window.innerHeight;
  }
  const bounds = root.getBoundingClientRect();
  return rect.bottom > bounds.top && rect.top < bounds.bottom;
}

interface QueuedTranslation {
  blockKey: string;
  turnId: string;
  text: string;
  textHash: string;
  skipSameLanguage: boolean;
  requireVisible: boolean;
}

export function useThinkingTranslation({
  sessionId,
  settings,
  translate,
  viewportRef,
}: {
  sessionId: string;
  settings?: TranslationSettingsView | null;
  translate?: TranslateThinkingFn;
  viewportRef: RefObject<HTMLDivElement | null>;
}) {
  const enabled = Boolean(settings?.enabled && translate);
  const fingerprint = settings?.fingerprint ?? "";
  const targetLang = settings?.targetLang ?? "zh-CN";

  const [translations, setTranslations] = useState<Map<string, string>>(() => new Map());
  const [visibleBlocks, setVisibleBlocks] = useState<Set<string>>(() => new Set());
  const [activeTurns, setActiveTurns] = useState<Set<string>>(() => new Set());
  const [pendingKeys, setPendingKeys] = useState<Set<string>>(() => new Set());
  const [notice, setNotice] = useState("");
  const [menu, setMenu] = useState<ThinkingTranslationMenuState | null>(null);

  const translateRef = useRef(translate);
  translateRef.current = translate;
  const fingerprintRef = useRef(fingerprint);
  fingerprintRef.current = fingerprint;
  const targetLangRef = useRef(targetLang);
  targetLangRef.current = targetLang;
  const enabledRef = useRef(enabled);
  enabledRef.current = enabled;

  const translationsRef = useRef(translations);
  translationsRef.current = translations;
  const visibleBlocksRef = useRef(visibleBlocks);
  visibleBlocksRef.current = visibleBlocks;
  const activeTurnsRef = useRef(activeTurns);
  activeTurnsRef.current = activeTurns;

  const hiddenInTurnRef = useRef<Set<string>>(new Set());
  const failedInTurnRef = useRef<Set<string>>(new Set());
  const registeredRef = useRef<Map<string, RegisteredThinkingBlock>>(new Map());
  const nodeToKeyRef = useRef<WeakMap<Element, string>>(new WeakMap());
  const intersectingRef = useRef<Set<string>>(new Set());
  const inFlightRef = useRef<Map<string, { controller: AbortController; turnId: string }>>(new Map());
  const queueRef = useRef<QueuedTranslation[]>([]);
  const observerRef = useRef<IntersectionObserver | null>(null);
  const noticeTimerRef = useRef<number | null>(null);
  const generationRef = useRef(0);

  const showNotice = useCallback((message: string) => {
    if (noticeTimerRef.current !== null) window.clearTimeout(noticeTimerRef.current);
    setNotice(message);
    if (message) {
      noticeTimerRef.current = window.setTimeout(() => {
        noticeTimerRef.current = null;
        setNotice("");
      }, 3600);
    }
  }, []);

  const syncPendingKeys = useCallback(() => {
    const next = new Set<string>(inFlightRef.current.keys());
    for (const item of queueRef.current) next.add(item.blockKey);
    setPendingKeys(next);
  }, []);

  const cacheSlot = (fp: string, textHash: string) => `${fp}::${textHash}`;

  const pumpQueueRef = useRef<() => void>(() => undefined);

  const startJob = useCallback((job: QueuedTranslation) => {
    const fn = translateRef.current;
    const fp = fingerprintRef.current;
    if (!fn || !enabledRef.current) return;
    const slot = cacheSlot(fp, job.textHash);
    if (translationsRef.current.has(slot)) {
      setVisibleBlocks((prev) => {
        if (prev.has(job.blockKey)) return prev;
        const next = new Set(prev);
        next.add(job.blockKey);
        return next;
      });
      return;
    }
    const controller = new AbortController();
    const runGeneration = generationRef.current;
    inFlightRef.current.set(job.blockKey, { controller, turnId: job.turnId });
    syncPendingKeys();

    void fn({ text: job.text, skipSameLanguage: job.skipSameLanguage }, controller.signal)
      .then((result) => {
        if (generationRef.current !== runGeneration || controller.signal.aborted) return;
        if (result.skipped) {
          failedInTurnRef.current.add(job.blockKey);
          return;
        }
        const translated = typeof result.text === "string" ? result.text.trim() : "";
        if (!translated) return;
        setTranslations((prev) => {
          const next = new Map(prev);
          next.set(slot, translated);
          return next;
        });
        if (!hiddenInTurnRef.current.has(job.blockKey)) {
          setVisibleBlocks((prev) => {
            if (prev.has(job.blockKey)) return prev;
            const next = new Set(prev);
            next.add(job.blockKey);
            return next;
          });
        }
      })
      .catch((error) => {
        if (generationRef.current !== runGeneration || controller.signal.aborted || isAbortError(error)) return;
        if (job.requireVisible) failedInTurnRef.current.add(job.blockKey);
        showNotice(error instanceof Error && error.message ? error.message : "翻译失败");
      })
      .finally(() => {
        const entry = inFlightRef.current.get(job.blockKey);
        if (entry?.controller === controller) {
          inFlightRef.current.delete(job.blockKey);
        }
        syncPendingKeys();
        pumpQueueRef.current();
      });
  }, [showNotice, syncPendingKeys]);

  const pumpQueue = useCallback(() => {
    if (!enabledRef.current) {
      queueRef.current = [];
      syncPendingKeys();
      return;
    }
    let changed = false;
    while (inFlightRef.current.size < maxConcurrentTranslations && queueRef.current.length > 0) {
      const next = queueRef.current.shift()!;
      changed = true;
      if (inFlightRef.current.has(next.blockKey)) continue;
      if (next.requireVisible) {
        if (!activeTurnsRef.current.has(next.turnId)) continue;
        if (hiddenInTurnRef.current.has(next.blockKey) || failedInTurnRef.current.has(next.blockKey)) continue;
        const entry = registeredRef.current.get(next.blockKey);
        if (!entry || entry.streaming) continue;
        const visible = intersectingRef.current.has(next.blockKey) || isElementInViewport(entry.node, viewportRef.current);
        if (!visible) continue;
      }
      startJob(next);
    }
    if (changed) syncPendingKeys();
  }, [startJob, syncPendingKeys, viewportRef]);

  pumpQueueRef.current = pumpQueue;

  const enqueueBlock = useCallback((job: QueuedTranslation) => {
    if (!enabledRef.current) return;
    const slot = cacheSlot(fingerprintRef.current, job.textHash);
    if (translationsRef.current.has(slot)) {
      setVisibleBlocks((prev) => {
        if (prev.has(job.blockKey)) return prev;
        const next = new Set(prev);
        next.add(job.blockKey);
        return next;
      });
      return;
    }
    if (job.skipSameLanguage && alreadyInTargetLanguage(job.text, targetLangRef.current)) {
      return;
    }
    if (inFlightRef.current.has(job.blockKey)) return;
    if (queueRef.current.some((item) => item.blockKey === job.blockKey)) return;
    queueRef.current.push(job);
    syncPendingKeys();
    pumpQueue();
  }, [pumpQueue, syncPendingKeys]);

  const scanVisibleForTurn = useCallback((turnId: string) => {
    if (!enabledRef.current || !activeTurnsRef.current.has(turnId)) return;
    const root = viewportRef.current;
    for (const entry of registeredRef.current.values()) {
      if (entry.turnId !== turnId || entry.streaming) continue;
      if (visibleBlocksRef.current.has(entry.blockKey)) continue;
      if (hiddenInTurnRef.current.has(entry.blockKey) || failedInTurnRef.current.has(entry.blockKey)) continue;
      const inView = intersectingRef.current.has(entry.blockKey) || isElementInViewport(entry.node, root);
      if (!inView) continue;
      enqueueBlock({
        blockKey: entry.blockKey,
        turnId: entry.turnId,
        text: entry.text,
        textHash: entry.textHash,
        skipSameLanguage: true,
        requireVisible: true,
      });
    }
  }, [enqueueBlock, viewportRef]);

  const abortAllPending = useCallback(() => {
    for (const entry of inFlightRef.current.values()) {
      entry.controller.abort();
    }
    inFlightRef.current.clear();
    queueRef.current = [];
    syncPendingKeys();
  }, [syncPendingKeys]);

  const resetAll = useCallback(() => {
    generationRef.current += 1;
    abortAllPending();
    hiddenInTurnRef.current.clear();
    failedInTurnRef.current.clear();
    setVisibleBlocks(new Set());
    setActiveTurns(new Set());
    setMenu(null);
    showNotice("");
  }, [abortAllPending, showNotice]);

  useEffect(() => {
    resetAll();
  }, [sessionId, enabled, fingerprint, resetAll]);

  useEffect(() => () => {
    generationRef.current += 1;
    for (const entry of inFlightRef.current.values()) {
      entry.controller.abort();
    }
    inFlightRef.current.clear();
    queueRef.current = [];
    if (noticeTimerRef.current !== null) window.clearTimeout(noticeTimerRef.current);
  }, []);

  useEffect(() => {
    const root = viewportRef.current;
    if (!enabled || !root || typeof IntersectionObserver === "undefined") {
      observerRef.current?.disconnect();
      observerRef.current = null;
      return;
    }
    const observer = new IntersectionObserver(
      (entries) => {
        const turnsToScan = new Set<string>();
        for (const item of entries) {
          const key = nodeToKeyRef.current.get(item.target);
          if (!key) continue;
          if (item.isIntersecting) {
            intersectingRef.current.add(key);
            const registered = registeredRef.current.get(key);
            if (registered && activeTurnsRef.current.has(registered.turnId)) {
              turnsToScan.add(registered.turnId);
            }
          } else {
            intersectingRef.current.delete(key);
          }
        }
        for (const turnId of turnsToScan) {
          scanVisibleForTurn(turnId);
        }
      },
      { root, threshold: 0.01 },
    );
    observerRef.current = observer;
    for (const entry of registeredRef.current.values()) {
      observer.observe(entry.node);
    }
    for (const turnId of activeTurnsRef.current) {
      scanVisibleForTurn(turnId);
    }
    return () => {
      observer.disconnect();
      if (observerRef.current === observer) observerRef.current = null;
      intersectingRef.current.clear();
    };
  }, [enabled, sessionId, viewportRef, scanVisibleForTurn]);

  const registerBlock = useCallback((entry: RegisteredThinkingBlock) => {
    const previous = registeredRef.current.get(entry.blockKey);
    if (previous && previous.node !== entry.node) {
      observerRef.current?.unobserve(previous.node);
      intersectingRef.current.delete(entry.blockKey);
    }
    registeredRef.current.set(entry.blockKey, entry);
    nodeToKeyRef.current.set(entry.node, entry.blockKey);
    observerRef.current?.observe(entry.node);
    if (!entry.streaming && activeTurnsRef.current.has(entry.turnId)) {
      scanVisibleForTurn(entry.turnId);
    }
    return () => {
      const current = registeredRef.current.get(entry.blockKey);
      if (current?.node === entry.node) {
        registeredRef.current.delete(entry.blockKey);
        intersectingRef.current.delete(entry.blockKey);
      }
      observerRef.current?.unobserve(entry.node);
    };
  }, [scanVisibleForTurn]);

  const translateBlock = useCallback((turnId: string, blockKey: string, text: string) => {
    if (!enabledRef.current) return;
    hiddenInTurnRef.current.delete(blockKey);
    failedInTurnRef.current.delete(blockKey);
    showNotice("");
    enqueueBlock({
      blockKey,
      turnId,
      text,
      textHash: hashThinkingText(text),
      skipSameLanguage: false,
      requireVisible: false,
    });
  }, [enqueueBlock, showNotice]);

  const cancelBlock = useCallback((blockKey: string) => {
    const running = inFlightRef.current.get(blockKey);
    if (running) {
      running.controller.abort();
      inFlightRef.current.delete(blockKey);
    }
    queueRef.current = queueRef.current.filter((item) => item.blockKey !== blockKey);
    if (running && activeTurnsRef.current.has(running.turnId)) {
      hiddenInTurnRef.current.add(blockKey);
    }
    syncPendingKeys();
    pumpQueue();
  }, [pumpQueue, syncPendingKeys]);

  const restoreBlock = useCallback((turnId: string, blockKey: string) => {
    cancelBlock(blockKey);
    setVisibleBlocks((prev) => {
      if (!prev.has(blockKey)) return prev;
      const next = new Set(prev);
      next.delete(blockKey);
      return next;
    });
    if (activeTurnsRef.current.has(turnId)) {
      hiddenInTurnRef.current.add(blockKey);
    }
  }, [cancelBlock]);

  const translateTurn = useCallback((turnId: string) => {
    if (!enabledRef.current) return;
    showNotice("");
    for (const entry of registeredRef.current.values()) {
      if (entry.turnId === turnId) {
        hiddenInTurnRef.current.delete(entry.blockKey);
        failedInTurnRef.current.delete(entry.blockKey);
      }
    }
    const nextTurns = new Set(activeTurnsRef.current);
    nextTurns.add(turnId);
    activeTurnsRef.current = nextTurns;
    setActiveTurns(nextTurns);
    scanVisibleForTurn(turnId);
  }, [scanVisibleForTurn, showNotice]);

  const restoreTurn = useCallback((turnId: string) => {
    const nextTurns = new Set(activeTurnsRef.current);
    nextTurns.delete(turnId);
    activeTurnsRef.current = nextTurns;
    setActiveTurns(nextTurns);

    for (const [key, entry] of inFlightRef.current.entries()) {
      if (entry.turnId === turnId) {
        entry.controller.abort();
        inFlightRef.current.delete(key);
      }
    }
    queueRef.current = queueRef.current.filter((item) => item.turnId !== turnId);
    syncPendingKeys();

    const turnKeys = new Set<string>();
    for (const entry of registeredRef.current.values()) {
      if (entry.turnId === turnId) {
        turnKeys.add(entry.blockKey);
        hiddenInTurnRef.current.delete(entry.blockKey);
        failedInTurnRef.current.delete(entry.blockKey);
      }
    }
    if (turnKeys.size > 0) {
      setVisibleBlocks((prev) => {
        const next = new Set(prev);
        for (const key of turnKeys) next.delete(key);
        return next;
      });
    }
    pumpQueue();
  }, [pumpQueue, syncPendingKeys]);

  // Cancels all in-flight/queued requests and pauses viewport follow-up while preserving already translated blocks.
  const cancelAll = useCallback(() => {
    activeTurnsRef.current = new Set();
    setActiveTurns(new Set());
    abortAllPending();
    showNotice("");
  }, [abortAllPending, showNotice]);

  const getTranslatedText = useCallback((blockKey: string, textHash: string): string | null => {
    if (!enabled || !visibleBlocks.has(blockKey)) return null;
    return translations.get(cacheSlot(fingerprint, textHash)) ?? null;
  }, [enabled, fingerprint, translations, visibleBlocks]);

  const dismissNotice = useCallback(() => showNotice(""), [showNotice]);
  const translating = pendingKeys.size > 0;
  return useMemo(() => ({
    enabled,
    translating,
    pendingKeys,
    activeTurns,
    notice,
    menu,
    setMenu,
    dismissNotice,
    registerBlock,
    getTranslatedText,
    translateBlock,
    cancelBlock,
    restoreBlock,
    translateTurn,
    restoreTurn,
    cancelAll,
  }), [
    enabled,
    translating,
    pendingKeys,
    activeTurns,
    notice,
    menu,
    dismissNotice,
    registerBlock,
    getTranslatedText,
    translateBlock,
    cancelBlock,
    restoreBlock,
    translateTurn,
    restoreTurn,
    cancelAll,
  ]);
}

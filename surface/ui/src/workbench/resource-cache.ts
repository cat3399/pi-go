import type { ResourceResponse } from "../contracts";

interface CacheEntry<T = unknown> {
  value?: T;
  token: string;
  cursor?: string;
  dirty: boolean;
  revision: number;
  checkedAt: number;
  bytes: number;
  flight?: { revision: number; promise: Promise<ResourceResponse<T>> };
  releaseIndex?: () => void;
}

// Conservative retained-value estimate; strings are counted as UTF-16. Shared
// references may be counted twice across resources, never silently excluded.
export function retainedBytes(value: unknown, seen = new Set<object>()): number {
  if (typeof value === "string") return 24 + value.length * 2;
  if (!value || typeof value !== "object") return 8;
  if (seen.has(value)) return 0;
  seen.add(value);
  if (Array.isArray(value)) return 32 + value.reduce((sum, item) => sum + retainedBytes(item, seen), 0);
  let size = 48;
  for (const [key, item] of Object.entries(value)) size += 16 + key.length * 2 + retainedBytes(item, seen);
  return size;
}

export class StaleResourceRead extends Error {
  constructor() { super("资源已变化，正在重新读取"); }
}

// This is an evictable presentation cache. Every read keeps its invalidation
// stamp, so an earlier request can neither validate nor overwrite newer data.
export class ResourceCache {
  private readonly entries = new Map<string, CacheEntry>();
  private readonly pins = new Map<string, number>();
  private bytes = 0;
  private lastTouchedKey = "";
  readonly budget: number;
  private readonly maxEntries: number;

  constructor(budget = 48 * 1024 * 1024, maxEntries = 2048) {
    this.budget = budget;
    this.maxEntries = maxEntries;
  }

  get retainedBytes(): number { return this.bytes; }
  get size(): number { return this.entries.size; }
  keys(): string[] { return [...this.entries.keys()]; }

  peek<T>(key: string): T | undefined {
    const entry = this.entries.get(key);
    if (!entry) return undefined;
    if (!this.pins.has(key)) this.touch(key, entry);
    return entry.value as T | undefined;
  }

  // A secondary index must never outlive the exact cached value it points to.
  // Only install it once, even when multiple readers share an in-flight read.
  index(key: string, value: unknown, attach: () => () => void): void {
    const entry = this.entries.get(key);
    if (!entry || entry.value !== value || entry.dirty || entry.releaseIndex) return;
    entry.releaseIndex = attach();
  }

  isFresh(key: string, maxAge = Infinity): boolean {
    const entry = this.entries.get(key);
    return Boolean(entry?.value !== undefined && !entry.dirty && Date.now() - entry.checkedAt < maxAge);
  }

  pin(key: string): () => void {
    this.pins.set(key, (this.pins.get(key) ?? 0) + 1);
    return () => {
      const count = this.pins.get(key) ?? 0;
      if (count > 1) this.pins.set(key, count - 1);
      else this.pins.delete(key);
      this.evict();
    };
  }

  put<T>(key: string, value: T, token = "", cursor?: string): void {
    const previous = this.entries.get(key);
    const entry: CacheEntry<T> = {
      value, token, cursor, dirty: false, revision: (previous?.revision ?? 0) + 1,
      checkedAt: Date.now(), bytes: retainedBytes(value) + 128 + key.length * 2,
    };
    previous?.releaseIndex?.();
    this.bytes += entry.bytes - (previous?.bytes ?? 0);
    this.touch(key, entry);
    this.evict();
  }

  patch<T>(key: string, value: T, byteDelta = 0): void {
    const previous = this.entries.get(key);
    if (!previous) {
      this.put(key, value);
      return;
    }
    const nextBytes = Math.max(128 + key.length * 2, previous.bytes + byteDelta);
    this.bytes += nextBytes - previous.bytes;
    previous.releaseIndex?.();
    previous.releaseIndex = undefined;
    previous.value = value;
    previous.dirty = false;
    previous.revision++;
    previous.checkedAt = Date.now();
    previous.bytes = nextBytes;
    this.touch(key, previous);
    this.evict();
  }

  // Live updates usually invalidate just one key. Do not scan the entire
  // history archive on every receipt.
  private *matching(matches: string | ((key: string) => boolean)): Iterable<[string, CacheEntry]> {
    if (typeof matches === "string") {
      const entry = this.entries.get(matches);
      if (entry) yield [matches, entry];
      return;
    }
    for (const pair of this.entries) if (matches(pair[0])) yield pair;
  }

  invalidate(matches: string | ((key: string) => boolean)): void {
    for (const [, entry] of this.matching(matches)) {
      entry.releaseIndex?.();
      entry.releaseIndex = undefined;
      entry.dirty = true;
      entry.revision++;
    }
  }

  forget(matches: string | ((key: string) => boolean)): void {
    for (const [key, entry] of this.matching(matches)) this.discard(key, entry);
  }

  private discard(key: string, entry: CacheEntry): void {
    entry.releaseIndex?.();
    entry.revision++;
    this.bytes -= entry.bytes;
    this.entries.delete(key);
    if (this.lastTouchedKey === key) this.lastTouchedKey = "";
  }

  async read<T>(key: string, load: (known: string) => Promise<ResourceResponse<T>>, options: { force?: boolean; maxAge?: number } = {}): Promise<ResourceResponse<T> & { data: T }> {
    if (options.force && this.entries.get(key)?.dirty === false) this.invalidate(key);
    for (let attempt = 0; attempt < 4; attempt++) {
      let entry = this.entries.get(key) as CacheEntry<T> | undefined;
      if (entry && this.isFresh(key, options.maxAge)) {
        this.touch(key, entry);
        return { token: entry.token, data: entry.value!, cursor: entry.cursor };
      }
      if (!entry) {
        entry = { token: "", dirty: true, revision: 0, checkedAt: 0, bytes: 128 + key.length * 2 };
        this.entries.set(key, entry);
        this.bytes += entry.bytes;
      }
      const captured = entry;
      if (!entry.flight) {
        // maxAge can expire a value without an explicit invalidate().
        captured.releaseIndex?.();
        captured.releaseIndex = undefined;
        const flight = { revision: captured.revision, promise: Promise.resolve().then(() => load(captured.value === undefined ? "" : captured.token)) };
        captured.flight = flight;
        // All waiters observe the same request. Only this completion installs
        // its result; invalidation while loading keeps the old data dirty.
        void flight.promise.finally(() => {
          if (captured.flight === flight) captured.flight = undefined;
        }).catch(() => undefined);
      }
      const flight = entry.flight!;
      let result: ResourceResponse<T>;
      try { result = await flight.promise; }
      catch (error) { captured.dirty = true; throw error; }
      if (this.entries.get(key) !== captured || captured.revision !== flight.revision) continue;
      const value = result.unchanged ? captured.value : result.data;
      if (value === undefined) {
        captured.token = "";
        captured.dirty = true;
        continue;
      }
      // Preserve the entry object for other waiters of this same flight.
      const size = result.unchanged && captured.value !== undefined
        ? captured.bytes
        : retainedBytes(value) + 128 + key.length * 2;
      this.bytes += size - captured.bytes;
      Object.assign(captured, { value, token: result.token, cursor: result.cursor, dirty: false, checkedAt: Date.now(), bytes: size });
      this.touch(key, captured);
      this.evict();
      return { ...result, data: value };
    }
    throw new StaleResourceRead();
  }

  private touch(key: string, entry: CacheEntry): void {
    if (this.lastTouchedKey === key && this.entries.get(key) === entry) return;
    this.entries.delete(key);
    this.entries.set(key, entry);
    this.lastTouchedKey = key;
  }

  private evict(): void {
    for (const [key, entry] of this.entries) {
      if (this.bytes <= this.budget && this.entries.size <= this.maxEntries) break;
      if (this.pins.has(key) || entry.flight) continue;
      this.discard(key, entry);
    }
  }
}

import { useEffect, useMemo, useSyncExternalStore } from "react";

export interface EnqueueMutationOptions {
  scope?: string;
  revalidate?: (isCurrent: () => boolean) => Promise<void>;
  onError?: (error: unknown, isCurrent: () => boolean) => void;
}

export interface MutationCoordinatorOptions {
  revalidate?: (isCurrent: () => boolean) => Promise<void>;
  onError?: (error: unknown) => void;
}

/**
 * Coordinates optimistic UI mutations against an authoritative backend:
 * 1. Serializes writes in FIFO order so rapid clicks never land out-of-order.
 * 2. Coalesces background revalidation to the end of a burst of writes.
 * 3. Guards reads with a monotonic generation counter so stale responses can
 *    never overwrite newer optimistic intent.
 * 4. Tracks pending state per named scope instead of freezing entire pages.
 */
export class MutationCoordinator {
  private generation = 0;
  private pendingWrites = 0;
  private disposed = false;
  private tail: Promise<void> = Promise.resolve();
  private readonly scopeCounts = new Map<string, number>();
  private readonly listeners = new Set<() => void>();
  private snapshotVersion = 0;
  private options: MutationCoordinatorOptions;

  constructor(options: MutationCoordinatorOptions = {}) {
    this.options = options;
  }

  setOptions(options: MutationCoordinatorOptions): void {
    this.options = options;
  }

  get version(): number {
    return this.snapshotVersion;
  }

  get currentGeneration(): number {
    return this.generation;
  }

  get hasPendingWrites(): boolean {
    return this.pendingWrites > 0;
  }

  subscribe = (listener: () => void): (() => void) => {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };

  getSnapshot = (): number => this.snapshotVersion;

  isPending(scope: string): boolean {
    return (this.scopeCounts.get(scope) ?? 0) > 0;
  }

  isAnyPending(...scopes: string[]): boolean {
    for (const scope of scopes) {
      if (this.isPending(scope)) return true;
    }
    return false;
  }

  /**
   * Captures a guard for an independent background read so it only commits if
   * no mutations occurred before or during the read.
   */
  beginRead(): () => boolean {
    const gen = this.generation;
    return () => !this.disposed && this.pendingWrites === 0 && this.generation === gen;
  }

  enqueue<T>(work: () => Promise<T>, callOptions: EnqueueMutationOptions = {}): Promise<T | undefined> {
    if (this.disposed) return Promise.resolve(undefined);
    const gen = ++this.generation;
    this.pendingWrites += 1;
    const scope = callOptions.scope;
    if (scope) this.adjustScope(scope, 1);

    let resultValue: T | undefined;
    const runStep = async () => {
      if (this.disposed) return;
      let failed = false;
      try {
        resultValue = await work();
      } catch (error) {
        failed = true;
        if (!this.disposed) {
          const isCurrent = () => !this.disposed && this.generation === gen;
          if (callOptions.onError) callOptions.onError(error, isCurrent);
          else this.options.onError?.(error);
        }
      } finally {
        this.pendingWrites -= 1;
        if (scope) this.adjustScope(scope, -1);
      }

      if (this.disposed) return;
      // Coalesce revalidation: only run when the write burst drains completely
      // and no newer mutation has superseded `gen`.
      if (this.pendingWrites === 0 && this.generation === gen) {
        const revalidate = callOptions.revalidate ?? this.options.revalidate;
        if (revalidate) {
          const isCurrent = () => !this.disposed && this.pendingWrites === 0 && this.generation === gen;
          try {
            await revalidate(isCurrent);
          } catch (revalidateError) {
            if (!failed && !this.disposed) {
              this.options.onError?.(revalidateError);
            }
          }
        }
      }
    };

    const scheduled = this.tail.then(runStep, runStep);
    this.tail = scheduled;
    return scheduled.then(() => resultValue);
  }

  activate(): void {
    this.disposed = false;
  }

  deactivate(): void {
    this.disposed = true;
    this.generation += 1;
    if (this.scopeCounts.size > 0) {
      this.scopeCounts.clear();
      this.emit();
    }
  }

  dispose(): void {
    this.deactivate();
    this.listeners.clear();
  }

  private adjustScope(scope: string, delta: number): void {
    const prev = this.scopeCounts.get(scope) ?? 0;
    const next = Math.max(0, prev + delta);
    if (next === 0) this.scopeCounts.delete(scope);
    else this.scopeCounts.set(scope, next);
    if ((prev > 0) !== (next > 0)) {
      this.emit();
    }
  }

  private emit(): void {
    this.snapshotVersion += 1;
    for (const listener of this.listeners) {
      listener();
    }
  }
}

export function useMutationCoordinator(options: MutationCoordinatorOptions = {}): MutationCoordinator {
  const coordinator = useMemo(() => new MutationCoordinator(), []);
  coordinator.setOptions(options);
  useSyncExternalStore(coordinator.subscribe, coordinator.getSnapshot, coordinator.getSnapshot);
  useEffect(() => {
    coordinator.activate();
    return () => coordinator.deactivate();
  }, [coordinator]);
  return coordinator;
}

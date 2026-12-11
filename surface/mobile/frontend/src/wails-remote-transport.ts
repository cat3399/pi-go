import { Call, Events } from "@wailsio/runtime";
import {
  applyEventData,
  encodeUploadFiles,
  type EventObserver,
  type EventSubscription,
  type RemoteApplicationTransport,
  type RemoteRequestInit,
  type RemoteTransportResponse,
} from "@cat3399/pi-workbench";

const bridge = "main.RemoteBridge";
const remoteEventName = "pi:mobile-remote-event";
const remoteErrorName = "pi:mobile-remote-error";

interface RemoteStreamOpened {
  streamId: number;
}

interface RemoteStreamEvent {
  streamId: number;
  data: string;
}

interface RemoteStreamError {
  streamId: number;
  revision: number;
  cursor?: string;
  message: string;
  terminal: boolean;
}

function call<T>(method: string, ...args: unknown[]): Promise<T> {
  return Call.ByName(`${bridge}.${method}`, ...args) as Promise<T>;
}

export class WailsRemoteTransport implements RemoteApplicationTransport {
  readonly mediaMode = "embedded" as const;
  private readonly subscriptions = new Set<() => void>();
  private readonly requests = new Set<string>();
  private readonly requestPrefix = `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`;
  private requestSequence = 0;

  async download(endpoint: string, path: string, token: string, name: string): Promise<void> {
    const host = (window as Window & { wails?: { saveDownloadedFile(id: string, path: string, name: string, mime: string): void } }).wails;
    if (!host?.saveDownloadedFile) throw new Error("当前宿主不支持保存文件");
    const requestId = `${this.requestPrefix}-${++this.requestSequence}`;
    this.requests.add(requestId);
    let staged: { id: string; path: string; name: string; mimeType: string } | undefined;
    try {
      staged = await call("DownloadFileWithID", requestId, endpoint, path, token, name);
      const file = staged!;
      await new Promise<void>((resolve, reject) => {
        const off = Events.On("pi:mobile-download-saved", (event) => {
          const result = event.data as { id: string; error?: string };
          if (result.id !== file.id) return;
          off();
          if (result.error) reject(new Error(result.error));
          else resolve();
        });
        try { host.saveDownloadedFile(file.id, file.path, file.name, file.mimeType); }
        catch (error) { off(); reject(error); }
      });
    } finally {
      this.requests.delete(requestId);
      if (staged) await call("DiscardDownload", staged.id);
    }
  }

  async request(
    endpoint: string,
    path: string,
    token: string,
    init: RemoteRequestInit = {},
  ): Promise<RemoteTransportResponse> {
    if (init.signal?.aborted) {
      throw new DOMException("The operation was aborted.", "AbortError");
    }
    const requestId = `${this.requestPrefix}-${++this.requestSequence}`;
    const onAbort = () => {
      void call("CancelRequest", requestId);
    };
    init.signal?.addEventListener("abort", onAbort, { once: true });
    this.requests.add(requestId);
    try {
      return await call(
        "RequestWithID",
        requestId,
        init.method ?? "GET",
        endpoint,
        path,
        token,
        init.body ?? "",
      );
    } catch (error) {
      if (init.signal?.aborted) {
        throw new DOMException("The operation was aborted.", "AbortError");
      }
      throw error;
    } finally {
      init.signal?.removeEventListener("abort", onAbort);
      this.requests.delete(requestId);
    }
  }

  async upload(
    endpoint: string,
    path: string,
    token: string,
    files: File[],
  ): Promise<RemoteTransportResponse> {
    const requestId = `${this.requestPrefix}-${++this.requestSequence}`;
    this.requests.add(requestId);
    try {
      const encoded = await encodeUploadFiles(files);
      return await call(
        "UploadFilesWithID",
        requestId,
        endpoint,
        path,
        token,
        JSON.stringify(encoded),
      );
    } finally {
      this.requests.delete(requestId);
    }
  }

  subscribe(
    endpoint: string,
    token: string,
    after: number | string,
    observer: EventObserver,
    sessionIds?: string[],
  ): EventSubscription {
    let closed = false;
    let connected = false;
    let streamId = 0;
    let resolveReady: () => void = () => undefined;
    let rejectReady: (error: unknown) => void = () => undefined;
    const ready = new Promise<void>((resolve, reject) => {
      resolveReady = resolve;
      rejectReady = reject;
    });

    const offEvent = Events.On(remoteEventName, (event) => {
      const payload = event.data as RemoteStreamEvent;
      if (closed || payload.streamId !== streamId) return;
      applyEventData(payload.data, observer, () => {
        connected = true;
        resolveReady();
      });
    });
    const offError = Events.On(remoteErrorName, (event) => {
      const payload = event.data as RemoteStreamError;
      if (closed || payload.streamId !== streamId) return;
      if (!connected) {
        rejectReady(new Error(payload.message || "远程事件连接失败"));
        close();
      } else if (payload.terminal) {
        observer.onReset(payload.revision, payload.message || "远程事件连接已关闭", payload.cursor);
      }
    });

    const close = () => {
      if (closed) return;
      closed = true;
      offEvent();
      offError();
      this.subscriptions.delete(close);
      if (streamId) void call("CloseEventStream", streamId);
    };
    this.subscriptions.add(close);

    const opening = typeof after === "string"
      ? call<RemoteStreamOpened>("OpenReadEventStream", endpoint, token, after, sessionIds ? JSON.stringify(sessionIds) : "")
      : sessionIds ? Promise.reject(new Error("详情订阅需要包含流代次的游标")) : call<RemoteStreamOpened>("OpenEventStream", endpoint, token, after);
    void opening
      .then(async (opened) => {
        if (closed) {
          await call("CloseEventStream", opened.streamId);
          return;
        }
        streamId = opened.streamId;
        await call("ResumeEventStream", streamId);
      })
      .catch((error) => {
        rejectReady(error);
        close();
      });

    return { ready, close };
  }

  close(): void {
    for (const requestId of this.requests) {
      void call("CancelRequest", requestId);
    }
    this.requests.clear();
    for (const close of [...this.subscriptions]) close();
  }
}

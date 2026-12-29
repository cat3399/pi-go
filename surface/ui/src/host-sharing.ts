import { normalizeRemoteEndpoint } from "./http-client.ts";

export interface ShareConfig {
  endpoint: string;
  id: string;
  name: string;
  description: string;
  cwd: string;
  roots?: string[];
  shellPath: string;
  autoStart: boolean;
}

export interface ShareStatus extends ShareConfig {
  state: "connecting" | "online" | "reconnecting" | "error" | "paused";
  error?: string;
}

export interface SharingSnapshot {
  devices: ShareStatus[];
  preferredId: string;
  deviceName: string;
  loginStart: boolean;
  loginSupported: boolean;
}

export interface WorkerPairing {
  endpoint: string;
  id: string;
  token: string;
}

// Local device operations are independent of the current session and server.
export interface HostSharing {
  snapshot(): Promise<SharingSnapshot>;
  subscribe(refresh: () => void): () => void;
  register(endpoint: string, preferredId: string, password?: string): Promise<void>;
  pair(pairing: WorkerPairing): Promise<void>;
  setEnabled(endpoint: string, enabled: boolean): Promise<void>;
  update(config: ShareConfig): Promise<void>;
  setLoginStart(enabled: boolean): Promise<void>;
  chooseDirectory(): Promise<string>;
  unpair(endpoint: string, localOnly: boolean): Promise<void>;
  forgetLogin(endpoint: string): void;
}

export function parseWorkerPairing(text: string): WorkerPairing | null {
  try {
    const { endpoint, id, token } = JSON.parse(text);
    if (typeof endpoint !== "string" || typeof id !== "string" || typeof token !== "string") return null;
    if (!/^[A-Za-z0-9_.-]{1,64}$/.test(id) || ["local", ".", ".."].includes(id) || !/^piw_[\w-]+$/.test(token)) return null;
    const url = new URL(endpoint);
    if (url.search || url.hash) return null;
    return {endpoint: normalizeRemoteEndpoint(endpoint), id, token};
  } catch {
    return null;
  }
}

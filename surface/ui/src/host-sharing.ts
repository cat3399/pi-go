import { validRemoteEnvironmentId } from "./environments.ts";
import { normalizeRemoteEndpoint, type RemoteApplicationClient } from "./http-client.ts";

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
  enabled: boolean;
  state: "connecting" | "online" | "reconnecting" | "error" | "paused";
  error?: string;
}

export interface SharingSnapshot {
  devices: ShareStatus[];
  preferredId: string;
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
  loginStart(): Promise<boolean | null>;
}

export function parseWorkerPairing(text: string): WorkerPairing | null {
  try {
    const { endpoint, id, token } = JSON.parse(text);
    if (typeof endpoint !== "string" || typeof id !== "string" || typeof token !== "string") return null;
    if (!validRemoteEnvironmentId(id) || !/^piw_[\w-]+$/.test(token)) return null;
    const url = new URL(endpoint);
    if (url.search || url.hash) return null;
    return {endpoint: normalizeRemoteEndpoint(endpoint), id, token};
  } catch {
    return null;
  }
}

// Only an authenticated registration owns a new server record. Pasting an
// existing pairing never grants permission to remove it.
export async function registerAndPair(
  client: RemoteApplicationClient,
  preferredId: string,
  pair: HostSharing["pair"],
): Promise<void> {
  const { environment: { id }, token } = await client.registerWorker(preferredId);
  try {
    await pair({ endpoint: client.endpoint, id, token });
  } catch (error) {
    try {
      await client.cancelWorkerRegistration(id, token);
    } catch {
      throw new Error(`${error instanceof Error ? error.message : String(error)}。未能清理服务器上的注册记录 ${id}。`);
    }
    throw error;
  }
}

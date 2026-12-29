import { Call, Events } from "@wailsio/runtime";
import type { HostSharing } from "@cat3399/pi-workbench";
import { createGUIRemoteClient, forgetGUIRemoteClient } from "./wails-client";

const call = <T>(method: string, ...args: unknown[]) => Call.ByName("main.SharingService." + method, ...args) as Promise<T>;

export const guiSharing: HostSharing = {
  snapshot: () => call("Snapshot"),
  subscribe: refresh => Events.On("pi:sharing-changed", refresh),
  async register(endpoint, preferredId, password) {
    const client = createGUIRemoteClient(endpoint);
    if (password !== undefined) await client.login(password);
    const { token, environment } = await client.registerWorker(preferredId);
    await call("Pair", client.endpoint, environment.id, token, true);
  },
  pair: ({ endpoint, id, token }) => call("Pair", endpoint, id, token, false),
  setEnabled: (endpoint, enabled) => call("SetEnabled", endpoint, enabled),
  update: config => call("Update", config),
  setLoginStart: enabled => call("SetLoginStart", enabled),
  chooseDirectory: () => call("ChooseDirectory"),
  unpair: (endpoint, localOnly) => call("Unpair", endpoint, localOnly),
  forgetLogin: forgetGUIRemoteClient,
};

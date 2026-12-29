import { Call, Events } from "@wailsio/runtime";
import type { HostSharing, RemoteApplicationClient } from "@cat3399/pi-workbench";
import { callGUIBridge } from "./wails-client";

const share = <T>(method: string, ...args: unknown[]) => Call.ByName("main.SharingService." + method, ...args) as Promise<T>;

export function createGUISharing(connect: (endpoint: string) => RemoteApplicationClient): HostSharing {
  return {
    snapshot: () => share("Snapshot"),
    subscribe: refresh => Events.On("pi:sharing-changed", refresh),
    async register(endpoint, preferredId, password) {
      const client = connect(endpoint);
      if (password !== undefined) await client.login(password);
      const { environment, token } = await client.registerWorker(preferredId);
      await share("PairRegistered", client.endpoint, environment.id, token);
    },
    pair: ({ endpoint, id, token }) => share("Pair", endpoint, id, token),
    setEnabled: (endpoint, enabled) => share("SetEnabled", endpoint, enabled),
    update: config => share("Update", config),
    unpair: (endpoint, localOnly) => share("Unpair", endpoint, localOnly),
    loginStart: () => callGUIBridge("LoginStart"),
    setLoginStart: enabled => callGUIBridge("SetLoginStart", enabled),
    chooseDirectory: () => callGUIBridge("ChooseDirectory"),
  };
}

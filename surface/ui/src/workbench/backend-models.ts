import type { BackendModel, ModelsView } from "../contracts";

export function backendModels(backend: string, name: string, options: BackendModel[], model?: string): ModelsView {
  const view: ModelsView = {
    modelList: [], defaultModel: model ? { provider: backend, modelId: model } : null,
    models: {}, thinkingLevels: {}, thinkingLevelMaps: {}, thinkingLevelPins: {},
  };
  for (const m of options) {
    const key = backend + ":" + m.id;
    view.modelList.push({ provider: backend, providerName: name, id: m.id, name: m.name || m.id });
    view.models[key] = m.name || m.id;
    view.thinkingLevels[key] = m.levels ?? [];
  }
  return view;
}

export function externalCommand(name: string) {
  return ["help", "new", "resume", "model", "thinking", "settings", "abort", "clear-queue", "dequeue", "fork", "clone", "copy", "name"].includes(name);
}

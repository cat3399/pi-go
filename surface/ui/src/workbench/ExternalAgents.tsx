import { useEffect, useState } from "react";
import { RotateCw } from "lucide-react";
import { BackendIcon } from "../primitives/BackendIcon";
import type { ApplicationClient, BackendInfo, BackendProbe, BackendSettings } from "../contracts";

function AgentSettings({ client, item }: { client: ApplicationClient; item: BackendInfo }) {
  const [info, setInfo] = useState(item);
  const [path, setPath] = useState(item.settings.executable ?? "");
  const [args, setArgs] = useState(item.settings.arguments?.join("\n") ?? "");
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  const [probe, setProbe] = useState<BackendProbe>();
  const loginStatus = probe?.loginStatus || info.loginStatus;
  const status = loginStatus === "required" ? "需要登录"
    : loginStatus === "authenticated" ? "已登录"
    : loginStatus === "used" ? "最近任务已完成" : "登录状态待验证";
  const run = async (settings?: BackendSettings, check = false, login?: string) => {
    if (settings) {
      setInfo((cur) => ({ ...cur, settings }));
    }
    if (check || login) {
      setBusy(login ? "正在登录" : "正在检测");
    }
    setError("");
    try {
      if (settings) {
        await client.saveBackend!(item.id, settings);
        const updated = (await client.backends!()).find((b) => b.id === item.id);
        if (updated) setInfo(updated);
      }
      if (check) {
        setProbe(undefined);
        const value = await client.probeBackend!(item.id, login);
        setProbe(value);
        if (!value.loadSession) setError("该版本无法恢复对话，请更新主机上的 CLI。");
        else if (value.modelError) setError(value.modelError);
      }
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy("");
    }
  };
  const model = info.settings.defaultModel ?? "";
  return (
    <fieldset className="pi-settings-card pi-settings-form-card" aria-label={item.name} disabled={!!busy}>
      <div className="pi-settings-section-title">
        <strong className="pi-backend-label">
          <BackendIcon backend={item.id} size={17} />
          <span>{item.name}</span>
        </strong>
        <label className="pi-settings-form-check">
          <input type="checkbox" aria-label={item.name + " 用于新对话"} checked={info.settings.enabled}
            onChange={(e) => void run({ ...info.settings, enabled: e.target.checked }, e.target.checked)} />
          用于新对话
        </label>
      </div>
      <div className="pi-settings-actions">
        <span role="status">{busy || (probe
          ? `已连接 · ${probe.version} · ${status}`
          : info.path ? (loginStatus ? `已安装 · ${status}` : "已安装") : "主机未找到程序")}</span>
        <button type="button" onClick={() => void run(undefined, true)}><RotateCw size={14} /> 检测连接</button>
      </div>
      <label>默认模型
        <select aria-label={item.name + " 默认模型"} value={model}
          onChange={(e) => void run({ ...info.settings, defaultModel: e.target.value })}>
          <option value="">跟随 Agent</option>
          {model && !probe?.models.some((m) => m.id === model) && <option value={model}>{model}</option>}
          {probe?.models.map((m) => <option key={m.id} value={m.id}>{m.name || m.id}</option>)}
        </select>
      </label>
      {!probe && <small>检测连接后可选择默认模型。</small>}
      <details>
        <summary>账号登录</summary>
        <p>复用主机上的 CLI 登录。需要登录时，可在主机终端运行 <code>{item.loginCommand}</code>。</p>
        <div className="pi-settings-actions">{probe?.logins.map((m) => (
          <button type="button" key={m.id} onClick={() => void run(undefined, true, m.id)}>{m.name}</button>
        ))}</div>
      </details>
      <details>
        <summary>高级设置</summary>
        <label>主机程序路径
          <input value={path} placeholder={info.path || "自动查找"} onChange={(e) => setPath(e.target.value)} />
        </label>
        <label>附加启动参数
          <textarea rows={2} value={args} placeholder="每行一个参数，无需填写 acp" onChange={(e) => setArgs(e.target.value)} />
        </label>
        <div className="pi-settings-actions"><button onClick={() => void run({
          ...info.settings, executable: path.trim(), arguments: args.split("\n").map((v) => v.trim()).filter(Boolean),
        }, true)} type="button">保存并检测</button></div>
      </details>
      {error && <span role="alert" className="pi-settings-error">{error}</span>}
    </fieldset>
  );
}

export function ExternalAgents({ client }: { client: ApplicationClient }) {
  const [agents, setAgents] = useState<BackendInfo[]>([]);
  const [error, setError] = useState("");
  useEffect(() => {
    let active = true;
    client.backends?.().then((v) => { if (active) setAgents(v); })
      .catch((e) => { if (active) setError(String(e)); });
    return () => { active = false; };
  }, [client]);
  return <>
    <h1>外部 Agent</h1>
    <section className="pi-settings-content-section pi-settings-fields pi-settings-stack">
      <p>在运行 pi-go 的主机上安装 CLI。启用后，可在新对话的模型菜单中选择 Agent。关闭后已有对话仍可继续。</p>
      {error && <span className="pi-settings-error" role="alert">{error}</span>}
      {agents.map((a) => <AgentSettings key={a.id} client={client} item={a} />)}
    </section>
  </>;
}

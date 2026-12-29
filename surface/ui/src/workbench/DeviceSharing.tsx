import { ArrowLeft, ChevronRight, FolderOpen, Link2, LoaderCircle } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { parseWorkerPairing, type HostSharing, type ShareConfig, type ShareStatus, type SharingSnapshot } from "../host-sharing";
import { ApplicationRequestError } from "../http-client";
import { InlineConfirmation } from "../primitives/InlineConfirmation";
import { useBackNavigation } from "../primitives/useBackNavigation";

const statusLabel = {
  connecting: "连接中", online: "已共享", paused: "已暂停", reconnecting: "正在重连", error: "共享失败",
};
const grant = "允许该服务器以当前用户身份在本机读写文件、执行命令和使用终端。";
const message = (e: unknown) => e instanceof Error ? e.message : String(e);

export function useSharing(host?: HostSharing) {
  const [state, setState] = useState<SharingSnapshot>();
  const [error, setError] = useState("");
  const [manage, setManage] = useState("");
  const generation = useRef(0);
  const refresh = useCallback(() => {
    if (!host) return;
    const current = ++generation.current;
    host.snapshot().then(next => {
      if (current !== generation.current) return;
      setError("");
      setState(next);
    }, e => { if (current === generation.current) setError(message(e)); });
  }, [host]);
  useEffect(() => {
    if (!host) {
      setState(undefined);
      setManage("");
      setError("");
      return;
    }
    const off = host.subscribe(refresh);
    refresh();
    return () => { generation.current++; off(); };
  }, [host, refresh]);
  const find = (endpoint: string) => state?.devices.find(item => item.endpoint === endpoint);
  return { state, host, refresh, find, error, setError, manage: setManage, managed: find(manage) };
}

type Sharing = ReturnType<typeof useSharing>;

function Switch({ label, enabled, busy, onClick }: {
  label: string; enabled: boolean; busy?: boolean; onClick(): void;
}) {
  return (
    <button type="button" className="pi-model-switch" role="switch" aria-checked={enabled}
      aria-label={label} disabled={busy} onClick={onClick}><span /></button>
  );
}

export function ShareRow({ shares, endpoint, name, standalone }: {
  shares: Sharing; endpoint: string; name: string; standalone?: boolean;
}) {
  const { host, state, find, manage, refresh } = shares;
  const device = find(endpoint);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [password, setPassword] = useState("");
  const [login, setLogin] = useState(false);
  if (!host || !state) return null;
  const enabled = !!device && device.state !== "paused" && device.state !== "error";
  async function toggle() {
    if (!host || !state || busy) return;
    setBusy(true);
    setError("");
    try {
      if (device) await host.setEnabled(endpoint, !enabled);
      else await host.register(endpoint, state.preferredId, login ? password : undefined);
      setLogin(false);
      refresh();
    } catch (e) {
      if (e instanceof ApplicationRequestError && e.status === 401) {
        if (login) setError("登录失败，请检查密码。");
        setLogin(true);
      } else {
        setError(message(e));
      }
    } finally {
      setPassword("");
      setBusy(false);
    }
  }
  const dot = device?.state === "paused" ? "offline" : device?.state === "reconnecting" ? "connecting" : device?.state;
  return (
    <div className={"pi-share-row" + (standalone ? " is-standalone" : "")}>
      <div className="pi-share-line">
        <div className="pi-share-title">
          <span>{standalone ? endpoint : "共享本机"}</span>
          {device && <span className="pi-share-status" role="status"><i className={"pi-env-dot is-" + dot} />
            {statusLabel[device.state]} · {device.name}</span>}
        </div>
        {busy && <LoaderCircle className="pi-spin" size={14} />}
        {device && <button type="button" className="pi-share-link" onClick={() => manage(endpoint)}>管理 <ChevronRight size={13} /></button>}
        <Switch label={"向 " + name + " 共享本机"} enabled={enabled} onClick={() => void toggle()} busy={busy || login} />
      </div>
      {!enabled && <p>{grant}</p>}
      {device?.state === "online" && <p>关窗后继续共享，可在菜单栏或系统托盘中暂停或退出。</p>}
      {device?.state === "reconnecting" && <p>网络恢复后自动重连，已暂停的会话仍需重新选择环境。</p>}
      {login && <form className="pi-remote-controls" onSubmit={event => {event.preventDefault(); void toggle();}}>
        <input type="password" required autoFocus autoComplete="current-password" placeholder="请输入服务器密码"
          aria-label="服务器密码" value={password} onChange={event => setPassword(event.target.value)} />
        <button type="submit" disabled={busy}>登录并共享</button>
        <button type="button" disabled={busy} onClick={() => {setLogin(false); setPassword(""); setError("");}}>取消</button>
      </form>}
      {(error || device?.state === "error") && <span role="alert" className="pi-settings-error">{error || device?.error}</span>}
    </div>
  );
}

export function ShareOptions({ shares, saved }: { shares: Sharing; saved: string[] }) {
  const { state, host, refresh, find } = shares;
  const [paste, setPaste] = useState(false);
  const [raw, setRaw] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const pairing = parseWorkerPairing(raw);
  const paired = pairing && find(pairing.endpoint);
  if (!state || !host) return null;
  const standalone = state.devices.filter(d => !saved.includes(d.endpoint));
  const change = async (action: () => Promise<void>) => {
    setBusy(true);
    setError("");
    try {
      await action();
      refresh();
    } catch (e) {
      setError(message(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <section className="pi-settings-content-section">
      <h2>本机共享</h2>
      <div className="pi-settings-card pi-share-options">
        {standalone.map(d => <ShareRow key={d.endpoint} endpoint={d.endpoint} name={d.endpoint} standalone shares={shares} />)}
        <button type="button" aria-expanded={paste} className="pi-share-pair" onClick={() => {setPaste(!paste); setRaw(""); setError("");}}>
          <Link2 size={16} />使用配对信息共享本机<ChevronRight size={15} />
        </button>
        {paste && <form className="pi-share-form" onSubmit={event => {
          event.preventDefault();
          if (!pairing || paired) return;
          void change(async () => {
            await host.pair(pairing);
            setRaw("");
            setPaste(false);
          });
        }}>
          <label>粘贴服务器「执行环境」中的配对信息，无需登录
            <input aria-label="配对信息" type="password" autoComplete="off" autoFocus value={raw}
              onChange={event => { setRaw(event.target.value); setError(""); }} placeholder="粘贴配对信息" />
          </label>
          {raw && !pairing && <span role="alert" className="pi-settings-error">无法识别配对信息，请复制完整内容。</span>}
          {pairing && <p>{pairing.endpoint} · {pairing.id}</p>}
          {paired ? <p>此服务器已有配对，请先在「管理」中解除原配对。</p> : <p>{grant}</p>}
          <div className="pi-env-switcher-actions">
            <button type="button" disabled={busy} onClick={() => { setPaste(false); setRaw(""); setError(""); }}>取消</button>
            <button className="pi-env-primary-btn" type="submit" disabled={!pairing || !!paired || busy}>配对并共享</button>
          </div>
        </form>}
        {state.loginSupported && <div className="pi-share-line">
          登录系统时自动启动 pi-go
          <Switch label="登录系统时自动启动 pi-go" busy={busy} enabled={state.loginStart}
            onClick={() => void change(() => host.setLoginStart(!state.loginStart))} />
        </div>}
      </div>
      {error && <p className="pi-settings-error" role="alert">{error}</p>}
    </section>
  );
}

export function ShareManager({ shares, device, host }: { shares: Sharing; device: ShareStatus; host: HostSharing }) {
  const [draft, setDraft] = useState<ShareConfig>(device);
  const [roots, setRoots] = useState(device.roots?.join("\n") ?? "");
  const [confirm, setConfirm] = useState<"remote" | "local" | null>(null);
  const [failed, setFailed] = useState(false);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const back = () => { if (!busy) shares.manage(""); };
  useBackNavigation(true, back, 45);
  const change = (patch: Partial<ShareConfig>) => setDraft(current => ({ ...current, ...patch }));
  const perform = async (action: () => Promise<void>) => {
    setBusy(true);
    setError("");
    try {
      await action();
      shares.refresh();
      shares.manage("");
    } catch (e) {
      setError(message(e));
      if (confirm === "remote") setFailed(true);
      setConfirm(null);
    } finally {
      setBusy(false);
    }
  };
  const changeConnection = draft.name !== device.name || draft.cwd !== device.cwd || draft.description !== device.description
    || draft.shellPath !== device.shellPath || roots !== (device.roots ?? []).join("\n");
  return (
    <>
      <h1>共享本机</h1>
      <section className="pi-settings-content-section">
        <button type="button" className="pi-model-editor-back" onClick={back}><ArrowLeft size={15} />返回连接</button>
        <form className="pi-settings-card pi-share-form" onSubmit={event => {
          event.preventDefault();
          void perform(() => host.update({
            endpoint: device.endpoint, id: device.id, name: draft.name.trim(), description: draft.description.trim(),
            cwd: draft.cwd.trim(), shellPath: draft.shellPath.trim(), autoStart: draft.autoStart,
            roots: roots.split(/\r?\n/).map(path => path.trim()).filter(Boolean),
          }));
        }}>
          <div className="pi-share-line"><strong>{device.endpoint}</strong><span>{statusLabel[device.state]}</span></div>
          <p>环境 ID · {device.id}　服务器单独配置的名称、描述和目录优先。</p>
          <label>设备名称<input required value={draft.name} onChange={e => change({name:e.target.value})} /></label>
          <label>描述<input value={draft.description} placeholder="例如，iOS 开发设备" onChange={e => change({description:e.target.value})} /></label>
          <label htmlFor="pi-share-cwd">默认工作目录</label>
          <div className="pi-remote-controls">
            <input id="pi-share-cwd" value={draft.cwd} required onChange={e => change({cwd:e.target.value})} />
            <button type="button" aria-label="选择本机目录" onClick={() => void host.chooseDirectory()
              .then(cwd => {if (cwd) change({cwd});}, e => setError(message(e)))}><FolderOpen size={15} /></button>
          </div>
          <details>
            <summary>高级设置</summary>
            <label>允许的根目录（每行一个，留空不限制）
              <textarea rows={3} value={roots} onChange={e => setRoots(e.target.value)} />
            </label>
            <p>限制文件接口和命令启动目录。命令仍以当前用户权限运行。</p>
            <label>Shell 路径<input placeholder="使用系统默认值" value={draft.shellPath} onChange={e => change({shellPath:e.target.value})} /></label>
          </details>
          <div className="pi-share-line">
            启动应用时恢复已开启的共享
            <Switch label="启动应用时恢复已开启的共享" enabled={draft.autoStart} onClick={() => change({autoStart: !draft.autoStart})} />
          </div>
          {changeConnection && device.state === "online" && <p>保存后会重新连接，正在使用此环境的会话将暂停执行。</p>}
          <div className="pi-env-switcher-actions">
            <button className="pi-share-unpair" disabled={busy} type="button" onClick={() => setConfirm("remote")}>解除配对</button>
            <button disabled={busy} type="button" onClick={back}>取消</button>
            <button disabled={busy || !!confirm} className="pi-env-primary-btn" type="submit">保存</button>
          </div>
          {error && <span className="pi-settings-error" role="alert">{error}</span>}
          {failed && !confirm && <button className="pi-share-link" type="button" onClick={() => setConfirm("local")}>仅清除本机配对…</button>}
          {confirm && <InlineConfirmation working={busy} confirmLabel="确认解除配对"
            message={confirm === "local" ? "仅清除本机配对？服务器上的令牌可能仍有效，请在服务器撤销。" : "停止共享并撤销令牌？服务器保留环境记录和会话。"}
            onCancel={() => setConfirm(null)} onConfirm={() => void perform(() => host.unpair(device.endpoint, confirm === "local"))} />}
        </form>
      </section>
    </>
  );
}

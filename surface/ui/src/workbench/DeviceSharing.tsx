import { ArrowLeft, ChevronRight, FolderOpen, Link2, LoaderCircle } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { parseWorkerPairing, type HostSharing, type ShareConfig, type ShareStatus, type SharingSnapshot } from "../host-sharing";
import { ApplicationRequestError } from "../http-client";
import { Switch } from "../primitives/Switch";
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
  return { state, host, find, error, manage: setManage, managed: find(manage) };
}

type Sharing = ReturnType<typeof useSharing>;

// Each row or form owns its pending operation. A slow server must not
// disable actions on the other devices.
export function useShareAction() {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const run = async (action: () => Promise<void>, onError = message) => {
    if (busy) return false;
    setBusy(true);
    setError("");
    try {
      await action();
      return true;
    } catch (e) {
      setError(onError(e));
      return false;
    } finally {
      setBusy(false);
    }
  };
  return { busy, error, setError, run };
}

export function ShareRow({ shares, endpoint, name, standalone }: {
  shares: Sharing; endpoint: string; name: string; standalone?: boolean;
}) {
  const { host, state, find, manage } = shares;
  const device = find(endpoint);
  const { busy, error, setError, run } = useShareAction();
  const [password, setPassword] = useState("");
  const [login, setLogin] = useState(false);
  if (!host || !state) return null;
  const enabled = !!device?.enabled;
  const toggle = async (next: boolean) => {
    const ok = await run(() => device
      ? host.setEnabled(endpoint, next)
      : host.register(endpoint, state.preferredId, login ? password : undefined), e => {
      if (e instanceof ApplicationRequestError && e.status === 401) {
        setLogin(true);
        return login ? "登录失败，请检查密码。" : "";
      }
      return message(e);
    });
    setPassword("");
    if (ok) setLogin(false);
  };
  const dot = device?.state === "paused" ? "offline" : device?.state === "reconnecting" ? "connecting" : device?.state;
  return (
    <div className={"pi-share-row" + (standalone ? " is-standalone" : "")}>
      <div className="pi-share-line">
        <div className="pi-share-title">
          <span>{standalone ? endpoint : "共享本机"}</span>
          {device && <span className="pi-share-status" role="status"><i className={"pi-env-dot is-" + dot} />
            {statusLabel[device.state]} · {device.name}</span>}
        </div>
        {busy && <LoaderCircle className="pi-loading-spinner" size={14} />}
        {device?.state === "error" && <button type="button" className="pi-share-link" disabled={busy} onClick={() => void toggle(true)}>重试</button>}
        {device && <button type="button" className="pi-share-link" onClick={() => manage(endpoint)}>管理 <ChevronRight size={13} /></button>}
        <Switch label={"向 " + name + " 共享本机"} checked={enabled} onChange={toggle} disabled={busy || login} />
      </div>
      {!enabled && <p>{grant}</p>}
      {device?.state === "online" && <p>关窗后继续共享，可在菜单栏或系统托盘中暂停或退出。</p>}
      {device?.state === "reconnecting" && <p>网络恢复后自动重连，已暂停的会话仍需重新选择环境。</p>}
      {login && <form className="pi-remote-controls" onSubmit={event => {event.preventDefault(); void toggle(true);}}>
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
  const { state, host, find } = shares;
  const [paste, setPaste] = useState(false);
  const [raw, setRaw] = useState("");
  const { busy, error, setError, run } = useShareAction();
  const [loginStart, setLoginStart] = useState<boolean | null>(null);
  useEffect(() => {
    if (host) void host.loginStart().then(setLoginStart, e => setError(message(e)));
  }, [host, setError]);
  const pairing = parseWorkerPairing(raw);
  const paired = pairing && find(pairing.endpoint);
  if (!state || !host) return null;
  const standalone = state.devices.filter(d => !saved.includes(d.endpoint));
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
          void run(async () => {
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
        {loginStart !== null && <div className="pi-share-line">
          登录系统时自动启动 pi-go
          <Switch label="登录系统时自动启动 pi-go" disabled={busy} checked={loginStart}
            onChange={enabled => void run(async () => { await host.setLoginStart(enabled); setLoginStart(enabled); })} />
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
  const { busy, error, setError, run } = useShareAction();
  const back = () => { if (!busy) shares.manage(""); };
  useBackNavigation(true, back, 45);
  const change = (patch: Partial<ShareConfig>) => setDraft(current => ({ ...current, ...patch }));
  const perform = async (action: () => Promise<void>) => {
    if (await run(action)) {
      shares.manage("");
    } else {
      if (confirm === "remote") setFailed(true);
      setConfirm(null);
    }
  };
  return (
    <>
      <h1>共享本机</h1>
      <section className="pi-settings-content-section">
        <button type="button" className="pi-settings-back-link" onClick={back}><ArrowLeft size={15} />返回连接</button>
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
            <Switch label="启动应用时恢复已开启的共享" checked={draft.autoStart} onChange={autoStart => change({autoStart})} />
          </div>
          {device.enabled && <p>名称和描述将在下次连接时同步。修改工作目录、允许的根目录或 Shell 会重新连接并暂停相关会话。</p>}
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

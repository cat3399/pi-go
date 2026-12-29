import assert from "node:assert/strict";
import test from "node:test";
import {
  ENVIRONMENT_STATUS_LABELS,
  LOCAL_ENVIRONMENT_ID,
  decodeProjectTarget,
  encodeProjectTarget,
  environmentDisplayName,
  environmentStatusLabel,
  formatWorkerPairingCommand,
  isRemoteEnvironment,
  normalizeEnvironmentId,
  performForkSessionTo,
  projectKey,
  resolveEnvironmentStatus,
  resolveForkTargetCwd,
  resolveNewSessionCreateCwd,
  resolveNewSessionCwdForSwitch,
  sameProject,
  sortEnvironments,
} from "../src/environments.ts";
import {
  ENVIRONMENT_CHANGE_CUSTOM_TYPE,
  EXECUTION_CONTEXT_CUSTOM_TYPE,
  environmentChangeSourceLabel,
  parseEnvironmentChangeMessage,
  visibleMessage,
} from "../src/workbench/message.ts";
import {
  PRESET_DEFAULT,
  PRESET_FULL,
  PRESET_NONE,
  getPresetFromTools,
  getToolNamesForPreset,
} from "../src/tool-presets.ts";
import { RemoteApplicationClient } from "../src/http-client.ts";
import { ApplicationDataStore } from "../src/workbench/application-data.ts";
import { composerDraftKey } from "../src/workbench/composer-drafts.ts";

test("project keys isolate identical paths across environments and handle Windows paths", () => {
  assert.equal(normalizeEnvironmentId(undefined), LOCAL_ENVIRONMENT_ID);
  assert.equal(normalizeEnvironmentId("  "), LOCAL_ENVIRONMENT_ID);
  assert.equal(isRemoteEnvironment("local"), false);
  assert.equal(isRemoteEnvironment("gpu-box"), true);

  const localKey = projectKey("/workspace");
  const explicitLocalKey = projectKey("/workspace/", "local");
  const remoteKey = projectKey("/workspace", "gpu-box");

  assert.equal(localKey, "local::/workspace");
  assert.equal(explicitLocalKey, localKey);
  assert.equal(remoteKey, "gpu-box::/workspace");
  assert.notEqual(localKey, remoteKey);

  assert.equal(sameProject("/workspace/", undefined, "/workspace", "local"), true);
  assert.equal(sameProject("/workspace", "local", "/workspace", "gpu-box"), false);
  assert.equal(projectKey("C:\\Users\\Dev\\App\\", "win-worker", "windows"), "win-worker::c:/users/dev/app");
  assert.equal(projectKey("c:/users/dev/app", "win-worker", "windows"), "win-worker::c:/users/dev/app");
  assert.equal(projectKey("C:\\", "win-worker", "windows"), "win-worker::c:/");
  assert.equal(projectKey("/", "gpu-box", "posix"), "gpu-box::/");

  assert.deepEqual(decodeProjectTarget(encodeProjectTarget("gpu-box", "/workspace")), {
    environmentId: "gpu-box",
    path: "/workspace",
  });
  assert.deepEqual(decodeProjectTarget(encodeProjectTarget("win-worker", "C:\\Work\\App")), {
    environmentId: "win-worker",
    path: "C:\\Work\\App",
  });
  assert.deepEqual(decodeProjectTarget("/legacy/path"), {
    environmentId: "local",
    path: "/legacy/path",
  });
});

test("composerDraftKey keeps local keys compatible and uses new:env:<id>:<path> for remote environments", () => {
  assert.equal(composerDraftKey("s1", "/workspace", "gpu-box"), "session:s1");
  assert.equal(composerDraftKey(null, "/workspace"), "new:/workspace");
  assert.equal(composerDraftKey(null, "/workspace", ""), "new:/workspace");
  assert.equal(composerDraftKey(null, "/workspace", "local"), "new:/workspace");
  assert.equal(composerDraftKey(null, "/workspace", "gpu-box"), "new:env:gpu-box:/workspace");
  assert.equal(composerDraftKey(null, "/workspace", "  gpu-box  "), "new:env:gpu-box:/workspace");
  assert.equal(composerDraftKey(null, "C:\\Work\\App", "win-worker"), "new:env:win-worker:C:\\Work\\App");
  assert.equal(composerDraftKey(null, "", "gpu-box"), "new:env:gpu-box:");
  assert.notEqual(
    composerDraftKey(null, "/workspace", "local"),
    composerDraftKey(null, "/workspace", "gpu-box"),
  );
  assert.notEqual(
    composerDraftKey(null, "/workspace", "gpu-box"),
    composerDraftKey(null, "/workspace", "ssh-dev"),
  );
});

test("new-session environment switch and create CWD resolution never leak Core-local paths to remote environments", () => {
  const environments = [
    { id: "local", name: "Local", driver: "local", status: "online", config: { id: "local", driver: "local" } },
    { id: "gpu-default", name: "GPU Default", driver: "ssh", status: "online", defaultCwd: "/srv/gpu", homeDir: "/home/gpu", config: { id: "gpu-default", driver: "ssh" } },
    { id: "gpu-home", name: "GPU Home", driver: "ssh", status: "online", homeDir: "/home/dev", config: { id: "gpu-home", driver: "ssh" } },
    { id: "gpu-empty", name: "GPU Empty", driver: "worker", status: "offline", config: { id: "gpu-empty", driver: "worker" } },
  ];

  // Local -> remote without targetCwd uses remote defaultCwd, then homeDir, then "" (never local path).
  assert.equal(
    resolveNewSessionCwdForSwitch({
      currentEnvironmentId: "local",
      currentCwd: "/Users/dev/local-repo",
      targetEnvironmentId: "gpu-default",
      localDefaultCwd: "/Users/dev",
      environments,
    }),
    "/srv/gpu",
  );
  assert.equal(
    resolveNewSessionCwdForSwitch({
      currentEnvironmentId: "local",
      currentCwd: "/Users/dev/local-repo",
      targetEnvironmentId: "gpu-home",
      localDefaultCwd: "/Users/dev",
      environments,
    }),
    "/home/dev",
  );
  assert.equal(
    resolveNewSessionCwdForSwitch({
      currentEnvironmentId: "local",
      currentCwd: "/Users/dev/local-repo",
      targetEnvironmentId: "gpu-empty",
      localDefaultCwd: "/Users/dev",
      environments,
    }),
    "",
  );

  // Explicit targetCwd always wins.
  assert.equal(
    resolveNewSessionCwdForSwitch({
      currentEnvironmentId: "local",
      currentCwd: "/Users/dev/local-repo",
      targetEnvironmentId: "gpu-empty",
      targetCwd: "  /custom/remote  ",
      localDefaultCwd: "/Users/dev",
      environments,
    }),
    "/custom/remote",
  );

  // Remote -> local without targetCwd restores localDefaultCwd (never keeps remote path).
  assert.equal(
    resolveNewSessionCwdForSwitch({
      currentEnvironmentId: "gpu-default",
      currentCwd: "/srv/gpu",
      targetEnvironmentId: "local",
      localDefaultCwd: "/Users/dev",
      environments,
    }),
    "/Users/dev",
  );

  // Remote A -> Remote B without targetCwd clears or picks Remote B's default (never keeps Remote A's path).
  assert.equal(
    resolveNewSessionCwdForSwitch({
      currentEnvironmentId: "gpu-default",
      currentCwd: "/srv/gpu",
      targetEnvironmentId: "gpu-empty",
      localDefaultCwd: "/Users/dev",
      environments,
    }),
    "",
  );

  // Same environment with empty targetCwd preserves currentCwd.
  assert.equal(
    resolveNewSessionCwdForSwitch({
      currentEnvironmentId: "gpu-default",
      currentCwd: "/srv/custom",
      targetEnvironmentId: "gpu-default",
      localDefaultCwd: "/Users/dev",
      environments,
    }),
    "/srv/custom",
  );

  // Session creation falls back to Core defaultCwd only for local environment.
  assert.equal(resolveNewSessionCreateCwd("", "local", "/Users/dev"), "/Users/dev");
  assert.equal(resolveNewSessionCreateCwd("/Users/dev/repo", "local", "/Users/dev"), "/Users/dev/repo");
  assert.equal(resolveNewSessionCreateCwd("", "gpu-empty", "/Users/dev"), "");
  assert.equal(resolveNewSessionCreateCwd("/srv/gpu", "gpu-default", "/Users/dev"), "/srv/gpu");
});

test("worker pairing command and environment sorting/display helpers", () => {
  assert.equal(
    formatWorkerPairingCommand("https://pi.example.com:30141/", "piw_tok-123.abc", "gpu-box_01"),
    "pi-go worker --hub https://pi.example.com:30141 --token piw_tok-123.abc --id gpu-box_01",
  );
  // Values outside ^[A-Za-z0-9_.:/@-]+$ (spaces, +, shell metacharacters, empty) are quoted.
  assert.equal(
    formatWorkerPairingCommand("https://pi.example.com/my hub", "tok+plus", "gpu box"),
    "pi-go worker --hub 'https://pi.example.com/my hub' --token 'tok+plus' --id 'gpu box'",
  );
  assert.equal(
    formatWorkerPairingCommand("", "piw_tok123", "gpu-box"),
    "pi-go worker --hub 'http://<hub-host>:30141' --token piw_tok123 --id gpu-box",
  );

  const sorted = sortEnvironments([
    { id: "win-box", name: "Windows", driver: "worker", status: "offline", config: { id: "win-box", driver: "worker" } },
    { id: "local", name: "Local", driver: "local", status: "online", config: { id: "local", driver: "local" } },
    { id: "alpha-ssh", name: "Alpha", driver: "ssh", status: "ready", config: { id: "alpha-ssh", driver: "ssh" } },
  ]);
  assert.deepEqual(sorted.map((item) => item.id), ["local", "alpha-ssh", "win-box"]);
  assert.equal(environmentDisplayName(sorted, "alpha-ssh"), "Alpha");
  assert.equal(environmentDisplayName(sorted, "unknown-env"), "unknown-env");
});

test("honest ready status labels and fallback semantics", () => {
  assert.deepEqual(ENVIRONMENT_STATUS_LABELS, {
    online: "在线",
    ready: "待命",
    connecting: "连接中",
    offline: "离线",
    error: "异常",
  });
  assert.equal(environmentStatusLabel("online"), "在线");
  assert.equal(environmentStatusLabel("ready"), "待命");
  assert.equal(environmentStatusLabel("connecting"), "连接中");
  assert.equal(environmentStatusLabel("offline"), "离线");
  assert.equal(environmentStatusLabel("error"), "异常");

  // Explicit statuses are always preserved.
  assert.equal(resolveEnvironmentStatus({ id: "ssh-1", driver: "ssh", status: "ready" }), "ready");
  assert.equal(resolveEnvironmentStatus({ id: "ssh-1", driver: "ssh", status: "online" }), "online");
  assert.equal(resolveEnvironmentStatus({ id: "w-1", driver: "worker", status: "offline" }), "offline");
  assert.equal(resolveEnvironmentStatus({ id: "ssh-1", driver: "ssh", status: "error" }), "error");

  // Missing envInfo falls back honestly: local -> online, non-local non-worker -> ready, worker -> offline.
  assert.equal(resolveEnvironmentStatus(undefined, "local"), "online");
  assert.equal(resolveEnvironmentStatus(undefined, undefined), "online");
  assert.equal(resolveEnvironmentStatus(undefined, "ssh-unknown"), "ready");
  assert.equal(resolveEnvironmentStatus({ id: "docker-1", driver: "docker", status: "" }, "docker-1"), "ready");
  assert.equal(resolveEnvironmentStatus({ id: "worker-1", driver: "worker", status: "" }, "worker-1"), "offline");
});

test("environment-change timeline records remain visible while execution-context notices stay hidden", () => {
  const envChangeMsg = {
    role: "custom",
    customType: ENVIRONMENT_CHANGE_CUSTOM_TYPE,
    display: true,
    content: "[Execution environment switched to gpu-box (cwd: /srv/train)]",
    details: { environmentId: "gpu-box", cwd: "/srv/train", source: "user" },
  };
  assert.equal(visibleMessage(envChangeMsg), true);
  assert.deepEqual(parseEnvironmentChangeMessage(envChangeMsg), {
    environmentId: "gpu-box",
    cwd: "/srv/train",
    source: "user",
    sourceLabel: "手动",
  });

  assert.equal(environmentChangeSourceLabel("user"), "手动");
  assert.equal(environmentChangeSourceLabel("agent"), "Agent");
  assert.equal(environmentChangeSourceLabel("fork"), "派生");
  assert.equal(environmentChangeSourceLabel(""), undefined);

  // Fallback text parsing if details are omitted.
  const textOnlyEnvChange = {
    role: "custom",
    customType: ENVIRONMENT_CHANGE_CUSTOM_TYPE,
    content: "[Execution environment switched to ssh-b (cwd: /srv/b)]",
  };
  assert.equal(visibleMessage(textOnlyEnvChange), true);
  assert.deepEqual(parseEnvironmentChangeMessage(textOnlyEnvChange), {
    environmentId: "ssh-b",
    cwd: "/srv/b",
  });

  // Hidden execution-context messages must never show.
  assert.equal(visibleMessage({
    role: "custom",
    customType: EXECUTION_CONTEXT_CUSTOM_TYPE,
    display: false,
    content: "active env notice",
  }), false);
  assert.equal(visibleMessage({
    role: "custom",
    customType: EXECUTION_CONTEXT_CUSTOM_TYPE,
    content: "active env notice without explicit display flag",
  }), false);
});

test("ApplicationDataStore keeps identical /workspace paths across environments isolated and tracks environment_changed events", async () => {
  const calls = [];
  const subscriptions = [];
  let sequence = 0;

  const localSession = {
    id: "sess-local",
    environmentId: "local",
    cwd: "/workspace",
    projectRoot: "/workspace",
    path: "/local/sess-local.jsonl",
    created: "2026-01-01T00:00:00Z",
    modified: "2026-01-02T00:00:00Z",
    messageCount: 2,
    firstMessage: "local prompt",
  };
  const remoteSession = {
    id: "sess-remote",
    environmentId: "gpu-box",
    cwd: "/workspace",
    projectRoot: "/workspace",
    path: "/remote/sess-remote.jsonl",
    created: "2026-01-01T00:00:00Z",
    modified: "2026-01-03T00:00:00Z",
    messageCount: 3,
    firstMessage: "gpu prompt",
  };
  const remoteSessionMore = {
    ...remoteSession,
    id: "sess-remote-2",
    modified: "2026-01-01T12:00:00Z",
    firstMessage: "older gpu prompt",
  };

  const localEnv = {
    id: "local",
    name: "Local",
    driver: "local",
    status: "online",
    config: { id: "local", driver: "local" },
  };
  const gpuEnv = {
    id: "gpu-box",
    name: "GPU Box",
    driver: "worker",
    status: "offline",
    config: { id: "gpu-box", driver: "worker" },
  };

  const client = {
    kind: "remote",
    endpoint: "https://hub.test",
    async readApplicationResource(kind, query = {}) {
      calls.push({ kind, query });
      if (kind === "overview") {
        const projects = [
          {
            project: { environmentId: "gpu-box", path: "/workspace", modified: remoteSession.modified, sessionCount: 2 },
            sessions: { version: "gpu", start: 0, total: 2, sessions: [remoteSession], next: "gpu-page-2" },
          },
          {
            project: { environmentId: "local", path: "/workspace", modified: localSession.modified, sessionCount: 1 },
            sessions: { version: "local", start: 0, total: 1, sessions: [localSession] },
          },
        ];
        const data = {
          agentDir: "/agent",
          defaultCwd: "/workspace",
          environments: [localEnv, gpuEnv],
          projects: projects.map((item) => item.project),
          sessionCount: 3,
          runningSessionIds: [],
          directory: { version: "proj-v1", start: 0, total: 2, projects },
        };
        return { token: "ov-1", data, cursor: `EpochA:${sequence}` };
      }
      if (kind === "directory") {
        assert.equal(query.environmentId, "gpu-box");
        assert.equal(query.project, "/workspace");
        assert.equal(query.cursor, "gpu-page-2");
        return {
          token: "dir-gpu-2",
          data: { version: "gpu", start: 1, total: 2, sessions: [remoteSessionMore] },
        };
      }
      throw new Error(`unexpected application resource: ${kind}`);
    },
    subscribe(after, observer, sessions) {
      const sub = { after, observer, sessions, closed: false, ready: Promise.resolve(), close() { this.closed = true; } };
      subscriptions.push(sub);
      return sub;
    },
  };

  const emit = (event) => {
    const envelope = { sessionId: "", sequence: ++sequence, cursor: `EpochA:${sequence}`, event };
    subscriptions.at(-1).observer.onEvent(envelope);
  };

  const store = new ApplicationDataStore(client);
  await store.start();

  // Both projects with path "/workspace" coexist without colliding!
  assert.equal(store.snapshot.projects.length, 2);
  assert.deepEqual(
    store.snapshot.projects.map((p) => `${p.environmentId}::${p.path}`),
    ["gpu-box::/workspace", "local::/workspace"],
  );
  assert.deepEqual(store.directory("/workspace", "", "local").sessions.map((s) => s.id), ["sess-local"]);
  assert.deepEqual(store.directory("/workspace", "", "gpu-box").sessions.map((s) => s.id), ["sess-remote"]);

  // Loading more sessions for gpu-box::/workspace passes environmentId and leaves local::/workspace untouched.
  await store.loadDirectory("/workspace", "", true, false, "gpu-box");
  assert.deepEqual(
    store.directory("/workspace", "", "gpu-box").sessions.map((s) => s.id),
    ["sess-remote", "sess-remote-2"],
  );
  assert.deepEqual(
    store.directory("/workspace", "", "local").sessions.map((s) => s.id),
    ["sess-local"],
  );

  // Live environment_changed SSE events update environments list without refetching overview.
  const overviewCountBefore = calls.filter((c) => c.kind === "overview").length;
  emit({
    type: "environment_changed",
    change: "status_changed",
    envId: "gpu-box",
    info: { ...gpuEnv, status: "online", os: "linux", arch: "amd64" },
  });
  assert.equal(store.snapshot.environments.find((e) => e.id === "gpu-box").status, "online");
  assert.equal(store.snapshot.environments.find((e) => e.id === "gpu-box").os, "linux");

  emit({
    type: "environment_changed",
    change: "config_saved",
    envId: "docker-dev",
    info: {
      id: "docker-dev",
      name: "Docker Dev",
      driver: "docker",
      status: "online",
      config: { id: "docker-dev", driver: "docker", docker: { container: "dev" } },
    },
  });
  assert.deepEqual(store.snapshot.environments.map((e) => e.id), ["local", "docker-dev", "gpu-box"]);

  emit({
    type: "environment_changed",
    change: "config_deleted",
    envId: "docker-dev",
  });
  assert.deepEqual(store.snapshot.environments.map((e) => e.id), ["local", "gpu-box"]);
  assert.equal(calls.filter((c) => c.kind === "overview").length, overviewCountBefore);

  store.stop();
});

test("RemoteApplicationClient routes environment management and env-scoped workspace HTTP endpoints", async () => {
  const requests = [];
  const uploads = [];
  const downloads = [];

  const envInfo = {
    id: "ssh-dev",
    name: "SSH Dev",
    driver: "ssh",
    status: "online",
    config: { id: "ssh-dev", driver: "ssh", ssh: { host: "10.0.0.2" } },
  };

  const transport = {
    async request(endpoint, path, token, init = {}) {
      requests.push({ endpoint, path, token, method: init.method ?? "GET", body: init.body });
      if (path === "/api/v1/environments" && (init.method ?? "GET") === "GET") {
        return { status: 200, body: JSON.stringify({ environments: [envInfo] }) };
      }
      if (path === "/api/v1/environments" && init.method === "POST") {
        return { status: 200, body: JSON.stringify({ environment: envInfo }) };
      }
      if (path === "/api/v1/environments/ssh-dev" && init.method === "DELETE") {
        return { status: 204, body: "" };
      }
      if (path === "/api/v1/environments/ssh-dev/test" || path === "/api/v1/environments/test") {
        return { status: 200, body: JSON.stringify({ environment: envInfo }) };
      }
      if (path === "/api/v1/environments/worker-token") {
        return { status: 200, body: JSON.stringify({ token: "piw_secret", environment: envInfo }) };
      }
      if (path.startsWith("/api/v1/sessions/s1/fork-to")) {
        return { status: 201, body: JSON.stringify({ sessionId: "s2", environmentId: "ssh-dev", revision: 2, model: null, thinkingLevel: "off" }) };
      }
      if (path.startsWith("/api/v1/projects")) {
        return { status: 200, body: JSON.stringify({ project: { environmentId: "ssh-dev", path: "/workspace", modified: "2026-01-01T00:00:00Z", sessionCount: 0 } }) };
      }
      if (path.includes("type=meta")) {
        return { status: 200, body: JSON.stringify({ size: 10, language: "plaintext", mime: "image/png" }) };
      }
      if (path.startsWith("/api/v1/sessions/s1/commands")) {
        return { status: 200, body: JSON.stringify({ data: { state: "completed", environmentId: "ssh-dev", cwd: "/workspace" } }) };
      }
      if (path.startsWith("/api/v1/skills") && (init.method ?? "GET") === "GET") {
        return { status: 200, body: JSON.stringify({ skills: [], diagnostics: [], projectResourcesLoaded: true }) };
      }
      if (path === "/api/v1/skills" && init.method === "PATCH") {
        return { status: 200, body: JSON.stringify({ success: true }) };
      }
      return { status: 200, body: JSON.stringify({ ok: true }) };
    },
    async upload(endpoint, path, token, files) {
      uploads.push({ endpoint, path, token, fileNames: files.map((f) => f.name) });
      return { status: 200, body: JSON.stringify({ uploaded: files.map((f) => f.name), skipped: [], errors: [] }) };
    },
    async download(endpoint, path, token, name) {
      downloads.push({ endpoint, path, token, name });
    },
    subscribe() {
      return { ready: Promise.resolve(), close() {} };
    },
    close() {},
  };

  const client = new RemoteApplicationClient("https://hub.example.com", transport, "tok");

  // Environment CRUD & pairing
  assert.deepEqual(await client.environments(), [envInfo]);
  assert.deepEqual(await client.saveEnvironment(envInfo.config), envInfo);
  await client.deleteEnvironment("ssh-dev");
  assert.deepEqual(await client.testEnvironment("ssh-dev"), envInfo);
  assert.deepEqual(await client.testEnvironmentConfig(envInfo.config), envInfo);
  assert.deepEqual(await client.createWorkerPairingToken({ id: "w1", driver: "worker" }), {
    token: "piw_secret",
    environment: envInfo,
  });
  await client.forkSessionTo("s1", { leafId: "e1", environmentId: "ssh-dev", cwd: "/workspace" });

  // Browse / Trust / Worktrees / FileIndex / Git: local omits env, remote includes env
  await client.browseDirectories("/workspace");
  await client.browseDirectories("/workspace", "local");
  await client.browseDirectories("/workspace", "ssh-dev");
  await client.models("/workspace", "local");
  await client.models("/workspace", "ssh-dev");
  await client.projectTrust("/workspace", "local");
  await client.projectTrust("/workspace", "ssh-dev");
  await client.trustProject("/workspace", "local");
  await client.trustProject("/workspace", "ssh-dev");
  await client.listWorktrees("/workspace", "ssh-dev");
  await client.addWorktree("/workspace", "feat", "ssh-dev");
  await client.removeWorktree("/workspace", "/workspace-wt", true, "ssh-dev");
  await client.queryFileIndex("/workspace", "main", "ssh-dev");
  await client.gitStatus("/workspace", "ssh-dev");
  await client.gitDiff("/workspace", "/workspace/a.go", "ssh-dev");

  // Projects & Sessions: include environmentId only when non-local
  await client.addProject("/workspace", "local");
  await client.addProject("/workspace", "ssh-dev");
  await client.removeProject("/workspace", "local");
  await client.removeProject("/workspace", "ssh-dev");
  await client.createSession({ cwd: "/workspace", environmentId: "local" });
  await client.createSession({ cwd: "/workspace", environmentId: "ssh-dev" });

  // Files API: local POSIX uses wildcard, remote or Windows (: / \) uses query ?path=...
  await client.listFiles("/workspace/app", "local");
  await client.listFiles("/workspace/app", "ssh-dev");
  await client.listFiles("C:\\Users\\dev\\app", "local");
  await client.listFiles("C:\\Users\\dev\\app", "win-worker");
  await client.deleteFile("/workspace/a.txt", "local");
  await client.deleteFile("/workspace/a.txt", "ssh-dev");
  await client.deleteFile("C:\\Users\\dev\\a.txt", "local");
  await client.inspectUploadTargets("/workspace", ["a.txt"], "ssh-dev");
  const file = new File(["hello"], "a.txt", { type: "text/plain" });
  await client.uploadFiles("/workspace", [file], "overwrite", "ssh-dev");
  await client.downloadFile("/workspace/a.bin", "ssh-dev");
  await client.downloadFile("/tmp/pi-term.log", LOCAL_ENVIRONMENT_ID);
  const localLogPreview = await client.previewFile("/tmp/pi-term.log", LOCAL_ENVIRONMENT_ID);
  assert.equal(localLogPreview.environmentId, undefined);
  const preview = await client.previewFile("C:\\Users\\dev\\pic.png", "win-worker");
  assert.equal(
    preview.sourceUrl,
    "https://hub.example.com/api/v1/files?path=C%3A%5CUsers%5Cdev%5Cpic.png&env=win-worker&type=read&token=tok",
  );

  // Switch environment command dispatch
  await client.dispatch("s1", { type: "switch_environment", environmentId: "ssh-dev", cwd: "/workspace" });

  // Skills API: local omits env/environmentId, remote includes env query / environmentId body
  const localSkills = await client.skills("/workspace");
  assert.equal(localSkills.projectResourcesLoaded, true);
  await client.skills("/workspace", "local");
  await client.skills("/workspace", "ssh-dev");
  await client.setSkillModelInvocation("/workspace", "/workspace/.pi-go/skills/review/SKILL.md", true);
  await client.setSkillModelInvocation("/workspace", "/workspace/.pi-go/skills/review/SKILL.md", false, "local");
  await client.setSkillModelInvocation("/workspace", "/workspace/.pi-go/skills/review/SKILL.md", true, "ssh-dev");

  const findReq = (predicate) => requests.find(predicate);
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/models?cwd=%2Fworkspace"));
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/models?cwd=%2Fworkspace&env=ssh-dev"));
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/system/cwd/browse?path=%2Fworkspace"));
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/system/cwd/browse?path=%2Fworkspace&env=ssh-dev"));
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/system/project-trust?cwd=%2Fworkspace"));
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/system/project-trust?cwd=%2Fworkspace&env=ssh-dev"));
  assert.ok(findReq((r) => r.method === "POST" && r.path === "/api/v1/system/project-trust" && r.body === JSON.stringify({ cwd: "/workspace" })));
  assert.ok(findReq((r) => r.method === "POST" && r.path === "/api/v1/system/project-trust" && r.body === JSON.stringify({ cwd: "/workspace", environmentId: "ssh-dev" })));
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/worktrees?cwd=%2Fworkspace&env=ssh-dev"));
  assert.ok(findReq((r) => r.method === "POST" && r.path === "/api/v1/worktrees" && r.body === JSON.stringify({ cwd: "/workspace", branch: "feat", environmentId: "ssh-dev" })));
  assert.ok(findReq((r) => r.method === "DELETE" && r.path === "/api/v1/worktrees" && r.body === JSON.stringify({ cwd: "/workspace", path: "/workspace-wt", force: true, environmentId: "ssh-dev" })));
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/file-index?cwd=%2Fworkspace&q=main&env=ssh-dev"));
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/git/status?cwd=%2Fworkspace&env=ssh-dev"));
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/git/diff?cwd=%2Fworkspace&path=%2Fworkspace%2Fa.go&env=ssh-dev"));

  assert.ok(findReq((r) => r.method === "POST" && r.path === "/api/v1/projects" && r.body === JSON.stringify({ path: "/workspace" })));
  assert.ok(findReq((r) => r.method === "POST" && r.path === "/api/v1/projects" && r.body === JSON.stringify({ path: "/workspace", environmentId: "ssh-dev" })));
  assert.ok(findReq((r) => r.method === "DELETE" && r.path === "/api/v1/projects" && r.body === JSON.stringify({ path: "/workspace" })));
  assert.ok(findReq((r) => r.method === "DELETE" && r.path === "/api/v1/projects" && r.body === JSON.stringify({ path: "/workspace", environmentId: "ssh-dev" })));
  assert.ok(findReq((r) => r.method === "POST" && r.path === "/api/v1/sessions" && r.body === JSON.stringify({ cwd: "/workspace" })));
  assert.ok(findReq((r) => r.method === "POST" && r.path === "/api/v1/sessions" && r.body === JSON.stringify({ cwd: "/workspace", environmentId: "ssh-dev" })));

  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/files/workspace/app?type=list"));
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/files?path=%2Fworkspace%2Fapp&env=ssh-dev&type=list"));
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/files?path=C%3A%5CUsers%5Cdev%5Capp&type=list"));
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/files?path=C%3A%5CUsers%5Cdev%5Capp&env=win-worker&type=list"));
  assert.ok(findReq((r) => r.method === "DELETE" && r.path === "/api/v1/files/workspace/a.txt"));
  assert.ok(findReq((r) => r.method === "DELETE" && r.path === "/api/v1/files?path=%2Fworkspace%2Fa.txt&env=ssh-dev"));
  assert.ok(findReq((r) => r.method === "DELETE" && r.path === "/api/v1/files?path=C%3A%5CUsers%5Cdev%5Ca.txt"));
  assert.ok(findReq((r) => r.method === "POST" && r.path === "/api/v1/files?path=%2Fworkspace&env=ssh-dev&type=upload-check"));
  assert.deepEqual(uploads, [{
    endpoint: "https://hub.example.com",
    path: "/api/v1/files?path=%2Fworkspace&env=ssh-dev&type=upload&conflict=overwrite",
    token: "tok",
    fileNames: ["a.txt"],
  }]);
  assert.deepEqual(downloads, [
    {
      endpoint: "https://hub.example.com",
      path: "/api/v1/files?path=%2Fworkspace%2Fa.bin&env=ssh-dev&type=download",
      token: "tok",
      name: "a.bin",
    },
    {
      endpoint: "https://hub.example.com",
      path: "/api/v1/files/tmp/pi-term.log?type=download",
      token: "tok",
      name: "pi-term.log",
    },
  ]);
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/files/tmp/pi-term.log?type=meta"));
  assert.ok(findReq((r) => r.method === "POST" && r.path === "/api/v1/sessions/s1/commands" && r.body === JSON.stringify({ type: "switch_environment", environmentId: "ssh-dev", cwd: "/workspace" })));
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/skills?cwd=%2Fworkspace"));
  assert.ok(findReq((r) => r.method === "GET" && r.path === "/api/v1/skills?cwd=%2Fworkspace&env=ssh-dev"));
  assert.ok(findReq((r) =>
    r.method === "PATCH"
    && r.path === "/api/v1/skills"
    && r.body === JSON.stringify({
      cwd: "/workspace",
      filePath: "/workspace/.pi-go/skills/review/SKILL.md",
      disableModelInvocation: true,
    })));
  assert.ok(findReq((r) =>
    r.method === "PATCH"
    && r.path === "/api/v1/skills"
    && r.body === JSON.stringify({
      cwd: "/workspace",
      filePath: "/workspace/.pi-go/skills/review/SKILL.md",
      disableModelInvocation: false,
    })));
  assert.ok(findReq((r) =>
    r.method === "PATCH"
    && r.path === "/api/v1/skills"
    && r.body === JSON.stringify({
      cwd: "/workspace",
      filePath: "/workspace/.pi-go/skills/review/SKILL.md",
      disableModelInvocation: true,
      environmentId: "ssh-dev",
    })));
});

test("forkSessionTo resolves fallback CWD, calls client.forkSessionTo, refreshes snapshot, and selects forked session", async () => {
  const environments = [
    { id: "local", name: "Local", driver: "local", status: "online", config: { id: "local", driver: "local" } },
    { id: "ssh-gpu", name: "SSH GPU", driver: "ssh", status: "ready", defaultCwd: "/srv/gpu", homeDir: "/home/gpu", config: { id: "ssh-gpu", driver: "ssh" } },
    { id: "docker-ci", name: "Docker CI", driver: "docker", status: "ready", homeDir: "/root", config: { id: "docker-ci", driver: "docker" } },
    { id: "worker-empty", name: "Worker Empty", driver: "worker", status: "offline", config: { id: "worker-empty", driver: "worker" } },
  ];

  assert.equal(resolveForkTargetCwd({ targetEnvironmentId: "ssh-gpu", environments }), "/srv/gpu");
  assert.equal(resolveForkTargetCwd({ targetEnvironmentId: "docker-ci", environments }), "/root");
  assert.equal(resolveForkTargetCwd({ targetEnvironmentId: "local", localDefaultCwd: "/Users/dev", environments }), "/Users/dev");
  assert.equal(resolveForkTargetCwd({ targetEnvironmentId: "ssh-gpu", targetCwd: " /custom/path ", environments }), "/custom/path");
  assert.equal(resolveForkTargetCwd({ targetEnvironmentId: "worker-empty", localDefaultCwd: "/Users/dev", environments }), "");

  const trace = [];
  const client = {
    async forkSessionTo(sessionId, request) {
      trace.push({ step: "fork", sessionId, request });
      return { sessionId: "forked-s2", environmentId: request.environmentId, revision: 9, model: null, thinkingLevel: "off" };
    },
  };

  // Optional cwd resolves from target environment defaultCwd, then refreshes snapshot before selecting new session.
  const created = await performForkSessionTo({
    client,
    sessionId: "offline-s1",
    environmentId: "ssh-gpu",
    localDefaultCwd: "/Users/dev",
    environments,
    async refreshSnapshot() {
      trace.push({ step: "refreshSnapshot" });
    },
    async selectSession(id) {
      trace.push({ step: "selectSession", id });
    },
  });

  assert.equal(created?.sessionId, "forked-s2");
  assert.deepEqual(trace, [
    { step: "fork", sessionId: "offline-s1", request: { environmentId: "ssh-gpu", cwd: "/srv/gpu" } },
    { step: "refreshSnapshot" },
    { step: "selectSession", id: "forked-s2" },
  ]);

  // Rejects cleanly when target CWD cannot be resolved, without calling backend.
  await assert.rejects(
    performForkSessionTo({
      client,
      sessionId: "offline-s1",
      environmentId: "worker-empty",
      localDefaultCwd: "/Users/dev",
      environments,
      async refreshSnapshot() { throw new Error("should not refresh"); },
      async selectSession() { throw new Error("should not select"); },
    }),
    /目标工作目录/,
  );

  // Rejects cleanly when client does not support forkSessionTo.
  await assert.rejects(
    performForkSessionTo({
      client: {},
      sessionId: "offline-s1",
      environmentId: "ssh-gpu",
      cwd: "/srv/gpu",
      environments,
      async refreshSnapshot() {},
      async selectSession() {},
    }),
    /不支持跨环境派生会话/,
  );

  // Propagates backend error without refreshing or selecting.
  await assert.rejects(
    performForkSessionTo({
      client: {
        async forkSessionTo() {
          throw new Error("target environment offline");
        },
      },
      sessionId: "offline-s1",
      environmentId: "ssh-gpu",
      cwd: "/srv/gpu",
      environments,
      async refreshSnapshot() { throw new Error("should not refresh on error"); },
      async selectSession() { throw new Error("should not select on error"); },
    }),
    /target environment offline/,
  );
});

test("default and full tool presets include the built-in pi-go control tool", () => {
  assert.ok(PRESET_DEFAULT.includes("pi-go"));
  assert.ok(PRESET_FULL.includes("pi-go"));
  assert.deepEqual(PRESET_NONE, []);
  assert.deepEqual(getToolNamesForPreset("default"), PRESET_DEFAULT);
  assert.deepEqual(getToolNamesForPreset("full"), PRESET_FULL);
  assert.equal(
    getPresetFromTools(PRESET_DEFAULT.map((name) => ({ name, description: "", active: true }))),
    "default",
  );
  assert.equal(
    getPresetFromTools(PRESET_FULL.map((name) => ({ name, description: "", active: true }))),
    "full",
  );
});

test("desktop registration uses current login and the create-only endpoint", async () => {
  const calls = [];
  const client = new RemoteApplicationClient("https://office.example/pi", {
    async request(endpoint, path, token, init) {
      calls.push({endpoint, path, token, ...init});
      return {status:200, body:JSON.stringify({environment:{id:"mac-2"},token:"piw_fixture"})};
    }
  }, "current-login");
  const pairing = await client.registerWorker("mac");
  assert.equal(pairing.environment.id, "mac-2");
  assert.deepEqual(calls, [{ endpoint:"https://office.example/pi", path:"/api/v1/environments/worker-register",
    token:"current-login", method:"POST", body:JSON.stringify({id:"mac"}) }]);
});

test("desktop accepts only pairing data from the server", async () => {
  const { parseWorkerPairing } = await import("../src/host-sharing.ts");
  const expected = { endpoint:"https://example.net/pi", id:"Laptop", token:"piw_test-fixture" };
  assert.deepEqual(parseWorkerPairing(JSON.stringify({...expected,endpoint:expected.endpoint+"/"})),expected);
  const command = formatWorkerPairingCommand(expected.endpoint, expected.token, expected.id);
  assert.equal(parseWorkerPairing(command), null);
  for (const input of [
    "", "invalid", "null", command+"; echo hello", command+" --root /tmp",
    JSON.stringify({...expected,id:"local"}), JSON.stringify({...expected,token:"login-token"}),
    JSON.stringify({...expected,endpoint:"https://user:pwd@example.net"}),
    JSON.stringify({...expected,endpoint:"file:///Applications"}),
    JSON.stringify({...expected,endpoint:"https://example.net/?token=other"}),
  ]) assert.equal(parseWorkerPairing(input),null);
});

test("failed local pairing rolls back only the server identity just allocated", async () => {
  const { registerAndPair } = await import("../src/host-sharing.ts");
  const calls = [];
  const client = new RemoteApplicationClient("https://example.test/pi", {
    async request(endpoint, path, token, init) {
      calls.push([init.method, path, token, JSON.parse(init.body)]);
      return init.method === "DELETE" ? {status: 204, body: ""} :
        {status: 200, body: JSON.stringify({environment:{id:"studio-2"}, token:"piw_test"})};
    },
  }, "login");
  await assert.rejects(registerAndPair(client, "studio", async value => {
    assert.equal(value.id, "studio-2");
    throw new Error("vault locked");
  }), /vault locked/);
  assert.deepEqual(calls, [
    ["POST", "/api/v1/environments/worker-register", "login", {id:"studio"}],
    ["DELETE", "/api/v1/environments/studio-2/registration", "login", {token:"piw_test"}],
  ]);
  calls.length = 0;
  await registerAndPair(client, "studio", async () => {});
  assert.equal(calls.length, 1);
  await client.createWorkerPairingToken({id:"mac",driver:"worker"});
  await client.rotateWorkerToken("mac");
  assert.equal(calls[1][1], "/api/v1/environments/worker-token");
  assert.equal(calls[2][1], "/api/v1/environments/worker-rotate");
});

export interface Thread {
  box: string;
  n: number;
  title: string;
  agent?: string;
  state?: string;
  unread?: boolean;
  created?: string;
}

export interface Box {
  id: string;
  uid?: string;
  state: string;
  machine?: string;
  worker?: string;
  image?: string;
  project?: string;
  kind?: string;
  branch?: string;
  base?: string;
  class?: string;
  vcpus: number;
  mem_mib: number;
  generation?: number;
  uploaded?: number;
  changes?: number;
  unpushed?: number;
  added?: number;
  removed?: number;
  created?: string;
  egress?: "open" | "deny" | "allowlist" | string;
  domains?: string[];
  inbound?: "proxy" | "locked" | string;
  threads?: Thread[];
}

export interface Worker {
  id: string;
  name: string;
  class?: string;
  classes?: string[];
  version?: string;
  arch?: string;
  cpus: number;
  mem_mib: number;
  used_mib?: number;
  reserved_mib?: number;
  online: boolean;
  lead?: boolean;
  draining?: boolean;
  disk?: { free?: number; total?: number };
}

export interface Project {
  id: string;
  slug: string;
}

export interface Snapshot {
  id: string;
  kind: "sleep" | "checkpoint" | "template" | string;
  box?: string;
  project?: string;
  generation: number;
  branch?: string;
  created: string;
  class?: string;
  worker?: string;
  local: boolean;
  bucket: "uploaded" | "pending" | "none" | string;
  vcpus?: number;
  mem_mib?: number;
}

export interface BoxDiff {
  branch?: string;
  status: string;
  diff: string;
}

export interface BoxPort {
  port: number;
  loopback?: boolean;
}

export interface BoxStatus {
  id?: string;
  state?: string;
  ports?: BoxPort[];
  threads?: Thread[];
}

export interface BoxNetwork {
  id: string;
  egress: "open" | "deny" | "allowlist";
  domains: string[];
  inbound: "proxy" | "locked";
  source?: Record<string, string>;
  logins_hosts?: string[];
  applied: "live" | "on_wake" | string;
}

export interface ConfigDoc {
  name?: string;
  version: number;
  content: string;
}

export interface Configs {
  machine: ConfigDoc;
  user: ConfigDoc;
  on?: Record<string, ConfigDoc>;
}

export interface AuthEntry {
  name: string;
  kind?: string;
  health: string;
  protocol?: string;
  base_url?: string;
  hosts?: string[];
  expires_at?: string;
  detail?: string;
}

export interface AgentInfo {
  name: string;
  builtin: boolean;
  hosts?: string[];
  sync_paths?: string[];
  threads: number;
}

export interface APIToken {
  id: string;
  name: string;
  scopes: string[];
  boxes?: string[];
  session?: boolean;
  created: string;
  expires?: string;
  last_used?: string;
}

export interface SessionInfo {
  authenticated: boolean;
  token?: APIToken;
  preview_listen?: string;
}

export interface SSEEvent {
  type: string;
  id?: string;
  n?: number;
  box?: Box;
  thread?: Thread;
  worker?: Worker;
}

export interface HeadlessEvent {
  type: string;
  session_id?: string;
  text?: string;
  tool?: string;
  input?: unknown;
  output?: string;
  is_error?: boolean;
  exit_code?: number;
  error?: string;
  usage?: {
    input_tokens?: number;
    output_tokens?: number;
    cache_read_tokens?: number;
    cost_usd?: number;
  };
}

export class APIError extends Error {
  constructor(
    message: string,
    public status: number,
    public code?: string,
  ) {
    super(message);
  }
}

export class HutchAPI {
  private async request<T>(path: string, init?: RequestInit): Promise<T> {
    const headers = new Headers(init?.headers);
    if (init?.body && !headers.has("Content-Type")) {
      headers.set("Content-Type", "application/json");
    }
    const resp = await fetch(path, {
      ...init,
      headers,
      credentials: "same-origin",
    });
    const text = await resp.text();
    let parsed: unknown = null;
    if (text) {
      try {
        parsed = JSON.parse(text);
      } catch {
        parsed = text;
      }
    }
    if (!resp.ok) {
      const obj = typeof parsed === "object" && parsed !== null ? (parsed as Record<string, unknown>) : null;
      const msg = obj && "error" in obj ? String(obj.error) : `${resp.status} ${resp.statusText}`;
      const code = obj && "code" in obj ? String(obj.code) : undefined;
      throw new APIError(msg, resp.status, code);
    }
    return parsed as T;
  }

  health() {
    return this.request<{ status: string; version: string; api_listen: string }>("/v1/health");
  }
  getSession() {
    return this.request<SessionInfo>("/v1/session");
  }
  loginWithCode(code: string) {
    return this.request<SessionInfo>("/v1/session", {
      method: "POST",
      body: JSON.stringify({ code }),
    });
  }
  loginWithToken(token: string) {
    return this.request<SessionInfo>("/v1/session", {
      method: "POST",
      body: JSON.stringify({ token }),
    });
  }
  logout() {
    return this.request<{ authenticated: boolean }>("/v1/session", { method: "DELETE" });
  }

  listBoxes() {
    return this.request<Box[]>("/v1/boxes");
  }
  getBox(id: string) {
    return this.request<Box>(`/v1/boxes/${encodeURIComponent(id)}`);
  }
  createBox(body: {
    id?: string;
    project?: string;
    image?: string;
    branch?: string;
    from?: string;
    vcpus?: number;
    mem_mib?: number;
    egress?: string;
    domains?: string[];
  }) {
    return this.request<Box>("/v1/boxes", { method: "POST", body: JSON.stringify(body) });
  }
  wakeBox(id: string) {
    return this.request<Box>(`/v1/boxes/${encodeURIComponent(id)}/wake`, { method: "POST" });
  }
  sleepBox(id: string) {
    return this.request<Box>(`/v1/boxes/${encodeURIComponent(id)}/sleep`, { method: "POST" });
  }
  removeBox(id: string) {
    return this.request<{ deleted: boolean }>(`/v1/boxes/${encodeURIComponent(id)}`, { method: "DELETE" });
  }
  forkBox(
    id: string,
    body: {
      name?: string;
      branch?: string;
      worker?: string;
      from?: "now" | "snapshot";
      vcpus?: number;
      mem_mib?: number;
    },
  ) {
    return this.request<Box>(`/v1/boxes/${encodeURIComponent(id)}/fork`, {
      method: "POST",
      body: JSON.stringify(body),
    });
  }
  snapshotBox(id: string) {
    return this.request<Snapshot>(`/v1/boxes/${encodeURIComponent(id)}/snapshot`, { method: "POST" });
  }

  getNetwork(id: string) {
    return this.request<BoxNetwork>(`/v1/boxes/${encodeURIComponent(id)}/network`);
  }
  patchNetwork(id: string, body: { egress?: string; domains?: string[]; inbound?: string }) {
    return this.request<BoxNetwork>(`/v1/boxes/${encodeURIComponent(id)}/network`, {
      method: "PATCH",
      body: JSON.stringify(body),
    });
  }

  createThread(boxId: string, body: { agent?: string; cmd?: string; prompt?: string }) {
    return this.request<Thread>(`/v1/boxes/${encodeURIComponent(boxId)}/threads`, {
      method: "POST",
      body: JSON.stringify(body),
    });
  }
  renameThread(boxId: string, n: number, title: string, wake = false) {
    return this.request<{ box: string; n: number; title: string }>(
      `/v1/boxes/${encodeURIComponent(boxId)}/threads/${n}${wake ? "?wake=1" : ""}`,
      { method: "PATCH", body: JSON.stringify({ title }) },
    );
  }
  deleteThread(boxId: string, n: number, wake = false) {
    return this.request<{ deleted: boolean }>(
      `/v1/boxes/${encodeURIComponent(boxId)}/threads/${n}${wake ? "?wake=1" : ""}`,
      { method: "DELETE" },
    );
  }

  diffBox(id: string, wake = false) {
    return this.request<BoxDiff>(`/v1/boxes/${encodeURIComponent(id)}/diff${wake ? "?wake=1" : ""}`);
  }
  consoleBox(id: string) {
    return this.request<{ id: string; console: string }>(`/v1/boxes/${encodeURIComponent(id)}/console`);
  }
  statusBox(id: string) {
    return this.request<BoxStatus>(`/v1/boxes/${encodeURIComponent(id)}/status`);
  }
  portPreviewLink(id: string, port: number) {
    return this.request<{ url: string; preview_origin?: string; separate_origin: boolean }>(
      `/v1/boxes/${encodeURIComponent(id)}/ports/${port}/link`,
    );
  }

  listSnapshots(filter?: { box?: string; kind?: string }) {
    const q = new URLSearchParams();
    if (filter?.box) q.set("box", filter.box);
    if (filter?.kind) q.set("kind", filter.kind);
    const qs = q.toString();
    return this.request<Snapshot[]>(`/v1/snapshots${qs ? "?" + qs : ""}`);
  }
  forkSnapshot(sid: string, body: { name?: string; branch?: string }) {
    return this.request<Box>(`/v1/snapshots/${encodeURIComponent(sid)}/fork`, {
      method: "POST",
      body: JSON.stringify(body),
    });
  }
  restoreSnapshot(sid: string, body: { mode: "in_place" | "new_box"; name?: string }) {
    return this.request<Box>(`/v1/snapshots/${encodeURIComponent(sid)}/restore`, {
      method: "POST",
      body: JSON.stringify(body),
    });
  }

  listWorkers() {
    return this.request<Worker[]>("/v1/workers");
  }
  enrollWorker(body: { name?: string; address?: string; ssh?: string }) {
    return this.request<{ lead: string; token: string; name: string; join_cmd: string; cli_cmd: string }>(
      "/v1/workers/enroll",
      { method: "POST", body: JSON.stringify(body) },
    );
  }
  drainWorker(id: string, draining: boolean) {
    return this.request<{ id: string; draining: boolean }>(
      `/v1/workers/${encodeURIComponent(id)}/${draining ? "drain" : "undrain"}`,
      { method: "POST" },
    );
  }
  removeWorker(id: string, lost = false) {
    return this.request<{ deleted: boolean }>(
      `/v1/workers/${encodeURIComponent(id)}${lost ? "?lost=1" : ""}`,
      { method: "DELETE" },
    );
  }
  listProjects() {
    return this.request<Project[]>("/v1/projects");
  }
  listAgents() {
    return this.request<AgentInfo[]>("/v1/agents");
  }

  getConfig() {
    return this.request<Configs>("/v1/config");
  }
  validateConfig(name: string, content: string, on?: string) {
    return this.request<{ ok: boolean; errors: Array<{ line: number; key?: string; message: string }> }>(
      "/v1/config/validate",
      { method: "POST", body: JSON.stringify({ name, content, on }) },
    );
  }
  putConfig(name: string, content: string, baseVersion: number, on?: string) {
    return this.request<ConfigDoc>("/v1/config", {
      method: "PUT",
      body: JSON.stringify({ name, content, base_version: baseVersion, on }),
    });
  }

  authStatus() {
    return this.request<{ entries: AuthEntry[] }>("/v1/auth/status");
  }
  authUsage() {
    return this.request<{ usage: Array<{ adapter: string; requests: number; last?: string }> }>("/v1/auth/usage");
  }

  listTokens(box?: string) {
    const qs = box ? `?box=${encodeURIComponent(box)}` : "";
    return this.request<APIToken[]>(`/v1/tokens${qs}`);
  }
  createToken(body: { name: string; scopes: string[]; boxes?: string[]; ttl?: string }) {
    return this.request<{ token: APIToken; secret: string }>("/v1/tokens", {
      method: "POST",
      body: JSON.stringify(body),
    });
  }
  deleteToken(id: string) {
    return this.request<{ deleted: boolean }>(`/v1/tokens/${encodeURIComponent(id)}`, { method: "DELETE" });
  }

  // Cookie-authenticated WS URL (no ?token= in URL or browser history!).
  attachWSURL(boxId: string, opts: { thread?: number; shell?: boolean; rows: number; cols: number; wake?: boolean }): string {
    const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
    const q = new URLSearchParams({
      rows: String(opts.rows),
      cols: String(opts.cols),
    });
    if (opts.shell) {
      q.set("shell", "true");
    } else if (opts.thread && opts.thread > 0) {
      q.set("thread", String(opts.thread));
    }
    if (opts.wake) {
      q.set("wake", "1");
    }
    return `${proto}//${window.location.host}/v1/boxes/${encodeURIComponent(boxId)}/attach?${q.toString()}`;
  }

  // Stream POST /v1/boxes/{id}/run (SSE over fetch ReadableStream).
  async runPromptStream(
    boxId: string,
    body: { prompt: string; agent?: string; model?: string; autonomy?: string; dir?: string; session_id?: string },
    opts: { wake?: boolean; signal?: AbortSignal; onEvent: (ev: HeadlessEvent) => void },
  ): Promise<void> {
    const resp = await fetch(`/v1/boxes/${encodeURIComponent(boxId)}/run${opts.wake ? "?wake=1" : ""}`, {
      method: "POST",
      credentials: "same-origin",
      headers: {
        "Content-Type": "application/json",
        Accept: "text/event-stream",
      },
      body: JSON.stringify({ ...body, stream: true }),
      signal: opts.signal,
    });
    if (!resp.ok || !resp.body) {
      const txt = await resp.text();
      let msg = `${resp.status} ${resp.statusText}`;
      let code: string | undefined;
      try {
        const obj = JSON.parse(txt) as { error?: string; code?: string };
        if (obj.error) msg = obj.error;
        code = obj.code;
      } catch {
        if (txt) msg = txt;
      }
      throw new APIError(msg, resp.status, code);
    }
    const reader = resp.body.getReader();
    const decoder = new TextDecoder();
    let buf = "";
    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      buf += decoder.decode(value, { stream: true });
      let sep: number;
      while ((sep = buf.indexOf("\n\n")) !== -1) {
        const block = buf.slice(0, sep);
        buf = buf.slice(sep + 2);
        const dataLines: string[] = [];
        for (const rawLine of block.split("\n")) {
          const line = rawLine.replace(/\r$/, "");
          if (line.startsWith("data:")) {
            dataLines.push(line.slice(5).trimStart());
          }
        }
        if (dataLines.length > 0) {
          try {
            opts.onEvent(JSON.parse(dataLines.join("\n")) as HeadlessEvent);
          } catch {
            // Ignore malformed SSE event.
          }
        }
      }
    }
  }

  subscribeEvents(onEvent: (ev: SSEEvent) => void, onStatus: (connected: boolean) => void): () => void {
    const es = new EventSource("/v1/events", { withCredentials: true });
    es.onopen = () => onStatus(true);
    es.onerror = () => onStatus(false);
    es.onmessage = (msg) => {
      try {
        onEvent(JSON.parse(msg.data) as SSEEvent);
      } catch {
        // Ignore malformed SSE payload.
      }
    };
    return () => {
      es.close();
      onStatus(false);
    };
  }
}

export const api = new HutchAPI();

/** A page of the console, as its path (/…) names it. */
export type Route =
  | { page: "boxes" }
  | { page: "box"; id: string }
  | { page: "git"; id: string; wt?: string | undefined; file?: string | undefined }
  | { page: "files"; id: string }
  | { page: "snapshots" }
  | { page: "machines" }
  | { page: "environments" }
  | { page: "environment"; id: string; tab?: string | undefined }
  | { page: "keys" }
  | { page: "agents" }
  | { page: "user-layer" }
  | { page: "mcp-callback" }
  | { page: "events" }
  | { page: "webhooks" }
  | { page: "config" };

/** Each page's path; :id is the page's id. The query parameters a page takes. */
const routes: Record<Route["page"], { path: string; query?: readonly ("wt" | "file" | "tab")[] }> = {
  boxes: { path: "boxes" },
  box: { path: "boxes/:id" },
  git: { path: "boxes/:id/git", query: ["wt", "file"] },
  files: { path: "boxes/:id/files" },
  snapshots: { path: "snapshots" },
  machines: { path: "machines" },
  environments: { path: "environments" },
  environment: { path: "environments/:id", query: ["tab"] },
  keys: { path: "keys" },
  agents: { path: "agents" },
  "user-layer": { path: "user-layer" },
  "mcp-callback": { path: "mcp/callback" },
  events: { path: "events" },
  webhooks: { path: "webhooks" },
  config: { path: "config" },
};

/** Old addresses that still open a page: /boxes/<id>/diff was the git page's. */
const aliases: Record<string, Route["page"]> = { "boxes/:id/diff": "git" };

const table = [
  ...Object.entries(routes).map(([page, r]) => ({ page: page as Route["page"], segs: r.path.split("/"), query: r.query ?? [] })),
  ...Object.entries(aliases).map(([path, page]) => ({ page, segs: path.split("/"), query: routes[page].query ?? [] })),
];

/** routeToPath is a page's URL path (and query, if any). */
export function routeToPath(r: Route): string {
  const { path, query } = routes[r.page];
  const id = "id" in r ? encodeURIComponent(r.id) : "";
  const params = new URLSearchParams();
  for (const q of query ?? []) {
    const v = (r as Partial<Record<string, string>>)[q];
    if (v) params.set(q, v);
  }
  const qs = params.toString();
  return `/${path.replace(":id", id)}${qs ? `?${qs}` : ""}`;
}

/** parseRoute reads a path (with optional query). The longest path it starts with
 * wins, so /boxes/<id>/anything is the box; anything else is the box list. */
export function parseRoute(raw: string): Route {
  const [path = "", qs = ""] = raw.split("?");
  const parts = path.split("/").filter(Boolean);
  const params = new URLSearchParams(qs);
  for (let n = parts.length; n > 0; n--) {
    for (const t of table) {
      if (t.segs.length !== n || !t.segs.every((s, i) => s === ":id" || s === parts[i])) continue;
      const route: Record<string, string> = { page: t.page };
      const at = t.segs.indexOf(":id");
      if (at >= 0) route.id = decodeURIComponent(parts[at] ?? "");
      for (const q of t.query) {
        const v = params.get(q);
        if (v) route[q] = v;
      }
      return route as unknown as Route;
    }
  }
  return { page: "boxes" };
}

/**
 * parseLocation reads the current browser address. `hutch web` keeps one-time
 * login codes in the fragment (`#/login?code=…`) so the code is never sent to
 * servers or proxies; legacy `#/…` bookmarks also resolve here so App can
 * normalize them to clean paths.
 */
export function parseLocation(loc: { pathname: string; search: string; hash: string }): {
  route: Route;
  loginCode?: string | undefined;
  fromHash: boolean;
} {
  const hash = loc.hash.replace(/^#/, "");
  if (hash.startsWith("/")) {
    if (hash.startsWith("/login")) {
      const qs = hash.includes("?") ? hash.slice(hash.indexOf("?") + 1) : "";
      const code = new URLSearchParams(qs).get("code") ?? undefined;
      return { route: { page: "boxes" }, loginCode: code, fromHash: true };
    }
    return { route: parseRoute(hash), fromHash: true };
  }
  return { route: parseRoute(loc.pathname + loc.search), fromHash: false };
}

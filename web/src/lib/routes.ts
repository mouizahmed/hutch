/** A page of the console, as its address (#/…) names it. */
export type Route =
  | { page: "boxes" }
  | { page: "box"; id: string }
  | { page: "git"; id: string; wt?: string | undefined }
  | { page: "files"; id: string }
  | { page: "snapshots" }
  | { page: "machines" }
  | { page: "projects" }
  | { page: "project"; id: string }
  | { page: "keys" }
  | { page: "agents" }
  | { page: "user-layer" }
  | { page: "events" }
  | { page: "config" };

/** Each page's path; :id is the page's id. The query parameters a page takes. */
const routes: Record<Route["page"], { path: string; query?: readonly "wt"[] }> = {
  boxes: { path: "boxes" },
  box: { path: "boxes/:id" },
  git: { path: "boxes/:id/git", query: ["wt"] },
  files: { path: "boxes/:id/files" },
  snapshots: { path: "snapshots" },
  machines: { path: "machines" },
  projects: { path: "projects" },
  project: { path: "projects/:id" },
  keys: { path: "keys" },
  agents: { path: "agents" },
  "user-layer": { path: "user-layer" },
  events: { path: "events" },
  config: { path: "config" },
};

/** Old addresses that still open a page: #/boxes/<id>/diff was the git page's. */
const aliases: Record<string, Route["page"]> = { "boxes/:id/diff": "git" };

const table = [
  ...Object.entries(routes).map(([page, r]) => ({ page: page as Route["page"], segs: r.path.split("/"), query: r.query ?? [] })),
  ...Object.entries(aliases).map(([path, page]) => ({ page, segs: path.split("/"), query: routes[page].query ?? [] })),
];

/** routeToHash is a page's address. */
export function routeToHash(r: Route): string {
  const { path, query } = routes[r.page];
  const id = "id" in r ? encodeURIComponent(r.id) : "";
  const params = new URLSearchParams();
  for (const q of query ?? []) {
    const v = (r as Partial<Record<string, string>>)[q];
    if (v) params.set(q, v);
  }
  const qs = params.toString();
  return `#/${path.replace(":id", id)}${qs ? `?${qs}` : ""}`;
}

/** parseRoute reads an address (without the #). The longest path it starts with
 * wins, so #/boxes/<id>/anything is the box; anything else is the box list. */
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

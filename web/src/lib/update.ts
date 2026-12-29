/** The built scripts and styles an index.html loads; their names change with their content. */
export const assetsOf = (html: string) => [...html.matchAll(/(?:src|href)="(\/assets\/[^"]+)"/g)].map((m) => m[1] ?? "").sort().join(" ");

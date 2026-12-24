import { useEffect, useState, type ReactNode } from "react";
import { Button, Disclosure, DisclosureGroup, DisclosurePanel, Heading, type Key } from "react-aria-components";
import { api, errText, type CreateEnvironment, type Environment } from "../lib/api";
import { cleanPath, freeSlug, isGitHubRepo, normalizeRepo, repoName, reposProblem, slugify } from "../lib/environments";
import { useProfiles } from "../lib/hooks";
import { IsolatedSecretWarning } from "./EnvironmentSecrets";
import { ModalFrame } from "./Modals";
import { PixelChevronRight as ChevronRight, PixelClose as X, PixelPlus as Plus } from "./PixelIcons";
import { PixelSelect } from "./PixelSelect";
import { asFile, SETUP_SCRIPT } from "./RecipeCard";
import { RefPicker } from "./RefPicker";
import { FolderInput, RepoInput, useGitHubRepos } from "./RepoPicker";

export interface NewEnvironment extends CreateEnvironment {
  /** A file sealed into the environment before anything is built. */
  secret?: { path: string; text: string } | undefined;
}

const SOURCES = [
  ["github", "GitHub"],
  ["url", "Git URL"],
  ["none", "No repository"],
] as const;

const MODES = [
  { value: "build_snapshot", label: "Build & snapshot now", desc: "Makes v1, so new boxes work right away." },
  { value: "template_box", label: "Boot template box", desc: "Set it up in a box first, by hand or with an agent." },
  { value: "register", label: "Only add it", desc: "Nothing is built yet." },
] as const;

interface Row {
  key: number;
  repo: string;
  /** The GitHub account it was picked from; "" for a typed URL. */
  account: string;
  /** null is the usual place: /workspace for the first, its own name for others. */
  path: string | null;
}

const fieldLabel = "mb-1 block text-ui-meta text-ink-3";

function Section({ id, title, children }: { id: string; title: string; children: ReactNode }) {
  return (
    <Disclosure id={id}>
      <Heading>
        <Button
          slot="trigger"
          className="group inset-focus flex h-11 w-full cursor-pointer items-center gap-2 px-3 text-left text-ui-meta text-ink-2 outline-none hover:bg-surface-2 hover:text-ink"
        >
          <ChevronRight className="h-4 w-4 shrink-0 transition-transform group-aria-expanded:rotate-90" />
          <span className="truncate">{title}</span>
        </Button>
      </Heading>
      <DisclosurePanel>
        <div className="space-y-2 p-3 pt-1">{children}</div>
      </DisclosurePanel>
    </Disclosure>
  );
}

/** The recipe files a GitHub repository has, null until it's known. */
function useRepoRecipe(repo: string, ref: string, account: string) {
  const key = [repo, ref, account].join(" ");
  const wanted = isGitHubRepo(repo);
  const [found, setFound] = useState<{ key: string; files: string[] } | null>(null);
  useEffect(() => {
    if (!wanted) return;
    let stale = false;
    // Once typing stops.
    const timer = setTimeout(() => {
      void api.checkRecipe(repo, ref, account).then(
        (r) => !stale && setFound({ key, files: r.files }),
        () => !stale && setFound({ key, files: [] }),
      );
    }, 300);
    return () => {
      stale = true;
      clearTimeout(timer);
    };
  }, [wanted, repo, ref, account, key]);
  if (!wanted) return [];
  return found?.key === key ? found.files : null;
}

export function AddEnvironmentModal({
  environments,
  onClose,
  onStartCreate,
}: {
  environments: Environment[];
  onClose: () => void;
  onStartCreate: (req: NewEnvironment) => Promise<void>;
}) {
  const github = useGitHubRepos();
  const profiles = useProfiles();
  const [picked, setSource] = useState<(typeof SOURCES)[number][0] | null>(null);
  const source = picked ?? (!github.loading && !github.connected ? "url" : "github");
  const [rows, setRows] = useState<Row[]>([{ key: 0, repo: "", account: "", path: null }]);
  const [refName, setRefName] = useState("");
  const [name, setName] = useState("");
  const [mode, setMode] = useState<(typeof MODES)[number]["value"]>("build_snapshot");
  const [script, setScript] = useState("");
  const [secretPath, setSecretPath] = useState(".env");
  const [secretText, setSecretText] = useState("");
  const [size, setSize] = useState({ vcpus: "", memGB: "", diskGB: "" });
  const [image, setImage] = useState("");
  const [isolated, setIsolated] = useState(false);
  const [profile, setProfile] = useState("");
  const [open, setOpen] = useState<Set<Key>>(new Set(["setup"]));
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  const first = source === "none" ? "" : normalizeRepo(rows[0]?.repo ?? "");
  const account = rows[0]?.account ?? "";
  const several = rows.length > 1;
  const pathOf = (row: Row, i: number) => (several && row.path !== null ? row.path : i === 0 ? "" : repoName(row.repo));
  const repos =
    source === "none"
      ? []
      : rows
          .map((row, i) => ({ repo: row.repo.trim(), path: cleanPath(pathOf(row, i)), ref: (i === 0 && refName.trim()) || undefined }))
          .filter((r) => r.repo);
  const problem = reposProblem(repos);
  const root = repos.find((r) => r.path === ".");
  const recipe = useRepoRecipe(normalizeRepo(root?.repo ?? ""), root?.ref ?? "", account);
  const slug = freeSlug(
    slugify(name || repoName(first)),
    environments.map((e) => e.slug),
  );
  const ready = !!slug && !problem && recipe !== null && (source === "none" || !!first);

  const setRow = (key: number, change: Partial<Row>) => {
    setRows((all) => all.map((r) => (r.key === key ? { ...r, ...change } : r)));
    if (key === rows[0]?.key && change.repo !== undefined) setRefName("");
  };
  const submit = async () => {
    setBusy(true);
    setErr(null);
    const num = (s: string) => (parseInt(s, 10) > 0 ? parseInt(s, 10) : undefined);
    const mem = num(size.memGB);
    try {
      await onStartCreate({
        name: name.trim() || undefined,
        slug,
        repos,
        // The repository's recipe is used when it has one, else what's typed here.
        recipe: !recipe?.length && script.trim() ? { [SETUP_SCRIPT]: asFile(script) } : undefined,
        mode,
        vcpus: num(size.vcpus),
        mem_mib: mem && mem * 1024,
        disk_gb: num(size.diskGB),
        image: image.trim() || undefined,
        isolated: isolated || undefined,
        profile: isolated ? undefined : profile || undefined,
        github: isolated ? undefined : account || undefined,
        secret: secretText && secretPath.trim() ? { path: secretPath.trim(), text: secretText } : undefined,
      });
    } catch (e) {
      setErr(errText(e));
      setBusy(false);
    }
  };

  return (
    <ModalFrame title="Add environment" onClose={() => !busy && onClose()}>
      <div className="space-y-2.5">
        <div className="grid grid-cols-3 divide-x divide-line overflow-hidden rounded-[2px] border border-line-2">
          {SOURCES.map(([id, text]) => (
            <button
              key={id}
              type="button"
              aria-pressed={source === id}
              onClick={() => {
                if (id === source) return;
                setSource(id);
                setRows([{ key: 0, repo: "", account: "", path: null }]);
                setRefName("");
              }}
              className={`h-11 px-1 text-ui-body ${source === id ? "bg-accent-bg font-medium text-ink" : "text-ink-2 hover:text-ink"}`}
            >
              {text}
            </button>
          ))}
        </div>

        {source === "github" && !github.loading && !github.connected ? (
          <p className="text-ui-body text-ink-2">
            No GitHub account is signed in. Add one on the Agents page, or run <span className="font-mono text-ink">hutch login gh</span>.
          </p>
        ) : (
          source !== "none" && (
            <div className="space-y-2">
              {rows.map((row, i) => (
                <div key={`${source} ${row.key}`} className="flex gap-2">
                  <div className="min-w-0 flex-1">
                    <div className="flex">
                      <RepoInput
                        label={i === 0 ? "Repository" : "Another repository"}
                        github={github}
                        custom={source === "url"}
                        exclude={rows.filter((r) => r !== row)}
                        value={row.repo}
                        account={row.account}
                        onChange={(repo, from) => setRow(row.key, { repo, account: from })}
                      />
                    </div>
                    {several && row.repo.trim() && (
                      <FolderInput value={pathOf(row, i)} onChange={(path) => setRow(row.key, { path })} className="-mt-px h-8 text-ui-meta" />
                    )}
                  </div>
                  {several && (
                    <button
                      type="button"
                      aria-label="Remove repository"
                      onClick={() => setRows((all) => all.filter((r) => r !== row))}
                      className="inline-flex h-11 w-6 shrink-0 items-center justify-center text-ink-2 hover:text-err"
                    >
                      <X className="h-5 w-5" />
                    </button>
                  )}
                </div>
              ))}
              {first && (
                <button
                  type="button"
                  onClick={() => {
                    setRows((all) => [...all, { key: (all.at(-1)?.key ?? 0) + 1, repo: "", account: "", path: null }]);
                    setOpen(new Set()); // room for the new one without scrolling
                  }}
                  className="inline-flex h-7 items-center gap-1.5 text-ui-meta text-ink-2 hover:text-ink"
                >
                  <Plus className="h-4 w-4" />
                  Add another repository
                </button>
              )}
              {(problem || (source === "github" && github.error)) && <p className="text-ui-meta text-err">{problem || github.error}</p>}
            </div>
          )
        )}

        <label className="block">
          <span className={fieldLabel}>Name</span>
          <input type="text" value={name} onChange={(e) => setName(e.target.value)} placeholder={name ? "" : slug} className="ui-input w-full" />
        </label>

        {/* One section open at a time, so the dialog stays short. */}
        <DisclosureGroup expandedKeys={open} onExpandedChange={setOpen} className="divide-y divide-line rounded-[2px] border border-line-2">
          <Section id="setup" title="Setup commands">
            {recipe?.length ? (
              <p className="text-ui-meta text-ink-3">From the repository&apos;s .hutch/: {recipe.join(", ")}</p>
            ) : (
              <textarea
                rows={3}
                spellCheck={false}
                aria-label="Setup commands"
                value={script}
                onChange={(e) => setScript(e.target.value)}
                placeholder="npm install --prefer-offline"
                className="ui-textarea block w-full resize-none"
              />
            )}
          </Section>
          <Section id="secrets" title={`Secrets${secretText ? `: ${secretPath}` : ""}`}>
            <input type="text" aria-label="Path in /workspace" value={secretPath} onChange={(e) => setSecretPath(e.target.value)} className="ui-input w-full" />
            <textarea
              rows={3}
              spellCheck={false}
              aria-label="Secret file content"
              value={secretText}
              onChange={(e) => setSecretText(e.target.value)}
              placeholder={"DATABASE_URL=...\nSTRIPE_SECRET=..."}
              className="ui-textarea block w-full resize-none"
            />
            {isolated && <IsolatedSecretWarning />}
          </Section>
          <Section id="build" title={first ? "Branch, size and image" : "Size and image"}>
            {first && (
              <div>
                <span className={fieldLabel}>Branch{several && ` of ${repoName(first)}`}</span>
                <RefPicker key={`${first} ${account}`} ariaLabel="Branch" repo={first} account={account} value={refName} onChange={setRefName} />
              </div>
            )}
            <div className="grid grid-cols-3 gap-2">
              {(
                [
                  ["vcpus", "vCPUs", 1],
                  ["memGB", "Memory (GB)", 1],
                  ["diskGB", "Disk (GB)", 10],
                ] as const
              ).map(([field, title, min]) => (
                <label key={field} className="block">
                  <span className={fieldLabel}>{title}</span>
                  <input
                    type="number"
                    min={min}
                    value={size[field]}
                    onChange={(e) => setSize((s) => ({ ...s, [field]: e.target.value }))}
                    placeholder="default"
                    className="ui-input w-full"
                  />
                </label>
              ))}
            </div>
            <label className="block">
              <span className={fieldLabel}>Image</span>
              <input type="text" value={image} onChange={(e) => setImage(e.target.value)} placeholder="default" className="ui-input w-full" />
            </label>
          </Section>
          <Section id="access" title={isolated ? "Access: isolated" : profile ? `Access: ${profile}` : "Access"}>
            {!isolated && profiles.length > 1 && (
              <div>
                <span className={fieldLabel}>Credential profile</span>
                <PixelSelect
                  ariaLabel="Credential profile"
                  value={profile}
                  onChange={setProfile}
                  options={[{ value: "", label: "Inherited" }, ...profiles.map((p) => ({ value: p.name, label: p.name }))]}
                />
              </div>
            )}
            <label className="flex items-start gap-2.5 text-ui-body text-ink">
              <input type="checkbox" className="mt-1" checked={isolated} onChange={(e) => setIsolated(e.target.checked)} />
              <span>
                Isolated
                <span className="block text-ui-meta text-ink-3">For untrusted code: no logins, GitHub access or synced config, and no network by default.</span>
              </span>
            </label>
          </Section>
        </DisclosureGroup>

        <div>
          <span className={fieldLabel}>After adding it</span>
          <PixelSelect ariaLabel="After adding it" mono={false} value={mode} onChange={setMode} options={[...MODES]} />
        </div>
        {err && <p role="alert" className="text-ui-meta text-err">{err}</p>}
        <div className="flex justify-end gap-2 pt-1">
          <button type="button" disabled={busy} onClick={onClose} className="ui-button-secondary px-4 disabled:opacity-40">
            Cancel
          </button>
          <button type="button" disabled={busy || !ready} onClick={() => void submit()} className="ui-button-primary border border-cta px-4 disabled:opacity-45">
            {busy ? "Adding..." : "Add environment"}
          </button>
        </div>
      </div>
    </ModalFrame>
  );
}

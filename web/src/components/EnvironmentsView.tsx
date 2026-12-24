import { useCallback, useEffect, useState } from "react";
import { api, errText, rootRepo, type Box, type Environment, type EnvironmentDetail, type OperationInfo, type OpStreamEvent } from "../lib/api";
import { buildRefs, environmentURL, olderConfig, repoSummary, shortRepo } from "../lib/environments";
import { templateOperation } from "../lib/fleet";
import { useGitHubLogins, useProfiles } from "../lib/hooks";
import { ActionButton } from "./Buttons";
import { DataTable } from "./DataTable";
import { DriftBanners } from "./EnvironmentDrift";
import { ReposCard } from "./EnvironmentRepos";
import { SecretsCard } from "./EnvironmentSecrets";
import { SettingsCard } from "./EnvironmentSettings";
import { SkeletonLine, Spinner } from "./Loading";
import { ModalFrame } from "./Modals";
import {
  PixelArrowLeft as ArrowLeft,
  PixelCamera as Camera,
  PixelPlay as Play,
  PixelPlus as Plus,
  PixelShield as Shield,
  PixelTerminal as Terminal,
  PixelTrash as Trash2,
} from "./PixelIcons";
import { PixelSelect, type PixelSelectOption } from "./PixelSelect";
import { RecipeCard } from "./RecipeCard";
import { RefPicker } from "./RefPicker";
import { TemplateVersionsCard } from "./TemplateVersions";

function IsolatedTag() {
  return <span className="rounded-[2px] border border-warn px-1.5 py-0.5 font-mono text-ui-caption font-normal text-warn">isolated</span>;
}

/** One of the list's filters, hidden while there's nothing to tell apart. "" is everything. */
function useFilter(all: string, options: PixelSelectOption[]) {
  const [picked, setPicked] = useState("");
  const show = options.length > 1;
  // A choice that's gone, like a deleted profile, shows everything.
  const value = show && options.some((o) => o.value === picked) ? picked : "";
  const select = show && (
    <div className="w-[200px]">
      <PixelSelect ariaLabel={`Filter: ${all}`} value={value} onChange={setPicked} options={[{ value: "", label: all }, ...options]} />
    </div>
  );
  return [value, select] as const;
}

/** The filter value for environments without an account or repository. */
const NONE = "-";

const sorted = (values: string[]) => [...new Set(values)].sort((a, b) => a.localeCompare(b));

export function EnvironmentsPage({
  loaded,
  environments,
  operations,
  onAddEnvironment,
  onOpenEnvironment,
  onNewBoxForEnvironment,
}: {
  /** The first fleet load has come back; until then the list is a skeleton. */
  loaded: boolean;
  environments: Environment[];
  /** The ones running. */
  operations: OperationInfo[];
  onAddEnvironment: () => void;
  onOpenEnvironment: (environmentId: string) => void;
  onNewBoxForEnvironment: (environmentId: string) => void;
}) {
  const profiles = useProfiles();
  const logins = useGitHubLogins();
  const showProfiles = profiles.length > 1;
  const accounts = sorted([...logins, ...environments.flatMap((e) => (e.github ? [e.github] : []))]);
  const [repo, repoSelect] = useFilter("All repositories", [
    ...sorted(environments.flatMap((e) => e.repos.map((r) => r.repo))).map((r) => ({ value: r, label: shortRepo(r) })),
    ...(environments.some((e) => e.repos.length === 0) ? [{ value: NONE, label: "No repository" }] : []),
  ]);
  const [github, githubSelect] = useFilter("All GitHub accounts", [
    ...accounts.map((a) => ({ value: a, label: a })),
    ...(environments.some((e) => !e.github) ? [{ value: NONE, label: "No account" }] : []),
  ]);
  const [profile, profileSelect] = useFilter(
    "All profiles",
    profiles.map((p) => ({ value: p.name, label: p.default ? `${p.name} ★` : p.name })),
  );
  const shown = environments.filter(
    (e) =>
      (!repo || (repo === NONE ? e.repos.length === 0 : e.repos.some((r) => r.repo === repo))) &&
      (!github || (e.github || NONE) === github) &&
      (!profile || e.box_profile === profile),
  );
  return (
    <div className="w-full">
      <div className="mb-6 flex flex-wrap items-center justify-between gap-4">
        <h1 className="text-ui-title font-medium tracking-[-0.01em]">Environments</h1>
        <div className="flex flex-wrap items-center gap-2">
          {repoSelect}
          {githubSelect}
          {profileSelect}
          <button type="button" onClick={onAddEnvironment} className="inline-flex ui-button-primary items-center gap-2 border border-cta px-4">
            <Plus className="h-4 w-4" />
            Add environment
          </button>
        </div>
      </div>

      <DataTable
        columns={[
          { header: "Environment" },
          { header: "GitHub" },
          ...(showProfiles ? [{ header: "Profile" }] : []),
          { header: "Template" },
          { header: "Boxes" },
          { header: "Actions", srOnly: true },
        ]}
        loading={!loaded}
        empty={
          environments.length === 0 ? (
            <>
              No environments yet.{" "}
              <button type="button" onClick={onAddEnvironment} className="text-ink underline underline-offset-4">
                Add one
              </button>{" "}
              or run <span className="font-mono">hutch init</span> inside a repository.
            </>
          ) : shown.length === 0 ? (
            "No environments match these filters."
          ) : null
        }
      >
        {shown.map((e) => (
          <tr key={e.id} onClick={() => onOpenEnvironment(e.id)} className="cursor-pointer font-mono whitespace-nowrap text-ink-2 hover:bg-surface-2">
            <td>
              <div className="flex items-center gap-2 font-medium text-ink">
                {e.name || e.slug}
                {e.isolated && <IsolatedTag />}
              </div>
              <div title={repoSummary(e.repos)} className="mt-0.5 max-w-[420px] truncate text-ui-meta text-ink-3">{repoSummary(e.repos)}</div>
            </td>
            <td>{e.github || "—"}</td>
            {showProfiles && <td>{e.box_profile}</td>}
            <td>
              {templateOperation(operations, e.slug) ? (
                <span className="inline-flex items-center gap-2 text-ink">
                  <Spinner className="text-accent" />
                  {templateOperation(operations, e.slug)?.title}
                </span>
              ) : e.latest_version ? (
                <>
                  <span className="text-ink">v{e.latest_version}</span>
                  {e.template_stale && <span className="ml-2 text-ui-meta text-warn">out of date</span>}
                </>
              ) : (
                <span className="text-ink-3">none</span>
              )}
            </td>
            <td>
              {e.active_boxes ?? 0}
              {!!e.outdated_boxes && <span className="ml-2 text-ui-meta text-warn">{e.outdated_boxes} outdated</span>}
            </td>
            <td className="py-2! text-right">
              {!!e.latest_version && (
                <button
                  type="button"
                  onClick={(ev) => {
                    ev.stopPropagation();
                    onNewBoxForEnvironment(e.id);
                  }}
                  className="inline-flex ui-button-secondary items-center gap-1 px-4"
                >
                  <Plus className="h-4 w-4" />
                  Box
                </button>
              )}
            </td>
          </tr>
        ))}
      </DataTable>
    </div>
  );
}

/** What a build is made from: each repository's saved branch, the template box as
 * it is, or a ref chosen for this build. */
type BuildFrom = "saved" | "head" | "refs";

export function EnvironmentDetailPage({
  environmentId,
  onBack,
  onOpenBox,
  onOpenBoxConsole,
  onNewBoxForEnvironment,
  operations,
  onRunOperation,
  onFollowOperation,
  onDeleted,
  onEnvironmentChanged,
  onNotify,
  refreshSeq,
}: {
  environmentId: string;
  onBack: () => void;
  onOpenBox: (boxId: string) => void;
  onOpenBoxConsole: (box: Box) => void;
  onNewBoxForEnvironment: (environmentId: string) => void;
  onRunOperation: (
    title: string,
    subtitle: string,
    endpoint: string,
    body: Record<string, unknown>,
    opts?: { onDone?: ((ev: OpStreamEvent) => void) | undefined },
  ) => void;
  /** The ones running. */
  operations: OperationInfo[];
  /** Opens the log of one. */
  onFollowOperation: (title: string, subtitle: string, op: OperationInfo) => void;
  onDeleted: () => void;
  /** The environment's settings changed: reload the environments list. */
  onEnvironmentChanged: () => void;
  onNotify: (msg: string) => void;
  refreshSeq: number;
}) {
  const [detail, setDetail] = useState<EnvironmentDetail | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [from, setFrom] = useState<BuildFrom>("saved");
  // The refs chosen for this build, by mount path.
  const [refs, setRefs] = useState<Record<string, string>>({});
  const [removing, setRemoving] = useState(false);
  const [checking, setChecking] = useState(false);

  const load = useCallback(async () => {
    try {
      setDetail(await api.getEnvironmentDetail(environmentId));
      setError(null);
    } catch (e) {
      setError(errText(e));
    }
  }, [environmentId]);
  useEffect(() => {
    void load();
  }, [load, refreshSeq]);

  const back = (
    <button type="button" onClick={onBack} className="mb-3 inline-flex items-center gap-1.5 text-ui-body text-ink-2 hover:text-ink">
      <ArrowLeft className="h-4 w-4" />
      Environments
    </button>
  );
  if (error) {
    return (
      <div className="w-full">
        {back}
        <div className="rounded-[2px] border border-err-line bg-err-bg p-6 text-ui-body text-err">{error}</div>
      </div>
    );
  }
  if (!detail) {
    return (
      <div role="status" aria-label="Loading environment" className="w-full space-y-6">
        <div>
          {back}
          <SkeletonLine width="260px" className="h-[18px]" />
        </div>
        {["70%", "62%", "48%"].map((width) => (
          <div key={width} className="space-y-3 rounded-[2px] bg-surface p-5">
            <SkeletonLine width="140px" className="h-[13px]" />
            <SkeletonLine width={width} className="h-[11px] opacity-70" />
          </div>
        ))}
      </div>
    );
  }

  const { environment, templates, template_box: box, active_boxes: boxes } = detail;
  const { repos, peaks } = environment;
  const root = rootRepo(environment);
  const running = templateOperation(operations, environment.slug);
  const changed = async () => {
    onEnvironmentChanged();
    await load();
  };
  const run = (title: string, action: string, body: Record<string, unknown>, onDone?: (ev: OpStreamEvent) => void) =>
    onRunOperation(title, environment.slug, environmentURL(environmentId, `/${action}`), body, {
      onDone: (ev) => {
        void load();
        onDone?.(ev);
      },
    });
  const source = from === "head" ? { ref: "head" } : from === "refs" ? { refs: buildRefs(refs) } : {};
  const snapshot = (body: Record<string, unknown>) => run("Snapshot template", "template-snapshot", body);
  const openTemplateBox = () => {
    if (box?.state === "running") onOpenBoxConsole(box);
    else run("Template shell", "template-box", {}, (ev) => ev.box && onOpenBoxConsole(ev.box));
  };

  return (
    <div className="w-full space-y-6">
      <div>
        {back}
        <div className="flex flex-wrap items-center justify-between gap-4">
          <div className="flex flex-wrap items-center gap-2.5">
            <h1 className="font-mono text-ui-title leading-none font-medium tracking-[-0.01em] break-all text-ink">
              {environment.name || environment.slug}
            </h1>
            {environment.isolated && <IsolatedTag />}
          </div>
          <div className="flex flex-wrap items-center gap-1">
            <button
              type="button"
              disabled={templates.length === 0}
              onClick={() => onNewBoxForEnvironment(environmentId)}
              title={templates.length === 0 ? "Snapshot a template version first" : undefined}
              className="mr-1 inline-flex ui-button-primary items-center gap-1.5 border border-cta px-4 leading-none disabled:opacity-40"
            >
              <Plus className="h-4 w-4 shrink-0" />
              New box
            </button>
            {(!running || box?.state === "running") && (
              <ActionButton icon={<Terminal />} onClick={openTemplateBox}>
                Template shell
              </ActionButton>
            )}
            {running ? (
              <button
                type="button"
                onClick={() => onFollowOperation(running.title, environment.slug, running.op)}
                className="mx-1 inline-flex ui-button-secondary items-center gap-2 px-4"
              >
                <Spinner className="text-accent" />
                {running.title} · View log
              </button>
            ) : (
              <>
                <ActionButton icon={<Play />} onClick={() => run("Build template", "template-build", source)}>
                  Build
                </ActionButton>
                <ActionButton icon={<Camera />} onClick={() => snapshot(source)}>
                  Snapshot
                </ActionButton>
                <ActionButton icon={<Shield />} onClick={() => setChecking(true)}>
                  Doctor
                </ActionButton>
              </>
            )}
            <ActionButton icon={<Trash2 />} danger onClick={() => setRemoving(true)}>
              Remove
            </ActionButton>
          </div>
        </div>
      </div>

      <DriftBanners detail={detail} onRebuild={() => snapshot({})} onChanged={changed} />

      <div className="flex flex-col divide-y-2 divide-bg rounded-[2px] bg-surface lg:flex-row lg:divide-x-2 lg:divide-y-0 [&>div]:flex-1 [&>div]:px-5 [&>div]:py-3.5">
        {repos.length > 0 && (
          <div className="lg:basis-1/6">
            <div className="text-ui-meta text-ink-3">Build from</div>
            <div className="mt-2 flex divide-x divide-line rounded-[2px] border border-line bg-bg">
              {(
                [
                  ["saved", "Default"],
                  ...(root ? [["head", "Template box"] as const] : []),
                  ["refs", "Other ref"],
                ] as const
              ).map(([id, label]) => (
                <button
                  key={id}
                  type="button"
                  aria-pressed={from === id}
                  onClick={() => setFrom(id)}
                  className={`h-9.5 flex-auto px-2 font-mono text-ui-body whitespace-nowrap transition-colors ${
                    from === id ? "bg-accent-bg font-medium text-ink" : "text-ink-2 hover:bg-surface-2 hover:text-ink"
                  }`}
                >
                  {label}
                </button>
              ))}
            </div>
            {/* Always there, so the lists are loaded by the time they're shown. */}
            <div className={from === "refs" ? "mt-2 space-y-2" : "hidden"}>
              {repos.map((r) => (
                <div key={r.path}>
                  {repos.length > 1 && <div className="mb-1 truncate font-mono text-ui-meta text-ink-3">{shortRepo(r.repo)}</div>}
                  <RefPicker
                    ariaLabel={`Ref of ${shortRepo(r.repo)}`}
                    repo={r.repo}
                    account={environment.github}
                    value={refs[r.path] ?? r.ref ?? ""}
                    onChange={(ref) => setRefs((o) => ({ ...o, [r.path]: ref }))}
                  />
                </div>
              ))}
            </div>
          </div>
        )}
        <div>
          <div className="text-ui-meta text-ink-3">Template box</div>
          <div className="mt-2 font-mono text-ui-body text-ink">{box ? box.state : "none"}</div>
          {box && (
            <div className="mt-0.5 font-mono text-ui-meta text-ink-3">
              {box.vcpus} vCPU, {(box.mem_mib / 1024).toFixed(0)} GB
            </div>
          )}
        </div>
        <div>
          <div className="text-ui-meta text-ink-3">Last build&apos;s peak use</div>
          {peaks?.mem_mib ? (
            <>
              <div className="mt-2 font-mono text-ui-body text-ink">
                {(peaks.cpus ?? 0).toFixed(1)} vCPU, {(peaks.mem_mib / 1024).toFixed(1)} GB
              </div>
              <div className="mt-0.5 font-mono text-ui-meta text-ink-3">
                of {peaks.of_vcpus ?? "—"} vCPU, {((peaks.of_mib ?? 0) / 1024).toFixed(0)} GB
              </div>
            </>
          ) : (
            <div className="mt-2 font-mono text-ui-body text-ink">none</div>
          )}
        </div>
      </div>

      <ReposCard environment={environment} onChanged={changed} onNotify={onNotify} />
      <RecipeCard
        key={environmentId}
        environment={environment}
        hasTemplateBox={!!box}
        needsBuild={templates.length === 0 || !!detail.template_stale}
        refreshSeq={refreshSeq}
        onBuild={() => snapshot({})}
        onChanged={changed}
      />
      <SecretsCard environmentId={environmentId} isolated={!!environment.isolated} files={detail.secrets_files} onChanged={changed} onNotify={onNotify} />
      <SettingsCard environment={environment} refreshSeq={refreshSeq} onChanged={changed} onNotify={onNotify} />
      <TemplateVersionsCard environmentId={environmentId} templates={templates} onChanged={changed} onNotify={onNotify} />

      <div className="rounded-[2px] bg-surface">
        <div className="ui-card-header">
          <h2 className="text-ui-section font-medium text-ink">Boxes</h2>
        </div>
        {boxes.length === 0 ? (
          <div className="px-5 py-4 text-ui-body text-ink-3">No boxes yet.</div>
        ) : (
          <div className="divide-y-2 divide-bg">
            {boxes.map((b) => (
              <button
                key={b.id}
                type="button"
                onClick={() => onOpenBox(b.id)}
                className="flex w-full items-center gap-2.5 px-5 py-3.5 text-left font-mono text-ui-meta text-ink-3 hover:bg-surface-2"
              >
                <span className={`h-2 w-2 shrink-0 rounded-full ${b.state === "running" ? "bg-ok-dot" : "bg-ink-3"}`} />
                <span className="text-ui-body font-medium text-ink">{b.id}</span>
                <span className="min-w-0 truncate">{b.branch}</span>
                {olderConfig(b, environment) && <span className="text-warn">older config</span>}
                <span className="ml-auto whitespace-nowrap text-ink-2">
                  {b.state}, {b.vcpus} vCPU, {(b.mem_mib / 1024).toFixed(0)} GB
                </span>
              </button>
            ))}
          </div>
        )}
      </div>

      {checking && (
        <DoctorModal
          onClose={() => setChecking(false)}
          onRun={(twice) => {
            setChecking(false);
            run("Template doctor", "doctor", { ...source, twice });
          }}
        />
      )}
      {removing && (
        <RemoveEnvironmentModal
          environment={environment}
          boxes={boxes.length}
          onClose={() => setRemoving(false)}
          onRemoved={() => {
            onNotify(`Removed ${environment.slug}`);
            onDeleted();
          }}
        />
      )}
    </div>
  );
}

function DoctorModal({ onClose, onRun }: { onClose: () => void; onRun: (twice: boolean) => void }) {
  const [twice, setTwice] = useState(false);
  return (
    <ModalFrame title="Template doctor" onClose={onClose}>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          onRun(twice);
        }}
        className="space-y-4"
      >
        <p className="text-ui-body text-ink-2">
          Builds the recipe from scratch in a temporary box, runs its verify.sh and checks its MCP servers. Your template isn&apos;t touched. It takes as long as a
          first build.
        </p>
        <label className="flex items-start gap-2.5 text-ui-body text-ink">
          <input type="checkbox" className="mt-1" checked={twice} onChange={(e) => setTwice(e.target.checked)} />
          <span>
            Build twice and compare
            <span className="block text-ui-meta text-ink-3">Finds versions that aren&apos;t pinned. Takes twice as long.</span>
          </span>
        </label>
        <div className="flex justify-end gap-2">
          <button type="button" onClick={onClose} className="ui-button-secondary px-4">
            Cancel
          </button>
          <button type="submit" className="ui-button-primary border border-cta px-4">
            Run doctor
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}

function RemoveEnvironmentModal({
  environment,
  boxes,
  onClose,
  onRemoved,
}: {
  environment: Environment;
  boxes: number;
  onClose: () => void;
  onRemoved: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const remove = async () => {
    setBusy(true);
    try {
      await api.deleteEnvironment(environment.id);
      onRemoved();
    } catch (e) {
      setError(errText(e));
      setBusy(false);
    }
  };
  return (
    <ModalFrame title={`Remove ${environment.slug}?`} onClose={() => !busy && onClose()}>
      <p className="text-ui-body text-ink-2">
        {boxes > 0
          ? `Remove its ${boxes} box${boxes === 1 ? "" : "es"} first.`
          : "Its template box, template versions and secrets are deleted. Its repositories aren't touched."}
      </p>
      {error && <p role="alert" className="mt-3 text-ui-meta text-err">{error}</p>}
      <div className="mt-5 flex justify-end gap-2">
        <button type="button" disabled={busy} onClick={onClose} className="ui-button-secondary px-4">
          Cancel
        </button>
        <button
          type="button"
          disabled={busy || boxes > 0}
          onClick={() => void remove()}
          className="ui-button border border-err-line bg-err-bg px-4 text-err hover:opacity-90 disabled:opacity-40"
        >
          {busy ? "Removing..." : "Remove"}
        </button>
      </div>
    </ModalFrame>
  );
}

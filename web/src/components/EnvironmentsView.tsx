import { useCallback, useEffect, useRef, useState } from "react";
import { Button, Cell } from "react-aria-components";
import { api, errText, type Box, type Environment, type EnvironmentDetail, type OperationInfo, type OpStreamEvent } from "../lib/api";
import { buildRefs, environmentURL, olderConfig, repoSummary, shortRepo } from "../lib/environments";
import { templateOperation } from "../lib/fleet";
import { useGitHubLogins, useProfiles } from "../lib/hooks";
import { NONE } from "../lib/snapshots";
import { unsavedWork } from "../lib/states";
import { ActionButton, IconButton, RemoveButton } from "./Buttons";
import { DataRow, DataTable } from "./DataTable";
import { DriftBanners } from "./EnvironmentDrift";
import { useFilter } from "./Filter";
import { HistoryCard } from "./EnvironmentHistory";
import { ReposCard } from "./EnvironmentRepos";
import { SecretsCard } from "./EnvironmentSecrets";
import { SettingsCard } from "./EnvironmentSettings";
import { SkeletonField, SkeletonLine, SkeletonList, SkeletonText, Spinner } from "./Loading";
import { useDialog } from "../lib/dialogs";
import { DeleteBoxModal, DeleteModal, ModalFrame } from "./Modals";
import { PageTabs, TabSection } from "./PageTabs";
import {
  PixelArrowLeft as ArrowLeft,
  PixelCamera as Camera,
  PixelMoon as Moon,
  PixelPlay as Play,
  PixelPlus as Plus,
  PixelShield as Shield,
  PixelTerminal as Terminal,
  PixelTools as Tools,
  PixelTrash as Trash,
} from "./PixelIcons";
import { PixelSelect } from "./PixelSelect";
import { RecipeCard } from "./RecipeCard";
import { RefPicker } from "./RefPicker";
import { FoldingCard, SettingRowsSkeleton, SkeletonCard } from "./Sections";
import { DeleteManyModal, SelectionBar, type Target, useSelection } from "./Selection";
import { type Snapshots, SnapshotTable } from "./Snapshots";
import { TemplateVersions } from "./TemplateVersions";

function IsolatedTag() {
  return <span className="rounded-[2px] border border-warn px-1.5 py-0.5 font-mono text-ui-caption font-normal text-warn">isolated</span>;
}

const sorted = (values: string[]) => [...new Set(values)].sort((a, b) => a.localeCompare(b));

export function EnvironmentsPage({
  loaded: fleetLoaded,
  environments,
  operations,
  onAddEnvironment,
  onOpenEnvironment,
  onNewBoxForEnvironment,
  onPublish,
  onChanged,
}: {
  /** The first fleet load has come back; until then the list is a skeleton. */
  loaded: boolean;
  environments: Environment[];
  operations: OperationInfo[];
  onAddEnvironment: () => void;
  onOpenEnvironment: (environmentId: string) => void;
  onNewBoxForEnvironment: (environmentId: string) => void;
  /** Publishes a new template version, from the saved branches. */
  onPublish: (environment: Environment) => void;
  /** Several environments were deleted. */
  onChanged: () => void;
}) {
  const profileList = useProfiles();
  const loaded = fleetLoaded && !!profileList;
  const profiles = profileList ?? [];
  const logins = useGitHubLogins();
  const showProfiles = profiles.length > 1;
  const accounts = sorted([...logins, ...environments.flatMap((e) => (e.github ? [e.github] : []))]);
  const [repo, repoSelect] = useFilter("All repositories", [
    ...sorted(environments.flatMap((e) => e.repos.map((r) => r.repo))).map((r) => ({ value: r, label: shortRepo(r) })),
    ...(environments.some((e) => e.repos.length === 0) ? [{ value: NONE, label: "No repository" }] : []),
  ], !loaded);
  const [github, githubSelect] = useFilter("All accounts", [
    ...accounts.map((a) => ({ value: a, label: a })),
    ...(environments.some((e) => !e.github) ? [{ value: NONE, label: "No account" }] : []),
  ], !loaded);
  const [profile, profileSelect] = useFilter(
    "All profiles",
    profiles.map((p) => ({ value: p.name, label: p.default ? `${p.name} ★` : p.name })),
    !loaded,
  );
  const shown = environments.filter(
    (e) =>
      (!repo || (repo === NONE ? e.repos.length === 0 : e.repos.some((r) => r.repo === repo))) &&
      (!github || (e.github || NONE) === github) &&
      (!profile || e.box_profile === profile),
  );
  const selection = useSelection(shown.map((e) => e.id));
  const picked = shown.filter((e) => selection.picked.includes(e.id));
  const publishable = picked.filter((e) => !templateOperation(operations, e.id));
  const { value: deleting, key: deletingKey, show: setDeleting, close: closeDelete } = useDialog<Target[]>();
  return (
    <div className="w-full">
      <div className="mb-6 flex flex-wrap items-center gap-x-2 gap-y-4">
        <h1 className="mr-auto text-ui-title font-medium tracking-[-0.01em]">Environments</h1>
        {/* Below the title until all of it fits on one line; in pairs on a phone, the odd one first and full width. */}
        <div className="order-last grid w-full grid-cols-2 gap-2 empty:hidden lg:flex xl:order-none xl:w-auto max-lg:[&>:first-child:nth-last-child(odd)]:col-span-2">
          {repoSelect}
          {githubSelect}
          {profileSelect}
        </div>
        <button type="button" onClick={onAddEnvironment} className="inline-flex ui-button-primary items-center gap-2 border border-cta px-4">
          <Plus className="h-4 w-4" />
          Add environment
        </button>
      </div>

      <DataTable
        label="Environments"
        columns={[
          { header: "Environment" },
          { header: "GitHub" },
          ...(showProfiles ? [{ header: "Profile" }] : []),
          { header: "Template" },
          { header: "Boxes" },
          { header: "Actions", srOnly: true },
        ]}
        selection={selection.rows}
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
          <DataRow key={e.id} id={e.id} textValue={e.slug} onAction={() => onOpenEnvironment(e.id)} className="font-mono whitespace-nowrap text-ink-2">
            <Cell>
              <div className="flex items-center gap-2 font-medium text-ink">
                {e.name || e.slug}
                {e.isolated && <IsolatedTag />}
              </div>
              <div title={repoSummary(e.repos)} className="mt-0.5 max-w-[420px] truncate text-ui-meta text-ink-3">{repoSummary(e.repos)}</div>
            </Cell>
            <Cell>{e.github || "—"}</Cell>
            {showProfiles && <Cell>{e.box_profile}</Cell>}
            <Cell>
              {templateOperation(operations, e.id) ? (
                <span className="inline-flex items-center gap-2 text-ink">
                  <Spinner className="text-accent" />
                  {templateOperation(operations, e.id)?.title}
                </span>
              ) : e.version_in_use ? (
                <>
                  <span className="text-ink">v{e.version_in_use}</span>
                  {e.template_stale && <span className="ml-2 text-ui-meta text-warn">out of date</span>}
                </>
              ) : (
                <span className="text-ink-3">none</span>
              )}
            </Cell>
            <Cell>
              {e.active_boxes ?? 0}
              {!!e.outdated_boxes && <span className="ml-2 text-ui-meta text-warn">{e.outdated_boxes} outdated</span>}
            </Cell>
            <Cell className="py-2! text-right">
              {!!e.version_in_use && (
                <Button onPress={() => onNewBoxForEnvironment(e.id)} className="inline-flex ui-button-secondary items-center gap-1 px-4">
                  <Plus className="h-4 w-4" />
                  Box
                </Button>
              )}
            </Cell>
          </DataRow>
        ))}
      </DataTable>

      <SelectionBar picked={picked.length} onClear={selection.clear}>
        <ActionButton
          icon={<Camera />}
          disabled={publishable.length === 0}
          onClick={() => {
            publishable.forEach(onPublish);
            selection.clear();
          }}
        >
          Publish template
        </ActionButton>
        <ActionButton icon={<Trash />} danger onClick={() => setDeleting(picked.map((e) => ({ name: e.slug, path: environmentURL(e.id) })))}>
          Delete
        </ActionButton>
      </SelectionBar>
      {deleting && <DeleteManyModal key={deletingKey} targets={deleting} one="environment" many="environments" onClose={closeDelete} onDone={onChanged} />}
    </div>
  );
}

/** What a build is made from: each repository's saved branch, the template box as
 * it is, or a ref chosen for this build. */
type BuildFrom = "saved" | "refs";

const TABS = [
  ["overview", "Overview"],
  ["setup", "Setup"],
  ["settings", "Settings"],
] as const;

export function EnvironmentDetailPage({
  environmentId,
  tab,
  onTab,
  onSlugChanged,
  onBack,
  onOpenBox,
  onOpenBoxConsole,
  onNewBoxForEnvironment,
  onNewBoxFromSnapshot,
  operations,
  onRunInBackground,
  onRunOperation,
  onFollowOperation,
  onDeleted,
  onEnvironmentChanged,
  onNotify,
  refreshSeq,
  snapshots,
}: {
  environmentId: string;
  /** The section the address names, if any. */
  tab: string | undefined;
  onTab: (tab: string) => void;
  /** The page was opened by a slug the environment no longer has. */
  onSlugChanged: (slug: string) => void;
  onBack: () => void;
  onOpenBox: (boxId: string) => void;
  onOpenBoxConsole: (box: Box) => void;
  onNewBoxForEnvironment: (environmentId: string) => void;
  onNewBoxFromSnapshot: (snapshot: string) => void;
  /** Its toasts have the log. */
  onRunInBackground: (title: string, subtitle: string, endpoint: string, body: Record<string, unknown>) => void;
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
  snapshots: Snapshots;
}) {
  const [detail, setDetail] = useState<EnvironmentDetail | null>(null);
  // Without a template there's only its setup to see. It stays while you're here, as builds come and go.
  const [firstTab, setFirstTab] = useState<"overview" | "setup">("overview");
  const opened = useRef(false);
  const [error, setError] = useState<string | null>(null);
  const [from, setFrom] = useState<BuildFrom>("saved");
  // The refs chosen for this build, by mount path.
  const [refs, setRefs] = useState<Record<string, string>>({});
  const { value: deleting, key: deletingKey, show: setDeleting, close: closeDelete } = useDialog<true>();
  const [checking, setChecking] = useState(false);
  const { value: deletingBox, key: deletingBoxKey, show: setDeletingBox, close: closeDeleteBox } = useDialog<Box>();
  // What the template box is being put to, until it's there.
  const [boxBusy, setBoxBusy] = useState<"sleeping..." | "waking..." | null>(null);
  const [recipeOpen, setRecipeOpen] = useState<{ file: string } | null>(null);

  const load = useCallback(async () => {
    try {
      const next = await api.getEnvironmentDetail(environmentId);
      if (!opened.current) setFirstTab(next.templates.length > 0 ? "overview" : "setup");
      opened.current = true;
      setDetail(next);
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
  const active = TABS.find(([id]) => id === tab)?.[0] ?? firstTab;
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
          <div className="flex items-center justify-between gap-4">
            <SkeletonLine width="160px" className="h-[18px]" />
            <SkeletonField width="104px" />
          </div>
        </div>
        <div className="divide-y-2 divide-bg rounded-[2px] bg-surface">
          <div className="px-5 py-3">
            <h2 className="text-ui-section font-medium text-ink">Template box</h2>
            <SkeletonLine width="55%" className="mt-2 mb-1 opacity-60" />
          </div>
          <div className="flex items-center gap-3 px-5 py-3">
            <span className="text-ui-meta whitespace-nowrap text-ink-3">Build from</span>
            <SkeletonField width="180px" />
          </div>
        </div>
        <PageTabs label="Environment sections" tabs={TABS} active={active} onChange={onTab} />
        {active === "overview" ? (
          <>
            <SkeletonCard title="Boxes">
              <SkeletonText lines={1} className="px-5 py-4" />
            </SkeletonCard>
            <SkeletonCard title="Template versions">
              <SkeletonList rows={2} rowClassName="px-5 py-3.5" />
            </SkeletonCard>
          </>
        ) : active === "setup" ? (
          <>
            <SkeletonCard title="Repositories">
              <SkeletonList rows={1} rowClassName="px-5 py-3.5" />
            </SkeletonCard>
            <SkeletonCard title="Recipe">
              <SkeletonText lines={8} className="p-5" />
            </SkeletonCard>
          </>
        ) : (
          <SkeletonCard title="Settings">
            <SettingRowsSkeleton rows={4} />
          </SkeletonCard>
        )}
      </div>
    );
  }

  const { environment, templates, template_box: box, active_boxes: boxes } = detail;
  const { repos, peaks } = environment;
  const running = templateOperation(operations, environment.id);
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
  const source = from === "refs" ? { refs: buildRefs(refs) } : {};
  const publish = (body: Record<string, unknown>) =>
    onRunInBackground("Publishing template", environment.slug, environmentURL(environmentId, "/template-publish"), body);
  const toggleTemplateBox = async ({ id, state }: Box) => {
    const awake = state === "running";
    setBoxBusy(awake ? "sleeping..." : "waking...");
    try {
      await (awake ? api.sleepBox(id) : api.wakeBox(id));
    } catch (e) {
      onNotify(errText(e));
    }
    await load();
    setBoxBusy(null);
  };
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
          <button
            type="button"
            disabled={templates.length === 0}
            onClick={() => onNewBoxForEnvironment(environment.id)}
            title={templates.length === 0 ? "Publish a template version first" : undefined}
            className="inline-flex ui-button-primary items-center gap-1.5 border border-cta px-4 leading-none disabled:opacity-40"
          >
            <Plus className="h-4 w-4 shrink-0" />
            New box
          </button>
        </div>
      </div>

      <DriftBanners detail={detail} building={running?.op.kind === "template_build" || running?.op.kind === "template_publish"} onRebuild={() => publish({})} onChanged={changed} />

      <div className="divide-y-2 divide-bg rounded-[2px] bg-surface">
        <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 py-3 pr-2.5 pl-5">
          <div>
            <h2 className="text-ui-section font-medium text-ink">Template box</h2>
            <div className="mt-1 flex flex-wrap gap-x-2 font-mono text-ui-meta text-ink-3">
              <span className="text-ink-2">{box ? (boxBusy ?? box.state) : "none"}</span>
              {box && (
                <>
                  <span aria-hidden>·</span>
                  <button
                    type="button"
                    title="Change the size in hutch.toml"
                    onClick={() => {
                      onTab("setup");
                      setRecipeOpen({ file: "hutch.toml" });
                    }}
                    className="underline underline-offset-4 hover:text-ink"
                  >
                    {box.vcpus} vCPU, {(box.mem_mib / 1024).toFixed(0)} GB
                  </button>
                </>
              )}
              {peaks?.mem_mib && (
                <>
                  <span aria-hidden>·</span>
                  <span title={`Of ${peaks.of_vcpus ?? "—"} vCPU, ${((peaks.of_mib ?? 0) / 1024).toFixed(0)} GB`}>
                    last build peaked at {(peaks.cpus ?? 0).toFixed(1)} vCPU, {(peaks.mem_mib / 1024).toFixed(1)} GB
                  </span>
                </>
              )}
            </div>
          </div>
          <div className="flex items-center max-sm:-ml-3">
            {(!running || box?.state === "running") && (
              <ActionButton icon={<Terminal />} onClick={openTemplateBox}>
                Shell
              </ActionButton>
            )}
            {box && (
              <>
                <IconButton
                  icon={box.state === "running" ? <Moon /> : <Play />}
                  label={box.state === "running" ? "Sleep the template box" : "Wake the template box"}
                  disabled={!!running || boxBusy !== null || !!box.creating}
                  onClick={() => void toggleTemplateBox(box)}
                />
                <RemoveButton label="Delete the template box" disabled={!!running || boxBusy !== null} onClick={() => setDeletingBox(box)} />
              </>
            )}
          </div>
        </div>
        <div className="flex flex-col gap-3 py-3 pr-2.5 pl-5">
          <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
            {repos.length > 0 && (
              <div className="flex items-center gap-3">
                <span className="text-ui-meta whitespace-nowrap text-ink-3">Build from</span>
                <PixelSelect
                  ariaLabel="Build from"
                  value={from}
                  onChange={setFrom}
                  options={[
                    { value: "saved", label: "Default" },
                    { value: "refs", label: "Other ref" },
                  ]}
                  className="w-[180px]!"
                />
              </div>
            )}
            <div className="ml-auto flex min-h-11 items-center max-sm:-ml-3">
              {running ? (
                <button
                  type="button"
                  onClick={() => onFollowOperation(running.title, environment.slug, running.op)}
                  title="Show its log"
                  className="mr-2.5 inline-flex ui-button-secondary items-center gap-2 px-4 max-sm:ml-3"
                >
                  <Spinner className="text-accent" />
                  {running.title}
                </button>
              ) : (
                <>
                  <ActionButton icon={<Tools />} onClick={() => onRunInBackground("Building template", environment.slug, environmentURL(environmentId, "/template-build"), source)}>
                    Build
                  </ActionButton>
                  <ActionButton icon={<Camera />} onClick={() => publish(source)}>
                    Publish
                  </ActionButton>
                  <ActionButton icon={<Shield />} onClick={() => setChecking(true)}>
                    Doctor
                  </ActionButton>
                </>
              )}
            </div>
          </div>
          {/* Always there, so the lists are loaded by the time they're shown. */}
          <div className={from === "refs" ? "grid gap-3 pr-2.5 sm:grid-cols-2 lg:grid-cols-3" : "hidden"}>
            {repos.map((r) => (
              <div key={r.path} className="min-w-0">
                <div className="mb-1 truncate font-mono text-ui-meta text-ink-3">{shortRepo(r.repo)}</div>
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
      </div>

      <PageTabs label="Environment sections" tabs={TABS} active={active} onChange={onTab}>
        <TabSection id="overview">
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
                    className="flex w-full flex-wrap items-center gap-x-2.5 gap-y-1 px-5 py-3.5 text-left font-mono text-ui-meta text-ink-3 hover:bg-surface-2 sm:flex-nowrap"
                  >
                    <span className={`h-2 w-2 shrink-0 rounded-full ${b.state === "running" ? "bg-ok-dot" : "bg-ink-3"}`} />
                    <span className="text-ui-body font-medium whitespace-nowrap text-ink">{b.id}</span>
                    <span className="min-w-0 truncate max-sm:hidden">{b.branch}</span>
                    {unsavedWork(b) && <span className="whitespace-nowrap text-ink-2">{unsavedWork(b)}</span>}
                    {olderConfig(b, environment) && <span className="text-warn">older config</span>}
                    <span className="ml-auto whitespace-nowrap text-ink-2">
                      {b.creating ? "creating" : b.state}
                      <span className="max-sm:hidden">
                        , {b.vcpus} vCPU, {(b.mem_mib / 1024).toFixed(0)} GB
                      </span>
                    </span>
                  </button>
                ))}
              </div>
            )}
          </div>
          <FoldingCard id="versions" title="Template versions" startOpen>
            <TemplateVersions environmentId={environmentId} templates={templates} recipeDigest={detail.recipe_digest} onChanged={changed} onNotify={onNotify} />
          </FoldingCard>
          <FoldingCard id="snapshots" title="Saved snapshots" startOpen>
            <SnapshotTable load={snapshots} environment={environment.id} bordered={false} onNewBox={onNewBoxFromSnapshot} onNotify={onNotify} />
          </FoldingCard>
          <HistoryCard environmentId={environmentId} refreshSeq={refreshSeq} running={running?.op.id} onOpen={(title, op) => onFollowOperation(title, environment.slug, op)} />
        </TabSection>
        <TabSection id="setup">
          <ReposCard environment={environment} onChanged={changed} onNotify={onNotify} />
          <RecipeCard
            environment={environment}
            hasTemplateBox={!!box}
            needsBuild={templates.length === 0 || !!detail.template_stale}
            refreshSeq={refreshSeq}
            open={recipeOpen}
            onBuild={() => publish({})}
            onChanged={changed}
          />
          <SecretsCard environmentId={environmentId} isolated={!!environment.isolated} files={detail.secrets_files} onChanged={changed} onNotify={onNotify} />
        </TabSection>
        <TabSection id="settings">
          <SettingsCard
            environment={environment}
            refreshSeq={refreshSeq}
            onChanged={changed}
            onRenamed={(from, to) => {
              // Its address may be the slug it had.
              if (environmentId === from) onSlugChanged(to);
            }}
            onNotify={onNotify} onDelete={() => setDeleting(true)} />
        </TabSection>
      </PageTabs>

      {checking && (
        <DoctorModal
          onClose={() => setChecking(false)}
          onRun={(twice) => {
            setChecking(false);
            run("Template doctor", "doctor", { ...source, twice });
          }}
        />
      )}
      {deletingBox && (
        <DeleteBoxModal
          key={deletingBoxKey}
          box={deletingBox}
          onClose={closeDeleteBox}
          onDeleted={() => {
            onNotify(`Deleted ${deletingBox.id}`);
            void changed();
          }}
        />
      )}
      {deleting && (
        <DeleteEnvironmentModal
          key={deletingKey}
          environment={environment}
          onClose={closeDelete}
          onDeleted={() => {
            onNotify(`Deleted ${environment.slug}`);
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

function DeleteEnvironmentModal({ environment, onClose, onDeleted }: { environment: Environment; onClose: () => void; onDeleted: () => void }) {
  return <DeleteModal name={environment.slug} path={environmentURL(environment.id)} onDeleted={onDeleted} onClose={onClose} />;
}

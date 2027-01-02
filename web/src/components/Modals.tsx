import { useEffect, useRef, useState } from "react";
import { Dialog, Heading, Modal, ModalOverlay } from "react-aria-components";
import {
  PixelCheck as Check,
  PixelClose as X,
  PixelCopy as Copy,
  PixelWarning as AlertTriangle,
} from "./PixelIcons";
import { AgentIcon, PixelBox as BoxIcon, PixelFolder as Folder } from "./PixelIcons";
import { EffortSelect, ModelPicker, ProviderSelect } from "./ModelFields";
import { keptEffort, modelEfforts } from "../lib/models";
import { PixelSelect } from "./PixelSelect";
import { Section, Sections } from "./Sections";
import { AccountSelect } from "./RepoPicker";
import { copyText } from "../lib/clipboard";
import {
  api,
  APIError,
  type APIToken,
  type Box,
  type BatchedBox,
  type BoxPlan,
  type CreateBoxRequest,
  type CredentialProfile,
  type CreateThreadOptions,
  type CreatedBox,
  type LeadHandover,
  type RunOnceResult,
  type SizeFit,
  type Snapshot,
  type Environment,
  type GitWorktree,
  type Worker,
  errText,
  type DeletePlan,
} from "../lib/api";
import { useBackground } from "../lib/dialogs";
import type { Message } from "../lib/toasts";
import { useAction, useGitHubLogins, useLoad, useOpenModal, useProfileAgents, useProfileModels } from "../lib/hooks";
import { withheldSummary } from "../lib/configEffective";
import { askedLogins, offeredLogins, ownLogins } from "../lib/logins";
import { consoleAfterHandover } from "../lib/fleet";
import { SkeletonField, SkeletonText, Spinner } from "./Loading";
import { useEnvironmentName } from "../lib/environmentNames";

export function ModalFrame({
  title,
  footerHint,
  dismissable = true,
  wide = false,
  onClose,
  children,
}: {
  title: string;
  footerHint?: string | undefined;
  wide?: boolean;
  /** False keeps a click outside from closing it: for a secret shown once. */
  dismissable?: boolean;
  onClose: () => void;
  children: React.ReactNode;
}) {
  // Escape goes through the shared modal stack (closing only the newest, ahead
  // of drawers and page shortcuts); react-aria traps focus, makes the page
  // underneath inert, and closes on a click outside.
  useOpenModal(onClose);
  return (
    <ModalOverlay
      isOpen
      isDismissable={dismissable}
      isKeyboardDismissDisabled
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
      className="fixed inset-0 z-50 flex items-end justify-center bg-[var(--scrim)] p-0 sm:items-center sm:p-4"
    >
      <Modal className={`max-h-[92%] w-full overflow-auto rounded-t-[2px] bg-surface text-ink outline-none ${wide ? "sm:max-w-[900px]" : "sm:max-w-[520px]"} sm:rounded-[2px]`}>
        <Dialog className="outline-none">
          <div className="ui-card-header flex-nowrap">
            <Heading slot="title" className="text-ui-section font-medium">
              {title}
            </Heading>
            <button
              type="button"
              aria-label="Close"
              onClick={onClose}
              className="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink"
            >
              <X className="h-6 w-6" />
            </button>
          </div>
          <div className="p-5">{children}</div>
          {footerHint && (
            <div className="border-t-2 border-bg px-5 py-2.5 font-mono text-ui-caption text-ink-3">
              {footerHint}
            </div>
          )}
        </Dialog>
      </Modal>
    </ModalOverlay>
  );
}

/** One of a few choices side by side. */
const seg = (on: boolean) =>
  `h-11 rounded-[2px] border text-ui-body ${
    on ? "border-accent-line bg-accent-bg font-medium text-ink" : "border-line-2 bg-bg text-ink-2 hover:border-line-strong hover:text-ink"
  } disabled:opacity-40`;

const EGRESS = { open: "Open", deny: "Deny all", allowlist: "Allow list" };

export function CreateBoxModal({
  environments,
  boxes = [],
  workers = [],
  initialEnvironment,
  initialSnapshot,
  onClose,
  onCreated,
  onCreatedMany,
}: {
  environments: Environment[];
  boxes?: Box[] | undefined;
  workers?: Worker[] | undefined;
  initialEnvironment?: string | undefined;
  initialSnapshot?: string | undefined;
  onClose: () => void;
  onCreated: (box: CreatedBox) => Message;
  onCreatedMany: (boxes: BatchedBox[]) => Message;
}) {
  const forkable = boxes.filter((b) => !b.kind && !b.creating);
  const liveSources = forkable.filter((b) => b.state === "running" && b.environment);
  // Boxes are made from an environment's template, so one without any can't be chosen.
  const templated = environments.filter((e) => e.version_in_use);
  const [sourceType, setSourceType] = useState<"environment" | "box" | "live" | "snapshot" | "image">(
    initialSnapshot ? "snapshot" : initialEnvironment || templated.length > 0 ? "environment" : "image",
  );
  const [snapshots, setSnapshots] = useState<Snapshot[]>([]);
  const [snapshotPicked, setSnapshot] = useState(initialSnapshot ?? "");
  const snapshot = snapshotPicked || (snapshots[0]?.name ?? "");
  useEffect(() => {
    api.listSnapshots().then(setSnapshots, () => setSnapshots([]));
  }, []);
  const environmentName = useEnvironmentName();
  const [environment, setEnvironment] = useState(initialEnvironment ?? templated[0]?.id ?? "");
  const [copyOf, setCopyOf] = useState(forkable.find((b) => b.state !== "running")?.id ?? forkable.at(0)?.id ?? "");
  const [liveBox, setLiveBox] = useState(liveSources.at(0)?.id ?? "");
  // The worktrees of the box whose Git work is copied, and the branch of the one picked.
  const [worktrees, setWorktrees] = useState<{ box: string; list: GitWorktree[] }>({ box: "", list: [] });
  const [worktreePicked, setWorktree] = useState("");
  const [image, setImage] = useState("base");
  const [name, setName] = useState("");
  const [ttl, setTtl] = useState("");
  // "" leaves the machine to hutchd.
  const [workerPicked, setWorker] = useState("");
  // null until a login is ticked or unticked.
  const [ticked, setTicked] = useState<string[] | null>(null);
  const accounts = useGitHubLogins();
  // null is the main one; "" is none.
  const [account, setAccount] = useState<string | null>(null);
  const [countRaw, setCount] = useState("");
  const count = Number.parseInt(countRaw, 10) || 1;
  const [branch, setBranch] = useState("");
  // "" asks for nothing: your size settings decide.
  const [vcpus, setVcpus] = useState("");
  const [memMib, setMemMib] = useState("");
  // What an image box gets for them.
  const [imageSize, setImageSize] = useState<SizeFit>();
  // "" asks for nothing: the box gets its environment's, its source box's or
  // your setting's.
  const [egress, setEgress] = useState<"" | "open" | "deny" | "allowlist">("");
  const [planDefaults, setPlanDefaults] = useState({ of: "", egress: "", agent: "" });
  const [domainsRaw, setDomainsRaw] = useState("");
  const [startChoice, setStart] = useState<"none" | "agent" | "cmd">("agent");
  const [agentChoice, setAgent] = useState("");
  const [model, setModel] = useState("");
  const [provider, setProvider] = useState("");
  const [effortChoice, setEffort] = useState("");
  const [cmd, setCmd] = useState("bash");
  const [prompt, setPrompt] = useState("");
  const { hidden, error, setError, run } = useBackground(onClose);
  const [planning, setPlanning] = useState(false);
  const [plan, setPlan] = useState<BoxPlan | null>(null);
  // The credential profile the box takes; "" lets hutchd pick: a fork's
  // source's, the environment's, or the default.
  const [profile, setProfile] = useState("");
  const [profiles, setProfiles] = useState<CredentialProfile[]>([]);

  useEffect(() => {
    api.listProfiles().then(
      (res) => setProfiles(res.profiles),
      () => setProfiles([]),
    );
  }, []);
  // The profile whose agents and models the menus list: the chosen one, else
  // the source box's, else the environment's, else the default.
  const environmentProfile = sourceType === "environment" ? environments.find((p) => p.id === environment)?.box_profile : "";
  const sourceBox = sourceType === "box" ? copyOf : sourceType === "live" ? liveBox : "";
  const sourceProfile = sourceBox ? boxes.find((b) => b.id === sourceBox)?.profile : undefined;
  const listProfile = profile || sourceProfile || environmentProfile || "";
  const agentList = useProfileAgents(listProfile);
  const agents = agentList ?? [];
  const chosenAgent = agents.includes(agentChoice) ? agentChoice : "";
  const start = startChoice === "agent" && agents.length === 0 ? "none" : startChoice;
  const agentsLoading = startChoice === "agent" && !agentList;
  const offers = useProfileModels(listProfile);
  // A copy is made where its source is, with its source's logins. A template's
  // disk may hold logins, so only a box of an image can be granted fewer.
  const placed = sourceType === "environment" || sourceType === "live" || sourceType === "image";
  const worker = placed && workers.length > 1 ? workerPicked : "";
  const logins = useLogins(listProfile, sourceType === "image");
  const tickedLogins = ticked ?? logins.own;
  // Without the gh login a box can't have an account.
  const github = tickedLogins.includes("gh") ? (account ?? accounts[0] ?? "") : "";
  const credentials = sourceType === "image" ? askedLogins(ticked, logins.own) : undefined;

  useEffect(() => {
    if (sourceType !== "image") return;
    let live = true;
    api.listSizes(undefined, image.trim() || "base").then(
      (sizes) => live && setImageSize(sizes.find((s) => s.current)),
      () => {},
    );
    return () => {
      live = false;
    };
  }, [sourceType, image]);

  const liveBoxAvailable = liveSources.some((b) => b.id === liveBox);
  useEffect(() => {
    if (sourceType !== "live" || !liveBox) return;
    let live = true;
    // Without them there's still the main checkout.
    api.gitWorktrees({ box: liveBox }).then(
      (list) => live && setWorktrees({ box: liveBox, list: list.filter((w) => !w.main && !w.prunable && w.branch) }),
      () => {},
    );
    return () => {
      live = false;
    };
  }, [sourceType, liveBox]);
  const liveWorktrees = worktrees.box === liveBox ? worktrees.list : [];
  const worktree = liveWorktrees.some((w) => w.branch === worktreePicked) ? worktreePicked : "";
  const canPlan = sourceType === "environment" || (sourceType === "live" && liveBoxAvailable);

  // What the box gets unasked: hutchd's plan says for an environment's, and a
  // fork takes its source box's.
  const planned = sourceType === "environment" ? environment : canPlan ? liveBox : "";
  useEffect(() => {
    if (!planned) return;
    let live = true;
    api.planBox(sourceType === "environment" ? { environment: planned } : { work_from: planned }).then(
      (p) => live && setPlanDefaults({ of: planned, egress: p.egress, agent: p.default_agent ?? "" }),
      () => {},
    );
    return () => {
      live = false;
    };
  }, [sourceType, planned]);
  const planKnown = !!planned && planDefaults.of === planned;
  // The terminal's agent when none is chosen: hutchd's pick, the menus' best guess.
  const defaultAgent = planKnown ? planDefaults.agent : "";
  const agent = chosenAgent || defaultAgent || (agents[0] ?? "");
  const efforts = modelEfforts(offers, agent, provider, model.trim());
  const effort = keptEffort(efforts, effortChoice);
  const inherited =
    sourceType === "box" ? boxes.find((b) => b.id === copyOf)?.egress : planKnown ? (planDefaults.egress as keyof typeof EGRESS) : undefined;
  const shownEgress = egress || inherited;

  const buildRequest = (): CreateBoxRequest => {
    const domains = domainsRaw
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean);
    let thread: CreateThreadOptions | undefined;
    if (start === "agent") {
      thread = {
        // A model or provider is one of the menus' agent, so that one is named.
        agent: chosenAgent || (model.trim() || provider.trim() || effort ? agent : undefined),
        model: model.trim() || undefined,
        reasoning_effort: effort || undefined,
        provider: provider.trim() || undefined,
        prompt: prompt.trim() || undefined,
      };
    } else if (start === "cmd" && cmd.trim()) {
      thread = { cmd: cmd.trim() };
    }
    return {
      id: name.trim() || undefined,
      environment: sourceType === "environment" && environment ? environment : undefined,
      from: sourceType === "box" && copyOf ? copyOf : sourceType === "snapshot" && snapshot ? snapshot : undefined,
      work_from: sourceType === "live" && liveBoxAvailable ? liveBox : undefined,
      from_worktree: sourceType === "live" && liveBoxAvailable && worktree ? worktree : undefined,
      image: sourceType === "image" ? image.trim() || "base" : undefined,
      branch: sourceType === "environment" ? branch.trim() || undefined : undefined,
      vcpus: sourceType === "image" ? Number.parseInt(vcpus, 10) || undefined : undefined,
      mem_mib: sourceType === "image" ? Number.parseInt(memMib, 10) || undefined : undefined,
      egress: egress || undefined,
      domains: egress === "allowlist" && domains.length > 0 ? domains : undefined,
      ttl: ttl.trim() || undefined,
      profile: profile || undefined,
      worker: worker || undefined,
      credentials,
      // The main one isn't named, so that the box follows it.
      github: sourceType === "image" && tickedLogins.includes("gh") && github !== accounts[0] ? github || "none" : undefined,
      thread,
    };
  };

  const handlePlan = async () => {
    setPlanning(true);
    setError(null);
    try {
      setPlan(await api.planBox(buildRequest()));
    } catch (err) {
      setError(errText(err, "Failed to plan"));
    } finally {
      setPlanning(false);
    }
  };

  const handleSubmit = (e: React.SubmitEvent) => {
    e.preventDefault();
    const request = buildRequest();
    if (count > 1) {
      void run(`Creating ${count} boxes...`, `Creating ${count} boxes failed`, async () => onCreatedMany((await api.createBoxes({ ...request, count })).boxes));
    } else {
      void run(`Creating ${request.id ?? "a box"}...`, `Creating ${request.id ?? "a box"} failed`, async () => onCreated(await api.createBox(request)));
    }
  };

  const field = "ui-input w-full";
  const label = "ui-label";

  if (hidden) return null;
  return (
    <ModalFrame title="New box" onClose={onClose}>
      <form onSubmit={handleSubmit} className="ui-form">
        {error && (
          <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-ui-meta text-err">
            {error}
          </div>
        )}

        {plan ? (
          <div className="divide-y-2 divide-surface rounded-[2px] bg-bg">
            <div className="px-3 py-2 text-ui-meta font-medium text-ink-2">Plan (nothing started)</div>
            <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1.5 px-3 py-2.5 font-mono text-ui-meta">
              {[
                ["Machine", plan.worker || "-"],
                ["Why", plan.why],
                ["Start", `warm, from the template version${plan.class ? ` (${plan.class})` : ""}`],
                ["Template", plan.template],
                ["Size", plan.size],
                ["Terminal", plan.cmd ? `command: ${plan.cmd}` : plan.agent ? `${plan.agent}${plan.model ? ` · ${plan.model}` : ""}${plan.reasoning_effort ? ` · ${plan.reasoning_effort}` : ""}${plan.provider ? ` · ${plan.provider}` : ""}` : "none"],
                ["Autonomy", plan.autonomy || "-"],
                ["Logins", plan.logins.join(", ") || "none"],
                ["Profile", plan.profile || "-"],
                ["GitHub", plan.github || "-"],
                ["Egress", plan.egress + (plan.domains?.length ? ` (${plan.domains.join(", ")})` : "")],
                ...(plan.inbound === "locked" ? [["Inbound", plan.inbound]] : []),
                ...(plan.withheld?.length ? [["Not granted", withheldSummary(plan.withheld)]] : []),
              ].map(([k, v]) => (
                <div key={k} className="contents">
                  <dt className="text-ink-3">{k}</dt>
                  <dd className="break-words text-ink">{v}</dd>
                </div>
              ))}
            </dl>
            {plan.warnings && plan.warnings.length > 0 && (
              <div className="px-3 py-2 text-ui-meta text-warn">{plan.warnings.join("; ")}</div>
            )}
          </div>
        ) : (
          <>
            <div role="group" aria-label="Source" className="grid grid-cols-3 gap-2 sm:grid-cols-[4fr_3fr_3fr_3fr_3fr]">
              <button type="button" disabled={templated.length === 0} title={templated.length === 0 ? "No environment has a template yet" : undefined} onClick={() => setSourceType("environment")} className={seg(sourceType === "environment")}>
                Environment
              </button>
              <button type="button" disabled={forkable.length === 0} onClick={() => setSourceType("box")} className={seg(sourceType === "box")}>
                Fork
              </button>
              <button type="button" disabled={liveSources.length === 0} onClick={() => setSourceType("live")} className={seg(sourceType === "live")}>
                Git work
              </button>
              <button type="button" disabled={!snapshot} title={snapshot ? undefined : "No snapshots are saved"} onClick={() => setSourceType("snapshot")} className={seg(sourceType === "snapshot")}>
                Snapshot
              </button>
              <button type="button" onClick={() => setSourceType("image")} className={seg(sourceType === "image")}>
                Image
              </button>
            </div>

            {sourceType === "environment" && (
              <div className="grid grid-cols-2 gap-2">
                <div>
                  <label className={label}>Environment</label>
                  <PixelSelect
                    ariaLabel="Environment"
                    value={environment}
                    onChange={setEnvironment}
                    icon={<Folder />}
                    options={environments.map((p) => ({ value: p.id, label: p.version_in_use ? p.slug : `${p.slug}, no template`, disabled: !p.version_in_use }))}
                  />
                </div>
                <div>
                  <label className={label}>Base branch (optional)</label>
                  <input type="text" value={branch} onChange={(e) => setBranch(e.target.value)} placeholder="default branch" className={field} />
                </div>
              </div>
            )}
            {sourceType === "box" && (
              <div>
                <label className={label}>Box to fork (hutch new --from)</label>
                <PixelSelect
                  ariaLabel="Box to fork"
                  value={copyOf}
                  onChange={setCopyOf}
                  icon={<BoxIcon />}
                  options={forkable.map((b) => ({ value: b.id, label: `${b.id} · ${b.state}${b.environment ? ` · ${environmentName(b.environment)}` : ""}` }))}
                />
                <p className="mt-1.5 text-ui-meta text-ink-3">Copies the box as it is now.</p>
              </div>
            )}
            {sourceType === "live" && (
              <div>
                <div className={liveWorktrees.length > 0 ? "grid grid-cols-2 gap-2" : ""}>
                  <div>
                    <label className={label}>Running environment box</label>
                    <PixelSelect
                      ariaLabel="Running environment box"
                      value={liveBox}
                      onChange={setLiveBox}
                      icon={<BoxIcon />}
                      options={liveSources.map((b) => ({ value: b.id, label: `${b.id} · ${environmentName(b.environment ?? "")}` }))}
                    />
                  </div>
                  {liveWorktrees.length > 0 && (
                    <div>
                      <label className={label}>Checkout</label>
                      <PixelSelect
                        ariaLabel="Checkout"
                        value={worktree}
                        onChange={setWorktree}
                        options={[{ value: "", label: "Main" }, ...liveWorktrees.map((w) => ({ value: w.branch ?? "", label: `Worktree ${w.branch ?? ""}` }))]}
                      />
                    </div>
                  )}
                </div>
                <p className="mt-1.5 text-ui-meta text-ink-3">Its branch and uncommitted work, on a fresh copy of the template.</p>
              </div>
            )}
            {sourceType === "snapshot" && (
              <div>
                <label className={label}>Snapshot (hutch new --from)</label>
                <PixelSelect
                  ariaLabel="Snapshot"
                  value={snapshot}
                  onChange={setSnapshot}
                  icon={<BoxIcon />}
                  options={snapshots.map((s) => ({
                    value: s.name,
                    label: `${s.name}${s.box ? ` · from ${s.box}` : ""}${s.environment ? ` · ${environmentName(s.environment)}` : ""}`,
                  }))}
                />
                <p className="mt-1.5 text-ui-meta text-ink-3">Its files as they were when it was saved.</p>
              </div>
            )}
            {sourceType === "image" && (
              <div className="grid grid-cols-3 gap-2">
                <div>
                  <label className={label}>Image</label>
                  <input type="text" value={image} onChange={(e) => setImage(e.target.value)} className={field} />
                </div>
                <div>
                  <label className={label}>vCPUs</label>
                  <input type="number" min={1} max={64} value={vcpus} onChange={(e) => setVcpus(e.target.value)} placeholder={imageSize ? String(imageSize.cpu) : "default"} className={field} />
                </div>
                <div>
                  <label className={label}>Memory (MiB)</label>
                  <input type="number" min={512} step={512} value={memMib} onChange={(e) => setMemMib(e.target.value)} placeholder={imageSize ? String(Number.parseInt(imageSize.memory, 10) * (imageSize.memory.endsWith("GB") ? 1024 : 1)) : "default"} className={field} />
                </div>
                {logins.offered.includes("gh") && (
                  <div className="col-span-3">
                    <span className={label}>GitHub account</span>
                    <AccountSelect
                      accounts={accounts}
                      none
                      value={github}
                      onChange={(next) => {
                        setAccount(next);
                        if (next && !tickedLogins.includes("gh")) setTicked([...tickedLogins, "gh"]);
                      }}
                    />
                  </div>
                )}
              </div>
            )}

            <div role="group" aria-label="Start in it" className="grid grid-cols-3 gap-2">
              <button type="button" onClick={() => setStart("agent")} disabled={agentList?.length === 0} className={seg(start === "agent" || agentsLoading)}>
                Agent
              </button>
              <button type="button" onClick={() => setStart("cmd")} className={seg(start === "cmd")}>
                Command
              </button>
              <button type="button" onClick={() => setStart("none")} className={seg(start === "none" && !agentsLoading)}>
                Nothing
              </button>
            </div>
            {agentsLoading && (
              <div role="status" aria-label="Loading agents" className="space-y-2">
                <div className="grid grid-cols-[minmax(0,4fr)_minmax(0,5fr)_minmax(0,6fr)] gap-2">
                  {["Agent", "Provider", "Model"].map((name) => (
                    <div key={name}>
                      <span className={label}>{name}</span>
                      <SkeletonField />
                    </div>
                  ))}
                </div>
                <SkeletonField />
              </div>
            )}
            {start === "agent" && (
              <div className="space-y-2">
                <div className={`grid gap-2 ${efforts.length ? "grid-cols-2" : "grid-cols-[minmax(0,4fr)_minmax(0,5fr)_minmax(0,6fr)]"}`}>
                  <div>
                    <label className={label}>Agent</label>
                    <PixelSelect
                      ariaLabel="Agent"
                      value={chosenAgent}
                      onChange={(v) => {
                        setAgent(v);
                        // They were the other agent's.
                        setModel("");
                        setProvider("");
                      }}
                      icon={<AgentIcon agent={agent} />}
                      options={[{ value: "", label: defaultAgent ? `Default (${defaultAgent})` : "Default" }, ...agents.map((a) => ({ value: a, label: a }))]}
                    />
                  </div>
                  <div>
                    <span className={label}>Provider</span>
                    <ProviderSelect
                      from={offers}
                      agent={agent}
                      value={provider}
                      onChange={(v) => {
                        setProvider(v);
                        setModel("");
                      }}
                    />
                  </div>
                  <div>
                    <span className={label}>Model</span>
                    <ModelPicker key={`${agent} ${provider}`} from={offers} agent={agent} provider={provider} value={model} onChange={setModel} />
                  </div>
                  {efforts.length > 0 && (
                    <div>
                      <span className={label}>Effort</span>
                      <EffortSelect levels={efforts} value={effort} onChange={setEffort} />
                    </div>
                  )}
                </div>
                <textarea
                  rows={1}
                  aria-label="Prompt"
                  value={prompt}
                  onChange={(e) => setPrompt(e.target.value)}
                  placeholder="What should the agent do? (optional)"
                  className="ui-textarea block w-full"
                />
              </div>
            )}
            {start === "cmd" && (
              <div>
                <label className={label}>Command (hutch new --cmd)</label>
                <input value={cmd} onChange={(e) => setCmd(e.target.value)} placeholder="bash" className={field} />
              </div>
            )}

            <Sections>
              <Section id="name" title={[placed && workers.length > 1 ? "Name, lifetime and machine" : "Name and lifetime", count > 1 && `${count} boxes`, name.trim(), ttl.trim() && `removed after ${ttl.trim()}`, worker && `on ${worker}`].filter(Boolean).join(" · ")}>
                <div className={`grid ${placed && workers.length > 1 ? "grid-cols-2 gap-2 sm:grid-cols-[3.5rem_repeat(3,minmax(0,1fr))]" : "grid-cols-[1fr_2fr_2fr] gap-2"}`}>
                  <label>
                    <span className={label}>Count</span>
                    <input type="number" min={1} max={20} value={countRaw} onChange={(e) => setCount(e.target.value)} placeholder="1" className={field} />
                  </label>
                  <label>
                    <span className={label}>Name</span>
                    <input type="text" value={name} onChange={(e) => setName(e.target.value)} placeholder={count > 1 ? "prefix: name-1, -2" : sourceType === "box" || sourceType === "snapshot" ? "<source>-fork-xxxx" : "like quiet-fox"} className={field} />
                  </label>
                  <label>
                    <span className={`${label} truncate`}>Remove after</span>
                    <input type="text" value={ttl} onChange={(e) => setTtl(e.target.value)} placeholder={placed && workers.length > 1 ? "like 2d" : "never; like 1h or 2d"} className={field} />
                  </label>
                  {placed && workers.length > 1 && (
                    <div className="min-w-0">
                      <span className={label}>Machine</span>
                      <PixelSelect
                        ariaLabel="Machine"
                        value={workerPicked}
                        onChange={setWorker}
                        options={[
                          { value: "", label: "Hutch chooses" },
                          ...workers.map((w) => ({
                            value: w.name || w.id,
                            label: `${w.name || w.id}${!w.online ? " · offline" : w.draining ? " · draining" : ""}`,
                            disabled: !w.online || w.draining,
                          })),
                        ]}
                      />
                    </div>
                  )}
                </div>
              </Section>
              <Section id="network" title={`${[profiles.length > 1 && `Profile${profile && ` ${profile}`}`, sourceType === "image" && logins.offered.length > 0 && "logins", "outbound network"].filter(Boolean).join(", ").replace(/^./, (c) => c.toUpperCase())} · ${egress ? EGRESS[egress].toLowerCase() : inherited ? `${EGRESS[inherited].toLowerCase()} (default)` : "default"}${credentials ? ` · ${credentials.length} of ${logins.offered.length} logins` : ""}`}>
                {sourceType === "image" && logins.offered.length > 0 && (
                  <div role="group" aria-label="Logins" className="flex max-h-24 flex-wrap gap-x-4 gap-y-1 overflow-y-auto">
                    {logins.offered.map((l) => (
                      <label key={l} className="flex items-center gap-1.5 text-ui-meta text-ink">
                        <input
                          type="checkbox"
                          checked={tickedLogins.includes(l)}
                          onChange={(e) => setTicked(e.target.checked ? [...tickedLogins, l] : tickedLogins.filter((x) => x !== l))}
                        />
                        {l.replace(/^provider\/(.*)$/, "$1 key").replace(/^mcp\/(.*)$/, "$1 MCP")}
                      </label>
                    ))}
                  </div>
                )}
                <div className={`grid grid-cols-3 gap-2 ${profiles.length > 1 ? "sm:grid-cols-[repeat(3,minmax(0,1fr))_minmax(0,2fr)]" : ""}`}>
                  {(["open", "deny", "allowlist"] as const).map((m) => (
                    <button key={m} type="button" onClick={() => setEgress(egress === m ? "" : m)} className={seg(shownEgress === m)}>
                      {EGRESS[m]}
                    </button>
                  ))}
                  {profiles.length > 1 && (
                    <div className="col-span-3 min-w-0 sm:col-span-1">
                    <PixelSelect
                      ariaLabel="Credential profile"
                      value={profile}
                      onChange={(v) => {
                        setProfile(v);
                        // Logins, models and custom providers are the profile's own.
                        setTicked(null);
                        setModel("");
                        setProvider("");
                      }}
                      options={[
                        {
                          value: "",
                          label:
                            sourceType === "snapshot"
                              ? "The snapshot's"
                              : sourceType === "box" || sourceType === "live"
                              ? `The source box's${sourceProfile ? ` (${sourceProfile})` : ""}`
                              : environmentProfile
                                ? `The environment's (${environmentProfile})`
                                : `The default (${profiles.find((p) => p.default)?.name ?? "default"})`,
                        },
                        ...profiles.map((p) => ({ value: p.name, label: p.default ? `${p.name} ★` : p.name })),
                      ]}
                    />
                    </div>
                  )}
                </div>
                {egress === "allowlist" && (
                  <input
                    type="text"
                    aria-label="Allowed domains"
                    value={domainsRaw}
                    onChange={(e) => setDomainsRaw(e.target.value)}
                    placeholder="github.com, *.npmjs.org, proxy.golang.org"
                    className={field}
                  />
                )}
              </Section>
            </Sections>
          </>
        )}

        <div className="flex items-center justify-between gap-2">
          <button
            type="button"
            onClick={() => (plan ? setPlan(null) : void handlePlan())}
            disabled={!canPlan || planning}
            title={plan ? undefined : canPlan ? "hutch new --dry-run" : "Plans are for environment boxes"}
            className="ui-button-secondary px-4 disabled:opacity-40"
          >
            {plan ? "Back" : planning ? "Planning..." : "Dry run"}
          </button>
          <div className="flex gap-2">
            <button
              type="button"
              onClick={onClose}
              className="ui-button-secondary px-4"
            >
              Cancel
            </button>
            <button
              type="submit"
              disabled={agentsLoading || (sourceType === "box" && !copyOf) || (sourceType === "live" && !liveBoxAvailable) || (sourceType === "snapshot" && !snapshot)}
              className="ui-button-primary px-4 disabled:opacity-45"
            >
              {count > 1 ? `Create ${count} boxes` : "Create box"}
            </button>
          </div>
        </div>
      </form>
    </ModalFrame>
  );
}

/** The logins a box of an image can be granted from a profile, and those it gets
 * unasked; none for a caller who can't list them. */
function useLogins(profile: string, wanted: boolean): { offered: string[]; own: string[] } {
  const [state, setState] = useState<{ profile: string; offered: string[]; own: string[] }>({ profile: "", offered: [], own: [] });
  useEffect(() => {
    if (!wanted) return;
    let live = true;
    Promise.all([api.listAgents(profile || undefined), api.listGitHubAccounts(), api.listProviders(profile), api.listMCPServers(profile), api.explainConfig()]).then(
      ([agents, github, providers, mcp, config]) => {
        if (!live) return;
        const offered = offeredLogins({ agents, github: github.accounts.length, providers: providers.providers, mcp: mcp.servers });
        const setting = config.settings.find((s) => s.key === "credentials")?.value;
        setState({ profile, offered, own: ownLogins(offered, Array.isArray(setting) ? setting.map(String) : []) });
      },
      () => live && setState({ profile, offered: [], own: [] }),
    );
    return () => {
      live = false;
    };
  }, [profile, wanted]);
  // Never another profile's while this one's load.
  return state.profile === profile ? state : { offered: [], own: [] };
}

/** RunOnceModal runs one command in a new box, which hutchd removes when it ends. */
export function RunOnceModal({ onClose }: { onClose: () => void }) {
  const [command, setCommand] = useState("");
  const [image, setImage] = useState("base");
  const [result, setResult] = useState<RunOnceResult | null>(null);
  const { busy, error, run } = useAction();
  // Closing gives the call up, which stops the command and removes its box.
  const call = useRef<AbortController | null>(null);
  useEffect(() => () => call.current?.abort(), []);

  const submit = async (e: React.SubmitEvent) => {
    e.preventDefault();
    const { signal } = (call.current = new AbortController());
    setResult(null);
    await run("Run failed", async () => setResult(await api.runOnce({ command, image: image.trim() || "base" }, signal)));
  };
  const output = "max-h-24 overflow-auto rounded-[2px] border border-line-2 bg-bg p-2.5 font-mono text-ui-meta whitespace-pre-wrap break-words";

  return (
    <ModalFrame title="Run once" footerHint="POST /v1/run" dismissable={false} onClose={onClose}>
      <form onSubmit={(e) => void submit(e)} className="ui-form">
        <p className="text-ui-meta text-ink-3">Runs a command in a new box. The box is deleted when the command ends, or when you close this.</p>
        <label className="block">
          <span className="ui-label">Command</span>
          <input type="text" autoFocus value={command} onChange={(e) => setCommand(e.target.value)} placeholder="uname -a" autoCapitalize="off" autoCorrect="off" spellCheck={false} className="ui-input w-full" />
        </label>
        <label className="block">
          <span className="ui-label">Image</span>
          <input type="text" value={image} onChange={(e) => setImage(e.target.value)} className="ui-input w-full" />
        </label>
        {error && <div role="alert" className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-ui-meta text-err">{error}</div>}
        {result && (
          <div role="status" className="space-y-2">
            <div className={`text-ui-body ${result.exit_code === 0 && !result.timed_out ? "text-ok" : "text-err"}`}>
              {result.timed_out ? "Timed out" : `Exit code ${result.exit_code}`}
            </div>
            {result.stdout && <pre aria-label="Output" className={`${output} text-ink`}>{result.stdout}</pre>}
            {result.stderr && <pre aria-label="Errors" className={`${output} text-warn`}>{result.stderr}</pre>}
            {!!result.warnings?.length && <p className="text-ui-meta text-warn">{result.warnings.join("; ")}</p>}
          </div>
        )}
        <div className="flex justify-end gap-2">
          <button type="button" onClick={onClose} className="ui-button-secondary px-4">
            {result ? "Close" : "Cancel"}
          </button>
          <button type="submit" disabled={busy || !command.trim()} className="ui-button-primary px-4 disabled:opacity-45">
            {busy ? "Running..." : "Run"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}

/** ForkProfileField picks the credential profile a fork takes; it's hidden while there's only one. */
function ForkProfileField({ value, onChange, source }: { value: string; onChange: (v: string) => void; source: string }) {
  const [profiles, setProfiles] = useState<CredentialProfile[]>([]);
  useEffect(() => {
    api.listProfiles().then(
      (res) => setProfiles(res.profiles),
      () => setProfiles([]),
    );
  }, []);
  if (profiles.length <= 1) return null;
  return (
    <div>
      <div className="ui-label">Credential profile</div>
      <PixelSelect
        ariaLabel="Credential profile"
        value={value}
        onChange={onChange}
        options={[
          { value: "", label: source },
          ...profiles.map((p) => ({ value: p.name, label: p.default ? `${p.name} ★` : p.name })),
        ]}
      />
    </div>
  );
}

export function ForkModal({
  box,
  onClose,
  onForked,
}: {
  box: Box;
  onClose: () => void;
  onForked: (forked: Box) => Message;
}) {
  // "" asks for nothing: hutchd names the copy, and its branch after it.
  const [name, setName] = useState("");
  const [branch, setBranch] = useState("");
  const nameHint = `${box.id.slice(0, 53)}-fork-xxxx`;
  // "" asks for nothing: the copy keeps the box's size.
  const [vcpus, setVcpus] = useState("");
  const [memMib, setMemMib] = useState("");
  const [profile, setProfile] = useState("");
  const [ttl, setTtl] = useState("");
  const { hidden, error, run } = useBackground(onClose);

  const handleFork = (e: React.SubmitEvent) => {
    e.preventDefault();
    void run(`Forking ${box.id}...`, `Forking ${box.id} failed`, async () => {
      const res = await api.forkBox(box.id, {
        name: name.trim() || undefined,
        branch: (box.environment && branch.trim()) || undefined,
        vcpus: Number.parseInt(vcpus, 10) || undefined,
        mem_mib: Number.parseInt(memMib, 10) || undefined,
        profile: profile || undefined,
        ttl: ttl.trim() || undefined,
      });
      return onForked(res);
    });
  };

  if (hidden) return null;
  return (
    <ModalFrame
      title={`Fork ${box.id}`}
      footerHint={`POST /v1/boxes/${box.id}/fork`}
      onClose={onClose}
    >
      <form onSubmit={handleFork} className="ui-form">
        {error && (
          <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-ui-meta text-err">
            {error}
          </div>
        )}

        <div className="grid grid-cols-2 gap-2">
          <div>
            <label className="ui-label">New box name</label>
            <input
              type="text"
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder={nameHint}
              className="ui-input w-full"
            />
          </div>
          {box.environment && (
            <div>
              <label className="ui-label">Branch</label>
              <input
                type="text"
                value={branch}
                onChange={(e) => setBranch(e.target.value)}
                placeholder={`hutch/${name.trim() || nameHint}`}
                className="ui-input w-full"
              />
            </div>
          )}
        </div>

        <div className="grid grid-cols-2 gap-2">
          <div>
            <label className="ui-label">vCPUs</label>
            <input
              type="number"
              min={1}
              max={64}
              value={vcpus}
              onChange={(e) => setVcpus(e.target.value)}
              placeholder={String(box.vcpus || "the source's")}
              className="ui-input w-full"
            />
          </div>
          <div>
            <label className="ui-label">RAM (MiB)</label>
            <input
              type="number"
              min={512}
              step={512}
              value={memMib}
              onChange={(e) => setMemMib(e.target.value)}
              placeholder={String(box.mem_mib || "the source's")}
              className="ui-input w-full"
            />
          </div>
        </div>

        <ForkProfileField
          value={profile}
          onChange={setProfile}
          source={box.profile ? `The source box's (${box.profile})` : "The source box's"}
        />

        <label className="block">
          <span className="ui-label">Remove after</span>
          <input type="text" value={ttl} onChange={(e) => setTtl(e.target.value)} placeholder="never; like 1h or 2d" className="ui-input w-full" />
        </label>

        <p className="text-ui-meta text-ink-3">
          Made on {box.machine || "the source's machine"}, copy-on-write. Inherits network policy ({box.egress || "open"}) and login grants.
          {box.environment && " The fork is backed up on its own and opens PRs against the same base."}
        </p>

        <div className="flex justify-end gap-2">
          <button
            type="button"
            onClick={onClose}
            className="ui-button-secondary px-4"
          >
            Cancel
          </button>
          <button
            type="submit"
            className="ui-button-primary px-4"
          >
            Fork box
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}

export function DeleteModal({
  name,
  path,
  onDeleted,
  onClose,
}: {
  name: string;
  path: string;
  onDeleted: () => void;
  onClose: () => void;
}) {
  const [preview] = useLoad(() => api.previewDelete(path), [path], "Failed to preview deletion");
  const [refused, setRefused] = useState<DeletePlan>();
  const [typed, setTyped] = useState("");
  const { hidden, error, run } = useBackground(onClose);
  const plan = refused ?? preview.data;
  const confirmed = typed.trim() === name && preview.status === "ready" && !plan?.blocked;

  const submit = (e: React.SubmitEvent) => {
    e.preventDefault();
    if (!confirmed) return;
    void run(`Deleting ${name}...`, `Deleting ${name} failed`, async () => {
      try {
        const { pending } = await api.delete(path, plan?.lost ?? []);
        onDeleted();
        return pending ? { text: `Still to be freed: ${pending}.` } : undefined;
      } catch (err) {
        if (err instanceof APIError && err.deletePlan) {
          setRefused(err.deletePlan);
          setTyped("");
        }
        throw err;
      }
    });
  };

  if (hidden) return null;
  return (
    <ModalFrame title={`Delete ${name} permanently`} footerHint={`DELETE ${path}`} onClose={onClose}>
      <form onSubmit={submit} className="ui-form">
        {preview.status === "loading" && <SkeletonText lines={2} label="Checking what will be deleted" className="rounded-[2px] border border-err-line bg-err-bg px-3.5 py-3.5" />}
        {preview.status === "error" && <p role="alert" className="text-ui-meta text-err">{preview.error}</p>}
        {plan && (
          <div className="flex items-start gap-2.5 rounded-[2px] border border-err-line bg-err-bg px-3.5 py-3 text-ui-meta text-err">
            <AlertTriangle className="mt-0.5 h-5 w-5 shrink-0" />
            <div className="min-w-0 space-y-1 break-words">
              {plan.goes.map((line) => <p key={line}>{line}</p>)}
              {plan.lost.map((line) => <p key={line} className="font-medium">{line}</p>)}
              {plan.blocked && <p role="alert">{plan.blocked}</p>}
            </div>
          </div>
        )}

        {error && !refused && <div role="alert" className="text-ui-meta text-err">{error}</div>}

        {!plan?.blocked && (
          <label className="block">
            <span className="ui-label">
              {refused ? "Type again to confirm the loss of work: " : "Type to confirm: "}
              <span className="font-mono text-ink">{name}</span>
            </span>
            <input type="text" autoFocus value={typed} onChange={(e) => setTyped(e.target.value)} placeholder={name} className="ui-input w-full" />
          </label>
        )}

        <div className="flex justify-end gap-2">
          <button type="button" onClick={onClose} className="ui-button-secondary px-4">
            {plan?.blocked ? "Close" : "Cancel"}
          </button>
          {!plan?.blocked && (
            <button type="submit" disabled={!confirmed} className="ui-button border border-err-line bg-err px-4 text-white disabled:opacity-40">
              Delete permanently
            </button>
          )}
        </div>
      </form>
    </ModalFrame>
  );
}

export function DeleteBoxModal({ box, onClose, onDeleted }: { box: Box; onClose: () => void; onDeleted: () => void }) {
  return <DeleteModal name={box.id} path={`/v1/boxes/${encodeURIComponent(box.id)}`} onDeleted={onDeleted} onClose={onClose} />;
}

const SCOPES = ["boxes:read", "boxes:write", "exec", "run", "events", "logins", "admin"] as const;

function KeyChip({ label, on, disabled, onClick }: { label: string; on: boolean; disabled?: boolean; onClick: () => void }) {
  return (
    <button
      type="button"
      aria-pressed={on}
      disabled={disabled}
      onClick={onClick}
      className={`rounded-[2px] border px-2.5 py-1 font-mono text-ui-meta ${
        on ? "border-accent-line bg-accent-bg text-ink" : "border-line-2 bg-bg text-ink-2 hover:border-line-strong hover:text-ink"
      } disabled:opacity-35`}
    >
      {label}
    </button>
  );
}

export function CreateKeyModal({
  lockedBox,
  onClose,
  onCreated,
}: {
  lockedBox?: string | undefined;
  onClose: () => void;
  onCreated: (token: APIToken, secret: string) => void;
}) {
  const [name, setName] = useState(lockedBox ? `${lockedBox}-key` : "");
  const [scopes, setScopes] = useState<string[]>(["boxes:read", "exec"]);
  const [boxesRaw, setBoxesRaw] = useState(lockedBox ?? "");
  const [ttl, setTtl] = useState("720h");
  // The credential profiles the key is limited to; none picked is all of them.
  const [allProfiles, setAllProfiles] = useState<CredentialProfile[]>([]);
  const [profiles, setProfiles] = useState<string[]>([]);
  const grantsLogins = scopes.includes("logins") && !scopes.includes("admin");
  const { busy: submitting, error, run } = useAction();
  const [minted, setMinted] = useState<{ token: APIToken; secret: string } | null>(null);
  const [copied, setCopied] = useState(false);

  useEffect(() => {
    api.listProfiles().then(
      (res) => setAllProfiles(res.profiles),
      () => setAllProfiles([]),
    );
  }, []);

  const toggleScope = (s: string) => {
    if (lockedBox && s === "admin") return;
    setScopes((prev) => (prev.includes(s) ? prev.filter((x) => x !== s) : [...prev, s]));
  };

  const handleSubmit = async (e: React.SubmitEvent) => {
    e.preventDefault();
    if (!name.trim() || scopes.length === 0) return;
    await run("Failed to create key", async () => {
      const boxes = lockedBox
        ? [lockedBox]
        : boxesRaw
            .split(",")
            .map((s) => s.trim())
            .filter(Boolean);
      const res = await api.createToken({
        name: name.trim(),
        scopes,
        boxes: boxes.length > 0 ? boxes : undefined,
        profiles: grantsLogins && profiles.length > 0 ? profiles : undefined,
        ttl: ttl.trim() || undefined,
      });
      setMinted(res);
      onCreated(res.token, res.secret);
    });
  };

  const copySecret = async () => {
    if (!minted) return;
    await copyText(minted.secret);
    setCopied(true);
    setTimeout(() => setCopied(false), 1800);
  };

  return (
    <ModalFrame
      title={lockedBox ? `Create API key for ${lockedBox}` : "Create API key"}
      footerHint="POST /v1/tokens"
      onClose={onClose}
    >
      {minted ? (
        <div className="ui-form">
          <div className="rounded-[2px] bg-bg p-3.5 text-ui-meta text-ink-2">
            Key <span className="font-medium text-ink">{minted.token.name}</span> created. Copy this secret now — hutchd stores only its SHA-256 hash.
          </div>
          <div className="flex items-center gap-2 rounded-[2px] border border-line-2 bg-bg p-2.5">
            <code className="flex-1 overflow-x-auto font-mono text-ui-meta text-ink">{minted.secret}</code>
            <button
              type="button"
              onClick={() => void copySecret()}
              className="inline-flex ui-button-secondary items-center gap-1 px-4"
            >
              {copied ? <Check className="h-4 w-4 text-ok" /> : <Copy className="h-4 w-4" />}
              {copied ? "Copied" : "Copy"}
            </button>
          </div>
          <div className="flex justify-end">
            <button
              type="button"
              onClick={onClose}
              className="ui-button-primary px-4"
            >
              Done
            </button>
          </div>
        </div>
      ) : (
        <form onSubmit={(e) => void handleSubmit(e)} className="ui-form">
          {error && (
            <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-ui-meta text-err">
              {error}
            </div>
          )}

          <div>
            <label className="ui-label">Name</label>
            <input
              type="text"
              required
              autoFocus
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder="ci-runner"
              className="ui-input w-full"
            />
          </div>

          <div>
            <label className="ui-label">Scopes</label>
            <div className="flex flex-wrap gap-1.5">
              {SCOPES.map((s) => {
                const disabled = Boolean(lockedBox && s === "admin");
                return <KeyChip key={s} label={s} on={scopes.includes(s)} disabled={disabled} onClick={() => toggleScope(s)} />;
              })}
            </div>
          </div>

          {grantsLogins && allProfiles.length > 0 && (
            <div>
              <div className="ui-label">Credential profiles its boxes may use</div>
              <div className="flex flex-wrap gap-1.5">
                <KeyChip label="all" on={profiles.length === 0} onClick={() => setProfiles([])} />
                {allProfiles.map(({ name: p }) => (
                  <KeyChip
                    key={p}
                    label={p}
                    on={profiles.includes(p)}
                    onClick={() => setProfiles((prev) => (prev.includes(p) ? prev.filter((x) => x !== p) : [...prev, p]))}
                  />
                ))}
              </div>
            </div>
          )}

          <div className="grid grid-cols-2 gap-2">
            <div>
              <label className="ui-label">Boxes</label>
              <input
                type="text"
                disabled={Boolean(lockedBox)}
                value={boxesRaw}
                onChange={(e) => setBoxesRaw(e.target.value)}
                placeholder="all boxes"
                className="ui-input w-full disabled:opacity-60"
              />
            </div>
            <div>
              <label className="ui-label">TTL (optional)</label>
              <input
                type="text"
                value={ttl}
                onChange={(e) => setTtl(e.target.value)}
                placeholder="720h"
                className="ui-input w-full"
              />
            </div>
          </div>

          <div className="flex justify-end gap-2">
            <button
              type="button"
              onClick={onClose}
              className="ui-button-secondary px-4"
            >
              Cancel
            </button>
            <button
              type="submit"
              disabled={submitting || !name.trim() || scopes.length === 0}
              className="ui-button-primary px-4 disabled:opacity-45"
            >
              {submitting ? "Creating..." : "Create key"}
            </button>
          </div>
        </form>
      )}
    </ModalFrame>
  );
}

export function AddMachineModal({
  workers,
  onClose,
}: {
  workers: Worker[];
  onClose: () => void;
}) {
  const [name, setName] = useState("worker-02");
  const [sshHost, setSshHost] = useState("");
  const [leadAddr, setLeadAddr] = useState("");
  const { busy: submitting, error, run } = useAction();
  const [result, setResult] = useState<{
    lead: string;
    token: string;
    name: string;
    join_cmd: string;
    cli_cmd: string;
  } | null>(null);
  const [copiedKey, setCopiedKey] = useState<"join" | "cli" | null>(null);

  const connectedWorker = result
    ? workers.find((w) => w.name === result.name && w.online)
    : undefined;

  const handleMint = async (e: React.SubmitEvent) => {
    e.preventDefault();
    await run("Failed to mint join token", async () => {
      const res = await api.enrollWorker({
        name: name.trim() || "worker-02",
        ssh: sshHost.trim() || undefined,
        address: leadAddr.trim() || undefined,
      });
      setResult(res);
    });
  };

  const copyCmd = async (kind: "join" | "cli", text: string) => {
    await copyText(text);
    setCopiedKey(kind);
    setTimeout(() => setCopiedKey(null), 1800);
  };

  return (
    <ModalFrame
      title="Add machine"
      footerHint="POST /v1/workers/enroll · 15m enrollment token"
      onClose={onClose}
    >
      {result ? (
        <div className="ui-form">
          {connectedWorker ? (
            <div className="flex items-center gap-2 rounded-[2px] bg-bg px-3.5 py-2.5 text-ui-body text-ok">
              <Check className="h-5 w-5" />
              <span>
                Machine <span className="font-mono font-medium">{connectedWorker.name}</span> connected (
                {connectedWorker.cpus} cores · {(connectedWorker.mem_mib / 1024).toFixed(0)} GB).
              </span>
            </div>
          ) : (
            <div className="flex items-center gap-2.5 rounded-[2px] bg-bg px-3.5 py-2.5 text-ui-meta text-ink-2">
              <Spinner className="text-warn-dot" />
              <span>
                Waiting for <span className="font-mono text-ink">{result.name}</span> to dial{" "}
                <span className="font-mono text-ink">{result.lead}</span>...
              </span>
            </div>
          )}

          <div>
            <div className="mb-1.5 flex items-center justify-between text-ui-meta font-medium text-ink-2">
              <span>Run on the new Linux host (if hutchd is installed)</span>
              <button
                type="button"
                onClick={() => void copyCmd("join", result.join_cmd)}
                className="inline-flex items-center gap-1 text-ink hover:underline"
              >
                {copiedKey === "join" ? <Check className="h-4 w-4 text-ok" /> : <Copy className="h-4 w-4" />}
                {copiedKey === "join" ? "Copied" : "Copy"}
              </button>
            </div>
            <pre className="overflow-x-auto rounded-[2px] border border-line-2 bg-bg p-2.5 font-mono text-ui-meta text-ink">
              {result.join_cmd}
            </pre>
          </div>

          <div>
            <div className="mb-1.5 flex items-center justify-between text-ui-meta font-medium text-ink-2">
              <span>Or full install + join from your laptop over SSH</span>
              <button
                type="button"
                onClick={() => void copyCmd("cli", result.cli_cmd)}
                className="inline-flex items-center gap-1 text-ink hover:underline"
              >
                {copiedKey === "cli" ? <Check className="h-4 w-4 text-ok" /> : <Copy className="h-4 w-4" />}
                {copiedKey === "cli" ? "Copied" : "Copy"}
              </button>
            </div>
            <pre className="overflow-x-auto rounded-[2px] border border-line-2 bg-bg p-2.5 font-mono text-ui-meta text-ink">
              {result.cli_cmd}
            </pre>
          </div>

          <div className="flex justify-end">
            <button
              type="button"
              onClick={onClose}
              className="ui-button-primary px-4"
            >
              Done
            </button>
          </div>
        </div>
      ) : (
        <form onSubmit={(e) => void handleMint(e)} className="ui-form">
          <p className="text-ui-meta text-ink-2">
            Mint a one-time 15-minute enrollment token so another Linux host can join this fleet as a worker. Multi-machine fleets require an S3/R2 bucket (<span className="font-mono text-ink">hutch machine bucket</span>).
          </p>

          {error && (
            <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-ui-meta text-err">
              {error}
            </div>
          )}

          <div>
            <label className="ui-label">Machine name</label>
            <input
              type="text"
              required
              autoFocus
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder="worker-02"
              className="ui-input w-full"
            />
          </div>

          <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
            <div>
              <label className="ui-label">SSH host (optional)</label>
              <input
                type="text"
                value={sshHost}
                onChange={(e) => setSshHost(e.target.value)}
                placeholder="ubuntu@worker-02"
                className="ui-input w-full"
              />
            </div>
            <div>
              <label className="ui-label">Lead address (optional)</label>
              <input
                type="text"
                value={leadAddr}
                onChange={(e) => setLeadAddr(e.target.value)}
                placeholder="auto from browser host"
                className="ui-input w-full"
              />
            </div>
          </div>

          <div className="flex justify-end gap-2">
            <button
              type="button"
              onClick={onClose}
              className="ui-button-secondary px-4"
            >
              Cancel
            </button>
            <button
              type="submit"
              disabled={submitting || !name.trim()}
              className="ui-button-primary px-4 disabled:opacity-45"
            >
              {submitting ? "Generating..." : "Generate join command"}
            </button>
          </div>
        </form>
      )}
    </ModalFrame>
  );
}

export function ShortcutsModal({ onClose }: { onClose: () => void }) {
  const rows: Array<[string, string]> = [
    ["g b", "Go to Boxes"],
    ["g m", "Go to Machines"],
    ["g p", "Go to Environments"],
    ["g k", "Go to Access"],
    ["g a", "Go to Agents"],
    ["g l", "Go to Agents · Config"],
    ["g e", "Go to Events"],
    ["g w", "Go to Webhooks"],
    ["g c", "Go to Config"],
    ["c  or  `", "Open Ghostty Console (on a box)"],
    ["p", "Open Headless Prompt runner (on a box)"],
    ["d", "Open Git: changes, commit, push, pull request (on a box)"],
    ["f", "Fork box (on a box)"],
    ["Ctrl+]", "Detach and close Ghostty Console"],
    ["Alt+Enter", "Toggle full-screen Console"],
    ["?", "Toggle this sheet"],
  ];
  return (
    <ModalFrame title="Keyboard shortcuts" onClose={onClose}>
      <div className="-m-5 divide-y-2 divide-bg">
        {rows.map(([keys, desc]) => (
          <div key={keys} className="flex items-center justify-between px-5 py-2 text-ui-body">
            <span className="text-ink-2">{desc}</span>
            <kbd className="rounded-[2px] border border-line-2 bg-surface-2 px-2 py-0.5 font-mono text-ui-meta text-ink">
              {keys}
            </kbd>
          </div>
        ))}
      </div>
    </ModalFrame>
  );
}

type LeadPhase =
  | { step: "confirm" }
  | { step: "handing" }
  | { step: "reconnecting"; to: LeadHandover }
  | { step: "moving"; to: LeadHandover; url: string; unreachable: boolean }
  | { step: "done"; to: LeadHandover }
  | { step: "no-console"; to: LeadHandover }
  | { step: "lost"; to: LeadHandover }
  | { step: "error"; error: string };

const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));
const reconnectFor = 3 * 60_000;

/** MakeLeadModal hands the lead to target after a confirmation, then follows
 * the console to the new lead: at this origin it waits until target leads, and
 * elsewhere it opens the new lead's console once that answers. */
export function MakeLeadModal({
  target,
  lead,
  onClose,
  onLeadMoved,
}: {
  target: Worker;
  lead?: Worker | undefined;
  onClose: () => void;
  onLeadMoved: () => void;
}) {
  const [phase, setPhase] = useState<LeadPhase>({ step: "confirm" });
  const alive = useRef(true);
  useEffect(
    () => () => {
      alive.current = false;
    },
    [],
  );
  const from = lead?.name ?? "The lead";
  const busy = phase.step === "handing" || phase.step === "reconnecting" || (phase.step === "moving" && !phase.unreachable);

  const start = async () => {
    setPhase({ step: "handing" });
    let to: LeadHandover;
    try {
      to = await api.makeLead(target.id);
    } catch (err) {
      if (err instanceof APIError) {
        if (alive.current) setPhase({ step: "error", error: errText(err, "Handover failed") });
        return;
      }
      // The connection dropped: the lead may have moved and taken the tailnet
      // node with it before the answer got here. Wait for target to lead here.
      to = { id: target.id, name: target.name, address: "", console_url: window.location.origin + "/" };
    }
    const next = consoleAfterHandover(to.console_url, window.location.origin);
    if (next.where === "none") {
      setPhase({ step: "no-console", to });
      return;
    }
    if (next.where === "away") {
      setPhase({ step: "moving", to, url: next.url, unreachable: false });
      const deadline = Date.now() + 60_000;
      while (alive.current && Date.now() < deadline) {
        await sleep(2000);
        try {
          // Another origin: an opaque answer still says it's up.
          await fetch(new URL("v1/health", next.url), { mode: "no-cors", cache: "no-store" });
          window.location.assign(new URL(window.location.pathname + window.location.search, next.url).href);
          return;
        } catch {
          // Not up yet.
        }
      }
      if (alive.current) setPhase({ step: "moving", to, url: next.url, unreachable: true });
      return;
    }
    setPhase({ step: "reconnecting", to });
    const deadline = Date.now() + reconnectFor;
    while (alive.current && Date.now() < deadline) {
      await sleep(1500);
      const ws = await api.listWorkers().catch(() => null);
      if (ws?.some((w) => w.id === to.id && w.lead)) {
        onLeadMoved();
        setPhase({ step: "done", to });
        return;
      }
    }
    if (alive.current) setPhase({ step: "lost", to });
  };

  const button = "ui-button-secondary px-4";
  return (
    <ModalFrame
      title={`Make ${target.name} the lead`}
      footerHint={`POST /v1/workers/${target.id}/lead · CLI: hutch machine lead ${target.name}`}
      onClose={() => {
        if (!busy) onClose();
      }}
    >
      {phase.step === "confirm" && (
        <div className="space-y-4 text-ui-body text-ink-2">
          <ul className="list-disc space-y-1.5 pl-5">
            <li>
              Changes stop for a few seconds while {from} hands <span className="font-mono text-ink">{target.name}</span> the
              database and master key. Calls under way get <span className="font-mono">machines.handover_timeout</span> to
              finish; if they don't, the handover is called off and nothing changes.
            </li>
            <li>Boxes keep running throughout.</li>
            <li>
              {from} restarts as a worker of <span className="font-mono text-ink">{target.name}</span>, which serves the
              console from then on. This page reconnects to it.
            </li>
          </ul>
          <div className="flex justify-end gap-2 pt-2">
            <button type="button" onClick={onClose} className={button}>
              Cancel
            </button>
            <button
              type="button"
              autoFocus
              onClick={() => void start()}
              className="ui-button-primary px-4"
            >
              Make lead
            </button>
          </div>
        </div>
      )}
      {(busy || phase.step === "moving") && (
        <div role="status" className="space-y-3 text-ui-body text-ink-2">
          <div className="flex items-center gap-2.5 text-ink">
            {phase.step === "moving" && phase.unreachable ? (
              <span className="h-2 w-2 rounded-full bg-err" />
            ) : (
              <Spinner className="text-warn-dot" />
            )}
            {phase.step === "handing" && <>Pausing changes and handing the lead to {target.name}...</>}
            {phase.step === "reconnecting" && <>{target.name} leads. Reconnecting while it starts...</>}
            {phase.step === "moving" && !phase.unreachable && <>{target.name} leads. Waiting for its console...</>}
            {phase.step === "moving" && phase.unreachable && <>{target.name} leads, but its console didn't answer.</>}
          </div>
          {phase.step === "moving" && (
            <div>
              The console moves to{" "}
              <a
                href={new URL(window.location.pathname + window.location.search, phase.url).href}
                className="font-mono text-ink underline"
              >
                {phase.url}
              </a>
              . Sign in there with <span className="font-mono">hutch web</span>, an API token, or Tailscale.
              {phase.unreachable && " If you reach the console through an SSH tunnel, run hutch web again."}
            </div>
          )}
          {phase.step === "moving" && phase.unreachable && (
            <div className="flex justify-end pt-1">
              <button type="button" onClick={onClose} className={button}>
                Close
              </button>
            </div>
          )}
        </div>
      )}
      {phase.step === "done" && (
        <div className="space-y-4 text-ui-body text-ink-2">
          <div className="flex items-center gap-2.5 text-ink">
            <Check className="h-5 w-5 text-ok" />
            {phase.to.name} leads. The console is connected to it.
          </div>
          <div className="flex justify-end">
            <button type="button" autoFocus onClick={onClose} className={button}>
              Close
            </button>
          </div>
        </div>
      )}
      {(phase.step === "no-console" || phase.step === "lost") && (
        <div className="space-y-3 text-ui-body text-ink-2">
          <div className="text-ink">{phase.step === "no-console" ? `${phase.to.name} leads.` : `No answer from ${phase.to.name} as the lead yet.`}</div>
          {phase.step === "no-console" ? (
            <div>
              It serves no console: set its address with{" "}
              <span className="font-mono text-ink">hutch config set --on {phase.to.name} api.listen &lt;address:port&gt;</span>.
            </div>
          ) : (
            <div>Check <span className="font-mono text-ink">hutch machine</span> and <span className="font-mono text-ink">hutch doctor</span>, then reload.</div>
          )}
          <div className="flex justify-end pt-1">
            <button type="button" onClick={onClose} className={button}>
              Close
            </button>
          </div>
        </div>
      )}
      {phase.step === "error" && (
        <div className="space-y-4">
          <div className="flex items-start gap-2.5 rounded-[2px] border border-err-line bg-err-bg px-3.5 py-3 text-ui-meta text-err">
            <AlertTriangle className="mt-0.5 h-5 w-5 shrink-0" />
            <div>{phase.error}</div>
          </div>
          <div className="flex justify-end">
            <button type="button" onClick={onClose} className={button}>
              Close
            </button>
          </div>
        </div>
      )}
    </ModalFrame>
  );
}

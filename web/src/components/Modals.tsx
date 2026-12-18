import { useEffect, useRef, useState } from "react";
import { Dialog, Heading, Modal, ModalOverlay } from "react-aria-components";
import {
  PixelCheck as Check,
  PixelClose as X,
  PixelCopy as Copy,
  PixelWarning as AlertTriangle,
} from "./PixelIcons";
import { AgentIcon, PixelBox as BoxIcon, PixelFolder as Folder } from "./PixelIcons";
import { PixelSelect } from "./PixelSelect";
import { copyText } from "../lib/clipboard";
import {
  api,
  APIError,
  type APIToken,
  type Box,
  type BoxPlan,
  type CreateBoxRequest,
  type CredentialProfile,
  type CreateThreadOptions,
  type CreatedBox,
  type LeadHandover,
  type ModelList,
  type Project,
  type Snapshot,
  type Worker,
  errText,
} from "../lib/api";
import { useAction, useProfileAgents } from "../lib/hooks";
import { consoleAfterHandover } from "../lib/fleet";
import { modalKeyDown, openModal } from "../lib/modals";
import { Spinner } from "./Loading";

// One listener for every modal, ahead of the page's own (capture), so Escape
// closes the newest modal and nothing underneath.
window.addEventListener("keydown", modalKeyDown, true);

export function ModalFrame({
  title,
  footerHint,
  dismissable = true,
  onClose,
  children,
}: {
  title: string;
  footerHint?: string | undefined;
  /** False keeps a click outside from closing it: for a secret shown once. */
  dismissable?: boolean;
  onClose: () => void;
  children: React.ReactNode;
}) {
  const closeRef = useRef(onClose);
  closeRef.current = onClose;
  // Escape goes through the shared modal stack (closing only the newest, ahead
  // of drawers and page shortcuts); react-aria traps focus, makes the page
  // underneath inert, and closes on a click outside.
  useEffect(() => openModal(() => closeRef.current()), []);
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
      <Modal className="max-h-[92%] w-full overflow-auto rounded-t-[2px] border border-line-2 bg-surface text-ink outline-none sm:max-w-[520px] sm:rounded-[2px]">
        <Dialog className="outline-none">
          <div className="flex items-center justify-between border-b border-line px-5 py-3.5">
            <Heading slot="title" className="text-[13px] font-semibold">
              {title}
            </Heading>
            <button
              type="button"
              aria-label="Close"
              onClick={onClose}
              className="inline-flex h-7 w-7 items-center justify-center rounded-[2px] text-ink-2 hover:bg-surface-2 hover:text-ink"
            >
              <X className="h-5 w-5" />
            </button>
          </div>
          <div className="p-5">{children}</div>
          {footerHint && (
            <div className="border-t border-line bg-surface-2 px-5 py-2.5 font-mono text-[11px] text-ink-3">
              {footerHint}
            </div>
          )}
        </Dialog>
      </Modal>
    </ModalOverlay>
  );
}

export function CreateBoxModal({
  projects,
  boxes = [],
  initialProject,
  onClose,
  onCreated,
}: {
  projects: Project[];
  boxes?: Box[] | undefined;
  initialProject?: string | undefined;
  onClose: () => void;
  onCreated: (box: CreatedBox) => void;
}) {
  const forkable = boxes.filter((b) => !b.kind);
  const liveSources = forkable.filter((b) => b.state === "running" && b.project);
  const [sourceType, setSourceType] = useState<"project" | "box" | "live" | "image">(
    initialProject || projects.length > 0 ? "project" : "image",
  );
  const [project, setProject] = useState(initialProject ?? projects.at(0)?.id ?? "");
  const [fromBox, setFromBox] = useState(forkable.find((b) => b.state !== "running")?.id ?? forkable.at(0)?.id ?? "");
  const [liveBox, setLiveBox] = useState(liveSources.at(0)?.id ?? "");
  const [image, setImage] = useState("base");
  const [name, setName] = useState("");
  const [ttl, setTtl] = useState("");
  const [branch, setBranch] = useState("");
  const [vcpus, setVcpus] = useState("4");
  const [memMib, setMemMib] = useState("4096");
  const [egress, setEgress] = useState<"open" | "deny" | "allowlist">("open");
  const [domainsRaw, setDomainsRaw] = useState("");
  const [startChoice, setStart] = useState<"none" | "agent" | "cmd">("agent");
  const [agentChoice, setAgent] = useState("");
  const [model, setModel] = useState("");
  const [provider, setProvider] = useState("");
  const [modelLists, setModelLists] = useState<ModelList[]>([]);
  const [cmd, setCmd] = useState("bash");
  const [prompt, setPrompt] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [planning, setPlanning] = useState(false);
  const [plan, setPlan] = useState<BoxPlan | null>(null);
  const [error, setError] = useState<string | null>(null);
  // The credential profile the box takes; "" lets hutchd pick: a fork's
  // source's, the project's, its GitHub account's, or the default.
  const [profile, setProfile] = useState("");
  const [profiles, setProfiles] = useState<CredentialProfile[]>([]);
  const [mainProfile, setMainProfile] = useState("");

  useEffect(() => {
    api.listProfiles().then(
      (res) => setProfiles(res.profiles),
      () => setProfiles([]),
    );
    // A box without a project goes by the main GitHub account.
    api.listGitHubAccounts().then(
      (res) => setMainProfile(res.accounts.find((a) => a.main)?.profile ?? ""),
      () => setMainProfile(""),
    );
  }, []);
  // The profile whose agents and models the menus list: the chosen one, else
  // the source box's, else the project's or the main GitHub account's, else the
  // default.
  const projectProfile = sourceType === "project" ? projects.find((p) => p.id === project)?.box_profile : mainProfile;
  const sourceBox = sourceType === "box" ? fromBox : sourceType === "live" ? liveBox : "";
  const sourceProfile = sourceBox ? boxes.find((b) => b.id === sourceBox)?.profile : undefined;
  const listProfile = profile || sourceProfile || projectProfile || "";
  const agents = useProfileAgents(listProfile);
  const agent = agents.includes(agentChoice) ? agentChoice : (agents[0] ?? "");
  const start = startChoice === "agent" && agents.length === 0 ? "none" : startChoice;
  useEffect(() => {
    api.listModels(listProfile || undefined).then(
      (res) => setModelLists(res.lists),
      () => setModelLists([]),
    );
  }, [listProfile]);
  // The models the chosen agent runs: from the chosen provider, or else its logins.
  const providerName = provider.trim().replace(/^provider\//, "");
  const modelOptions = [
    ...new Set(
      modelLists
        .filter((l) => (providerName ? l.name === `provider/${providerName}` : l.kind !== "provider"))
        .flatMap((l) => l.models.filter((m) => m.agents.includes(agent)).map((m) => m.id)),
    ),
  ];
  const providerOptions = modelLists
    .filter((l) => l.kind === "provider" && l.agents.includes(agent))
    .map((l) => l.name.replace(/^provider\//, ""));

  const selectSource = (source: typeof sourceType) => {
    setSourceType(source);
    setPlan(null);
  };
  const liveBoxAvailable = liveSources.some((b) => b.id === liveBox);
  const canPlan = sourceType === "project" || (sourceType === "live" && liveBoxAvailable);

  const buildRequest = (): CreateBoxRequest => {
    const domains = domainsRaw
      .split(/[,\n]/)
      .map((s) => s.trim())
      .filter(Boolean);
    let thread: CreateThreadOptions | undefined;
    if (start === "agent") {
      thread = {
        agent: agent || undefined,
        model: model.trim() || undefined,
        provider: provider.trim() || undefined,
        prompt: prompt.trim() || undefined,
      };
    } else if (start === "cmd" && cmd.trim()) {
      thread = { cmd: cmd.trim() };
    }
    return {
      id: name.trim() || undefined,
      project: sourceType === "project" && project ? project : undefined,
      from: sourceType === "box" && fromBox ? fromBox : undefined,
      from_box: sourceType === "live" && liveBoxAvailable ? liveBox : undefined,
      image: sourceType === "image" ? image.trim() || "base" : undefined,
      branch: sourceType === "project" ? branch.trim() || undefined : undefined,
      vcpus: sourceType === "image" ? Number.parseInt(vcpus, 10) || undefined : undefined,
      mem_mib: sourceType === "image" ? Number.parseInt(memMib, 10) || undefined : undefined,
      egress,
      domains: egress === "allowlist" && domains.length > 0 ? domains : undefined,
      ttl: ttl.trim() || undefined,
      profile: profile || undefined,
      thread,
    };
  };

  const handlePlan = async () => {
    setPlanning(true);
    setError(null);
    try {
      setPlan(await api.planBox(buildRequest()));
    } catch (err) {
      setPlan(null);
      setError(errText(err, "Failed to plan"));
    } finally {
      setPlanning(false);
    }
  };

  const handleSubmit = async (e: React.SubmitEvent) => {
    e.preventDefault();
    setSubmitting(true);
    setError(null);
    try {
      const box = await api.createBox(buildRequest());
      onCreated(box);
      onClose();
    } catch (err) {
      setError(errText(err, "Failed to create box"));
    } finally {
      setSubmitting(false);
    }
  };

  const seg = (on: boolean) =>
    `h-11 rounded-[2px] border text-[13px] ${
      on ? "border-accent-line bg-accent-bg font-medium text-ink" : "border-line-2 text-ink-2 hover:border-line-strong hover:text-ink"
    } disabled:opacity-40`;
  const field = "h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3";
  const label = "mb-1.5 block text-[11.5px] font-medium text-ink-2";

  return (
    <ModalFrame title="New box" footerHint="POST /v1/boxes" onClose={onClose}>
      <form onSubmit={(e) => void handleSubmit(e)} className="space-y-4">
        {error && (
          <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-[12px] text-err">
            {error}
          </div>
        )}

        <div>
          <label className={label}>Source</label>
          <div className="grid grid-cols-2 gap-2 sm:grid-cols-4">
            <button type="button" disabled={projects.length === 0} onClick={() => selectSource("project")} className={seg(sourceType === "project")}>
              Project template
            </button>
            <button type="button" disabled={forkable.length === 0} onClick={() => selectSource("box")} className={seg(sourceType === "box")}>
              Fork a box
            </button>
            <button type="button" disabled={liveSources.length === 0} onClick={() => selectSource("live")} className={seg(sourceType === "live")}>
              Copy Git work
            </button>
            <button type="button" onClick={() => selectSource("image")} className={seg(sourceType === "image")}>
              Base image
            </button>
          </div>
        </div>

        {sourceType === "project" && (
          <div className="grid grid-cols-2 gap-3">
            <div>
              <label className={label}>Project</label>
              <PixelSelect
                ariaLabel="Project"
                value={project}
                onChange={(v) => {
                  setProject(v);
                  setPlan(null);
                }}
                icon={<Folder />}
                options={projects.map((p) => ({ value: p.id, label: p.id }))}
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
              value={fromBox}
              onChange={setFromBox}
              icon={<BoxIcon />}
              options={forkable.map((b) => ({ value: b.id, label: `${b.id} · ${b.state}${b.project ? ` · ${b.project}` : ""}` }))}
            />
            <p className="mt-1.5 text-[11.5px] text-ink-3">The copy starts from the box's latest snapshot. Put an awake box to sleep first to include its recent work.</p>
          </div>
        )}
        {sourceType === "live" && (
          <div>
            <label className={label}>Running project box</label>
            <PixelSelect
              ariaLabel="Running project box"
              value={liveBox}
              onChange={(v) => {
                setLiveBox(v);
                setPlan(null);
              }}
              icon={<BoxIcon />}
              options={liveSources.map((b) => ({ value: b.id, label: `${b.id} · ${b.project}` }))}
            />
            <p className="mt-1.5 text-[11.5px] text-ink-3">Starts from the project template with this box’s branch and uncommitted Git work. The source keeps running.</p>
          </div>
        )}
        {sourceType === "image" && (
          <div className="grid grid-cols-3 gap-3">
            <div>
              <label className={label}>Image</label>
              <input type="text" value={image} onChange={(e) => setImage(e.target.value)} className={field} />
            </div>
            <div>
              <label className={label}>vCPUs</label>
              <input type="number" min={1} max={64} value={vcpus} onChange={(e) => setVcpus(e.target.value)} className={field} />
            </div>
            <div>
              <label className={label}>Memory (MiB)</label>
              <input type="number" min={512} step={512} value={memMib} onChange={(e) => setMemMib(e.target.value)} className={field} />
            </div>
          </div>
        )}

        <div>
          <label className={label}>Name (optional)</label>
          <input type="text" value={name} onChange={(e) => setName(e.target.value)} placeholder="auto-generated" className={field} />
        </div>

        {profiles.length > 1 && (
          <div>
            <label className={label}>Credential profile (hutch new --profile)</label>
            <PixelSelect
              ariaLabel="Credential profile"
              value={profile}
              onChange={(v) => {
                setProfile(v);
                // Models and custom providers are the profile's own.
                setModel("");
                setProvider("");
                setPlan(null);
              }}
              options={[
                {
                  value: "",
                  label:
                    sourceType === "box" || sourceType === "live"
                      ? `The source box's${sourceProfile ? ` (${sourceProfile})` : ""}`
                      : projectProfile
                        ? `The ${sourceType === "project" ? "project" : "main GitHub account"}'s (${projectProfile})`
                        : `The default (${profiles.find((p) => p.default)?.name ?? "default"})`,
                },
                ...profiles.map((p) => ({ value: p.name, label: p.default ? `${p.name} ★` : p.name })),
              ]}
            />
            <p className="mt-1.5 text-[11.5px] text-ink-3">
              The box gets this profile&apos;s logins, keys and providers, and its default agent and models; never another&apos;s.
            </p>
          </div>
        )}

        <div>
          <label className={label}>Remove after (optional)</label>
          <input type="text" value={ttl} onChange={(e) => setTtl(e.target.value)} placeholder="never; like 1h or 2d" className={field} />
        </div>

        <div>
          <label className={label}>Start in it</label>
          <div className="grid grid-cols-3 gap-2">
            <button type="button" onClick={() => setStart("agent")} disabled={agents.length === 0} className={seg(start === "agent")}>
              Agent
            </button>
            <button type="button" onClick={() => setStart("cmd")} className={seg(start === "cmd")}>
              Command
            </button>
            <button type="button" onClick={() => setStart("none")} className={seg(start === "none")}>
              Nothing
            </button>
          </div>
        </div>
        {start === "agent" && (
          <div className="space-y-3">
            <div className="grid grid-cols-3 gap-3">
              <div>
                <label className={label}>Agent</label>
                <PixelSelect
                  ariaLabel="Agent"
                  value={agent}
                  onChange={setAgent}
                  icon={<AgentIcon agent={agent} />}
                  options={agents.map((a) => ({ value: a, label: a }))}
                />
              </div>
              <div>
                <label className={label}>Model</label>
                <input
                  value={model}
                  onChange={(e) => setModel(e.target.value)}
                  placeholder="agent default"
                  list="new-box-models"
                  className={field}
                />
                <datalist id="new-box-models">
                  {modelOptions.map((id) => (
                    <option key={id} value={id} />
                  ))}
                </datalist>
              </div>
              <div>
                <label className={label}>Provider</label>
                <input
                  value={provider}
                  onChange={(e) => setProvider(e.target.value)}
                  placeholder="none"
                  list="new-box-providers"
                  className={field}
                />
                <datalist id="new-box-providers">
                  {providerOptions.map((name) => (
                    <option key={name} value={name} />
                  ))}
                </datalist>
              </div>
            </div>
            <div>
              <label className={label}>Prompt (optional)</label>
              <textarea
                rows={3}
                value={prompt}
                onChange={(e) => setPrompt(e.target.value)}
                placeholder="What should the agent do?"
                className="w-full rounded-[2px] border border-line-2 bg-bg p-2.5 text-[12.5px] text-ink placeholder-ink-3"
              />
            </div>
          </div>
        )}
        {start === "cmd" && (
          <div>
            <label className={label}>Command (hutch new --cmd)</label>
            <input value={cmd} onChange={(e) => setCmd(e.target.value)} placeholder="bash" className={field} />
          </div>
        )}

        <div>
          <label className={label}>Outbound network</label>
          <div className="grid grid-cols-3 gap-2">
            {(["open", "deny", "allowlist"] as const).map((m) => (
              <button key={m} type="button" onClick={() => setEgress(m)} className={seg(egress === m)}>
                {m === "open" ? "Open" : m === "deny" ? "Deny all" : "Allow list"}
              </button>
            ))}
          </div>
        </div>

        {egress === "allowlist" && (
          <div>
            <label className={label}>Allowed domains</label>
            <textarea
              rows={2}
              value={domainsRaw}
              onChange={(e) => setDomainsRaw(e.target.value)}
              placeholder="github.com, *.npmjs.org, proxy.golang.org"
              className="w-full rounded-[2px] border border-line-2 bg-bg p-2.5 font-mono text-[11.5px] text-ink placeholder-ink-3"
            />
          </div>
        )}

        {plan && (
          <div className="rounded-[2px] border border-line bg-surface-2">
            <div className="border-b border-line px-3 py-2 text-[11.5px] font-medium text-ink-2">Plan (nothing started)</div>
            <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1.5 px-3 py-2.5 font-mono text-[11.5px]">
              {[
                ["Machine", plan.worker || "-"],
                ["Why", plan.why],
                ["Start", `warm, from the template snapshot${plan.class ? ` (${plan.class})` : ""}`],
                ["Template", plan.template],
                ["Size", plan.size],
                ["Terminal", plan.cmd ? `command: ${plan.cmd}` : plan.agent ? `${plan.agent}${plan.model ? ` · ${plan.model}` : ""}${plan.provider ? ` · ${plan.provider}` : ""}` : "none"],
                ["Autonomy", plan.autonomy || "-"],
                ["Logins", plan.logins.join(", ")],
                ["Profile", plan.profile || "-"],
                ["GitHub", plan.github || "-"],
                ["Egress", plan.egress + (plan.domains?.length ? ` (${plan.domains.join(", ")})` : "")],
              ].map(([k, v]) => (
                <div key={k} className="contents">
                  <dt className="text-ink-3">{k}</dt>
                  <dd className="break-words text-ink">{v}</dd>
                </div>
              ))}
            </dl>
            {plan.warnings && plan.warnings.length > 0 && (
              <div className="border-t border-line px-3 py-2 text-[11.5px] text-warn">{plan.warnings.join("; ")}</div>
            )}
          </div>
        )}

        <div className="flex items-center justify-between gap-2 pt-2">
          <button
            type="button"
            onClick={() => void handlePlan()}
            disabled={!canPlan || planning}
            title={!canPlan ? "Plans are for project boxes" : "hutch new --dry-run"}
            className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink disabled:opacity-40"
          >
            {planning ? "Planning..." : "Dry run"}
          </button>
          <div className="flex gap-2">
            <button
              type="button"
              onClick={onClose}
              className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink"
            >
              Cancel
            </button>
            <button
              type="submit"
              disabled={submitting || (sourceType === "box" && !fromBox) || (sourceType === "live" && !liveBoxAvailable)}
              className="h-11 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45"
            >
              {submitting ? "Creating..." : "Create box"}
            </button>
          </div>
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
      <div className="mb-1.5 text-[11.5px] font-medium text-ink-2">Credential profile</div>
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
  onForked: (forked: Box) => void;
}) {
  const [from, setFrom] = useState<"now" | "snapshot">(box.state === "running" ? "now" : "snapshot");
  const [name, setName] = useState(`${box.id}-fork`);
  // A fork of a project box starts its own branch; other boxes have none.
  const [branch, setBranch] = useState(box.project && box.branch ? `${box.branch}-fork` : "");
  const [vcpus, setVcpus] = useState(String(box.vcpus || 4));
  const [memMib, setMemMib] = useState(String(box.mem_mib || 4096));
  const [profile, setProfile] = useState("");
  const { busy: submitting, error, run } = useAction();

  const handleFork = async (e: React.SubmitEvent) => {
    e.preventDefault();
    await run("Fork failed", async () => {
      const res = await api.forkBox(box.id, {
        name: name.trim() || undefined,
        branch: (box.project && branch.trim()) || undefined,
        from,
        vcpus: Number.parseInt(vcpus, 10) || undefined,
        mem_mib: Number.parseInt(memMib, 10) || undefined,
        profile: profile || undefined,
      });
      onForked(res);
      onClose();
    });
  };

  return (
    <ModalFrame
      title={`Fork ${box.id}`}
      footerHint={`POST /v1/boxes/${box.id}/fork`}
      onClose={onClose}
    >
      <form onSubmit={(e) => void handleFork(e)} className="space-y-4">
        {error && (
          <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-[12px] text-err">
            {error}
          </div>
        )}

        <div>
          <label className="mb-1.5 block text-[11.5px] font-medium text-ink-2">Source state</label>
          <div className="grid grid-cols-2 gap-2">
            <button
              type="button"
              disabled={box.state !== "running"}
              onClick={() => setFrom("now")}
              className={`h-11 rounded-[2px] border text-[13px] ${
                from === "now"
                  ? "border-accent-line bg-accent-bg font-medium text-ink"
                  : "border-line-2 text-ink-2 hover:border-line-strong hover:text-ink"
              } disabled:opacity-40`}
            >
              Now (checkpoint first)
            </button>
            <button
              type="button"
              onClick={() => setFrom("snapshot")}
              className={`h-11 rounded-[2px] border text-[13px] ${
                from === "snapshot"
                  ? "border-accent-line bg-accent-bg font-medium text-ink"
                  : "border-line-2 text-ink-2 hover:border-line-strong hover:text-ink"
              }`}
            >
              Last snapshot {box.generation ? `(gen ${box.generation})` : ""}
            </button>
          </div>
        </div>

        <div className="grid grid-cols-2 gap-3">
          <div>
            <label className="mb-1.5 block text-[11.5px] font-medium text-ink-2">New box name</label>
            <input
              type="text"
              value={name}
              onChange={(e) => setName(e.target.value)}
              className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink"
            />
          </div>
          {box.project && (
            <div>
              <label className="mb-1.5 block text-[11.5px] font-medium text-ink-2">Branch</label>
              <input
                type="text"
                value={branch}
                onChange={(e) => setBranch(e.target.value)}
                placeholder={`hutch/${name.trim() || "<name>"}`}
                className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink"
              />
            </div>
          )}
        </div>

        <div className="grid grid-cols-2 gap-3">
          <div>
            <label className="mb-1.5 block text-[11.5px] font-medium text-ink-2">vCPUs</label>
            <input
              type="number"
              min={1}
              max={64}
              value={vcpus}
              onChange={(e) => setVcpus(e.target.value)}
              className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink"
            />
          </div>
          <div>
            <label className="mb-1.5 block text-[11.5px] font-medium text-ink-2">RAM (MiB)</label>
            <input
              type="number"
              min={512}
              step={512}
              value={memMib}
              onChange={(e) => setMemMib(e.target.value)}
              className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink"
            />
          </div>
        </div>

        <ForkProfileField
          value={profile}
          onChange={setProfile}
          source={box.profile ? `The source box's (${box.profile})` : "The source box's"}
        />

        <p className="text-[11.5px] text-ink-3">
          Made on {box.machine || "the source's machine"}, copy-on-write. Inherits network policy ({box.egress || "open"}) and login grants.
          {box.project && " The fork is backed up on its own and opens PRs against the same base."}
        </p>

        <div className="flex justify-end gap-2 pt-2">
          <button
            type="button"
            onClick={onClose}
            className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink"
          >
            Cancel
          </button>
          <button
            type="submit"
            disabled={submitting}
            className="h-11 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45"
          >
            {submitting ? "Forking..." : "Fork box"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}

export function RestoreSnapshotModal({
  snapshot,
  onClose,
  onRestored,
}: {
  snapshot: Snapshot;
  onClose: () => void;
  onRestored: (box: Box) => void;
}) {
  const [mode, setMode] = useState<"new_box" | "in_place">("new_box");
  const [name, setName] = useState(`${snapshot.box || "box"}-restored`);
  const [profile, setProfile] = useState("");
  const { busy: submitting, error, run } = useAction();

  const handleRestore = async (e: React.SubmitEvent) => {
    e.preventDefault();
    await run("Restore failed", async () => {
      const box = await api.restoreSnapshot(snapshot.id, {
        mode,
        name: mode === "new_box" ? name.trim() || undefined : undefined,
        profile: mode === "new_box" ? profile || undefined : undefined,
      });
      onRestored(box);
      onClose();
    });
  };

  return (
    <ModalFrame
      title={`Restore ${snapshot.id}`}
      footerHint={`POST /v1/snapshots/${snapshot.id}/restore`}
      onClose={onClose}
    >
      <form onSubmit={(e) => void handleRestore(e)} className="space-y-4">
        {error && (
          <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-[12px] text-err">
            {error}
          </div>
        )}
        <div className="grid grid-cols-2 gap-2">
          <button
            type="button"
            onClick={() => setMode("new_box")}
            className={`h-11 rounded-[2px] border text-[13px] ${
              mode === "new_box"
                ? "border-accent-line bg-accent-bg font-medium text-ink"
                : "border-line-2 text-ink-2 hover:border-line-strong hover:text-ink"
            }`}
          >
            As a new box
          </button>
          <button
            type="button"
            disabled={snapshot.kind === "template"}
            onClick={() => setMode("in_place")}
            className={`h-11 rounded-[2px] border text-[13px] ${
              mode === "in_place"
                ? "border-accent-line bg-accent-bg font-medium text-ink"
                : "border-line-2 text-ink-2 hover:border-line-strong hover:text-ink"
            } disabled:opacity-40`}
          >
            In place (asleep box)
          </button>
        </div>

        {mode === "new_box" && (
          <div>
            <label className="mb-1.5 block text-[11.5px] font-medium text-ink-2">New box name</label>
            <input
              type="text"
              value={name}
              onChange={(e) => setName(e.target.value)}
              className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink"
            />
          </div>
        )}

        {mode === "new_box" && <ForkProfileField value={profile} onChange={setProfile} source="The snapshot's box's" />}

        <div className="flex justify-end gap-2 pt-2">
          <button
            type="button"
            onClick={onClose}
            className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink"
          >
            Cancel
          </button>
          <button
            type="submit"
            disabled={submitting}
            className="h-11 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45"
          >
            {submitting ? "Restoring..." : "Restore"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}

export function DeleteBoxModal({
  box,
  onClose,
  onDeleted,
}: {
  box: Box;
  onClose: () => void;
  onDeleted: () => void;
}) {
  const [typed, setTyped] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const hasWork = (box.changes ?? 0) > 0 || (box.unpushed ?? 0) > 0;
  const confirmed = typed.trim() === box.id;

  const handleDelete = async (e: React.SubmitEvent) => {
    e.preventDefault();
    if (!confirmed) return;
    setSubmitting(true);
    setError(null);
    try {
      await api.removeBox(box.id);
      onDeleted();
      onClose();
    } catch (err) {
      setError(errText(err, "Failed to delete box"));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <ModalFrame
      title={`Delete ${box.id} permanently`}
      footerHint={`DELETE /v1/boxes/${box.id}`}
      onClose={onClose}
    >
      <form onSubmit={(e) => void handleDelete(e)} className="space-y-4">
        <div className="flex items-start gap-2.5 rounded-[2px] border border-err-line bg-err-bg px-3.5 py-3 text-[12px] text-err">
          <AlertTriangle className="mt-0.5 h-5 w-5 shrink-0" />
          <div>
            Deletes box <span className="font-mono font-medium">{box.id}</span> and its local disk snapshot on{" "}
            <span className="font-mono">{box.machine || "host"}</span>.
            {hasWork && (
              <div className="mt-1">
                Unsaved work will be lost: {box.changes ?? 0} changed files and {box.unpushed ?? 0} unpushed commits.
              </div>
            )}
          </div>
        </div>

        {error && <div className="text-[12px] text-err">{error}</div>}

        <div>
          <label className="mb-1.5 block text-[11.5px] text-ink-2">
            Type <span className="font-mono text-ink">{box.id}</span> to confirm
          </label>
          <input
            type="text"
            autoFocus
            value={typed}
            onChange={(e) => setTyped(e.target.value)}
            placeholder={box.id}
            className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3"
          />
        </div>

        <div className="flex justify-end gap-2 pt-2">
          <button
            type="button"
            onClick={onClose}
            className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink"
          >
            Cancel
          </button>
          <button
            type="submit"
            disabled={!confirmed || submitting}
            className="h-11 rounded-[2px] border border-err-line bg-err px-4 text-[13px] font-medium text-white disabled:opacity-40"
          >
            {submitting ? "Deleting..." : "Delete permanently"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}

const SCOPES = ["boxes:read", "boxes:write", "exec", "run", "events", "logins", "admin"] as const;

function KeyChip({ label, on, disabled, onClick }: { label: string; on: boolean; disabled?: boolean; onClick: () => void }) {
  return (
    <button
      type="button"
      aria-pressed={on}
      disabled={disabled}
      onClick={onClick}
      className={`rounded-[2px] border px-2.5 py-1 font-mono text-[11.5px] ${
        on ? "border-accent-line bg-accent-bg text-ink" : "border-line-2 text-ink-2 hover:border-line-strong hover:text-ink"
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
        <div className="space-y-4">
          <div className="rounded-[2px] border border-line-2 bg-surface-2 p-3.5 text-[12px] text-ink-2">
            Key <span className="font-medium text-ink">{minted.token.name}</span> created. Copy this secret now — hutchd stores only its SHA-256 hash.
          </div>
          <div className="flex items-center gap-2 rounded-[2px] border border-line-2 bg-bg p-2.5">
            <code className="flex-1 overflow-x-auto font-mono text-[11.5px] text-ink">{minted.secret}</code>
            <button
              type="button"
              onClick={() => void copySecret()}
              className="inline-flex h-11 items-center gap-1 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong"
            >
              {copied ? <Check className="h-5 w-5 text-ok" /> : <Copy className="h-5 w-5" />}
              {copied ? "Copied" : "Copy"}
            </button>
          </div>
          <div className="flex justify-end">
            <button
              type="button"
              onClick={onClose}
              className="h-11 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover"
            >
              Done
            </button>
          </div>
        </div>
      ) : (
        <form onSubmit={(e) => void handleSubmit(e)} className="space-y-4">
          {error && (
            <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-[12px] text-err">
              {error}
            </div>
          )}

          <div>
            <label className="mb-1.5 block text-[11.5px] font-medium text-ink-2">Name</label>
            <input
              type="text"
              required
              autoFocus
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder="ci-runner"
              className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 text-[13px] text-ink placeholder-ink-3"
            />
          </div>

          <div>
            <label className="mb-1.5 block text-[11.5px] font-medium text-ink-2">Scopes</label>
            <div className="flex flex-wrap gap-1.5">
              {SCOPES.map((s) => {
                const disabled = Boolean(lockedBox && s === "admin");
                return <KeyChip key={s} label={s} on={scopes.includes(s)} disabled={disabled} onClick={() => toggleScope(s)} />;
              })}
            </div>
          </div>

          {grantsLogins && allProfiles.length > 0 && (
            <div>
              <div className="mb-1.5 text-[11.5px] font-medium text-ink-2">Credential profiles its boxes may use</div>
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

          <div className="grid grid-cols-2 gap-3">
            <div>
              <label className="mb-1.5 block text-[11.5px] font-medium text-ink-2">Boxes</label>
              <input
                type="text"
                disabled={Boolean(lockedBox)}
                value={boxesRaw}
                onChange={(e) => setBoxesRaw(e.target.value)}
                placeholder="all boxes"
                className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3 disabled:opacity-60"
              />
            </div>
            <div>
              <label className="mb-1.5 block text-[11.5px] font-medium text-ink-2">TTL (optional)</label>
              <input
                type="text"
                value={ttl}
                onChange={(e) => setTtl(e.target.value)}
                placeholder="720h"
                className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3"
              />
            </div>
          </div>

          <div className="flex justify-end gap-2 pt-2">
            <button
              type="button"
              onClick={onClose}
              className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink"
            >
              Cancel
            </button>
            <button
              type="submit"
              disabled={submitting || !name.trim() || scopes.length === 0}
              className="h-11 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45"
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
        <div className="space-y-4">
          {connectedWorker ? (
            <div className="flex items-center gap-2 rounded-[2px] border border-line-2 bg-surface-2 px-3.5 py-2.5 text-[12.5px] text-ok">
              <Check className="h-5 w-5" />
              <span>
                Machine <span className="font-mono font-medium">{connectedWorker.name}</span> connected (
                {connectedWorker.cpus} cores · {(connectedWorker.mem_mib / 1024).toFixed(0)} GB).
              </span>
            </div>
          ) : (
            <div className="flex items-center gap-2.5 rounded-[2px] border border-line-2 bg-surface-2 px-3.5 py-2.5 text-[12px] text-ink-2">
              <Spinner className="text-warn-dot" />
              <span>
                Waiting for <span className="font-mono text-ink">{result.name}</span> to dial{" "}
                <span className="font-mono text-ink">{result.lead}</span>...
              </span>
            </div>
          )}

          <div>
            <div className="mb-1.5 flex items-center justify-between text-[11.5px] font-medium text-ink-2">
              <span>Run on the new Linux host (if hutchd is installed)</span>
              <button
                type="button"
                onClick={() => void copyCmd("join", result.join_cmd)}
                className="inline-flex items-center gap-1 text-ink hover:underline"
              >
                {copiedKey === "join" ? <Check className="h-5 w-5 text-ok" /> : <Copy className="h-5 w-5" />}
                {copiedKey === "join" ? "Copied" : "Copy"}
              </button>
            </div>
            <pre className="overflow-x-auto rounded-[2px] border border-line-2 bg-bg p-2.5 font-mono text-[11.5px] text-ink">
              {result.join_cmd}
            </pre>
          </div>

          <div>
            <div className="mb-1.5 flex items-center justify-between text-[11.5px] font-medium text-ink-2">
              <span>Or full install + join from your laptop over SSH</span>
              <button
                type="button"
                onClick={() => void copyCmd("cli", result.cli_cmd)}
                className="inline-flex items-center gap-1 text-ink hover:underline"
              >
                {copiedKey === "cli" ? <Check className="h-5 w-5 text-ok" /> : <Copy className="h-5 w-5" />}
                {copiedKey === "cli" ? "Copied" : "Copy"}
              </button>
            </div>
            <pre className="overflow-x-auto rounded-[2px] border border-line-2 bg-bg p-2.5 font-mono text-[11.5px] text-ink">
              {result.cli_cmd}
            </pre>
          </div>

          <div className="flex justify-end">
            <button
              type="button"
              onClick={onClose}
              className="h-11 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover"
            >
              Done
            </button>
          </div>
        </div>
      ) : (
        <form onSubmit={(e) => void handleMint(e)} className="space-y-4">
          <p className="text-[12px] text-ink-2">
            Mint a one-time 15-minute enrollment token so another Linux host can join this fleet as a worker. Multi-machine fleets require an S3/R2 bucket (<span className="font-mono text-ink">hutch machine bucket</span>).
          </p>

          {error && (
            <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-[12px] text-err">
              {error}
            </div>
          )}

          <div>
            <label className="mb-1.5 block text-[11.5px] font-medium text-ink-2">Machine name</label>
            <input
              type="text"
              required
              autoFocus
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder="worker-02"
              className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink"
            />
          </div>

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div>
              <label className="mb-1.5 block text-[11.5px] font-medium text-ink-2">SSH host (optional)</label>
              <input
                type="text"
                value={sshHost}
                onChange={(e) => setSshHost(e.target.value)}
                placeholder="ubuntu@worker-02"
                className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3"
              />
            </div>
            <div>
              <label className="mb-1.5 block text-[11.5px] font-medium text-ink-2">Lead address (optional)</label>
              <input
                type="text"
                value={leadAddr}
                onChange={(e) => setLeadAddr(e.target.value)}
                placeholder="auto from browser host"
                className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3"
              />
            </div>
          </div>

          <div className="flex justify-end gap-2 pt-2">
            <button
              type="button"
              onClick={onClose}
              className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink"
            >
              Cancel
            </button>
            <button
              type="submit"
              disabled={submitting || !name.trim()}
              className="h-11 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45"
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
    ["g s", "Go to Snapshots"],
    ["g m", "Go to Machines"],
    ["g p", "Go to Projects"],
    ["g k", "Go to API Keys & MCP"],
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
      <div className="divide-y divide-line">
        {rows.map(([keys, desc]) => (
          <div key={keys} className="flex items-center justify-between py-2 text-[12.5px]">
            <span className="text-ink-2">{desc}</span>
            <kbd className="rounded-[2px] border border-line-2 bg-surface-2 px-2 py-0.5 font-mono text-[11.5px] text-ink">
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

  const button = "h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink";
  return (
    <ModalFrame
      title={`Make ${target.name} the lead`}
      footerHint={`POST /v1/workers/${target.id}/lead · CLI: hutch machine lead ${target.name}`}
      onClose={() => {
        if (!busy) onClose();
      }}
    >
      {phase.step === "confirm" && (
        <div className="space-y-4 text-[12.5px] text-ink-2">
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
              className="h-11 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover"
            >
              Make lead
            </button>
          </div>
        </div>
      )}
      {(busy || phase.step === "moving") && (
        <div role="status" className="space-y-3 text-[12.5px] text-ink-2">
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
        <div className="space-y-4 text-[12.5px] text-ink-2">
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
        <div className="space-y-3 text-[12.5px] text-ink-2">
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
          <div className="flex items-start gap-2.5 rounded-[2px] border border-err-line bg-err-bg px-3.5 py-3 text-[12px] text-err">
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

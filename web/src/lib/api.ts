import { createEnvironmentBody, environmentRepoURL, environmentURL, gitURL, recipeFileURL } from "./environments";
export type ThreadState = "working" | "waiting" | "exited" | "verifying";

/** A box's state as hutchd reports it (internal/api BoxState). Crashed: its VM
 * died, and the next report says what became of it. */
export type BoxState = "running" | "asleep" | "archived" | "failed" | "crashed";

export type EgressMode = "open" | "deny" | "allowlist";

/** How far an agent acts before asking you (internal/agents Autonomy). */
export type Autonomy = "full" | "ask";

export type InboundMode = "proxy" | "locked";

/** What a delete answers: pending says what is still to be freed, and when. */
interface Deleted {
  pending?: string;
}

export interface DeletePlan {
  goes: string[];
  lost: string[];
  blocked: string;
}

export interface Snapshot {
  name: string;
  /** The box it was saved from, which may be gone by now. */
  box?: string;
  environment?: string;
  created: string;
  size_bytes: number;
  vcpus: number;
  mem_mib: number;
  machine: string;
  in_bucket: boolean;
}

export interface Thread {
  box: string;
  n: number;
  title: string;
  agent?: string;
  state?: ThreadState;
  unread?: boolean;
  created?: string;
  /** Where it started, when the box reports it. */
  dir?: string;
}

export interface Box {
  id: string;
  uid?: string;
  profile?: string;
  /** The GitHub account it uses: its environment's, or without an environment the one chosen for it, else the main one. */
  github?: string;
  state: BoxState;
  /** In the answer that made the box: what its environment asks for and it didn't get. */
  withheld?: ConfigSetting[];
  /** What failed or was skipped when it was set up; it stays until the box is removed. */
  warnings?: string[];
  /** Whether it has a desktop to open. */
  desktop?: boolean;
  /** Someone has it open, or it had input just now. */
  desktop_in_use?: boolean;
  /** Set while it is being created: in "setup" only delete works; in "on_create" terminals, files, ports and commands do too. */
  creating?: "setup" | "on_create";
  machine?: string;
  worker?: string;
  image?: string;
  environment?: string;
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
  expires?: string;
  /** "on" while it's kept awake until turned off, else the time until which it is. */
  keep_awake?: string;
  /** Why a box that's kept awake was put to sleep all the same. */
  asleep_why?: string;
  egress?: EgressMode;
  domains?: string[];
  inbound?: InboundMode;
  threads?: Thread[];
  config_version?: number;
}

export interface SizeFit {
  cpu: number;
  memory: string;
  current?: boolean;
  fits: Record<string, number>;
  caps?: string[];
}

interface LoadAvg {
  load1: number;
  load5: number;
  load15: number;
}

interface MemoryPressure {
  some_avg10: number;
  full_avg10: number;
}

export interface WorkerDisk {
  free?: number;
  total?: number;
  used?: number;
  used_pct?: number;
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
  /** Removed (`hutch machine rm`); its boxes restore elsewhere. Not a live machine. */
  lead?: boolean;
  ssh?: string;
  draining?: boolean;
  disk?: WorkerDisk;
  load?: LoadAvg;
  mem_pressure?: MemoryPressure;
}

/** POST /v1/workers/{id}/lead: the machine that leads now, and where the console is served next. */
export interface LeadHandover {
  id: string;
  name: string;
  address: string;
  /** The same URL over the tailnet node, which moves with the lead; else the new lead's api.listen; empty when it has none. */
  console_url: string;
}

export interface WorkerMetricSample {
  at: string;
  load?: LoadAvg;
  mem_pressure?: MemoryPressure;
  mem_total_mib?: number;
  mem_used_mib?: number;
  disk?: WorkerDisk;
}

interface WorkerMetricsResponse {
  worker_id: string;
  samples: WorkerMetricSample[];
}

interface MachineThresholdEvent {
  worker_id: string;
  machine: string;
  resource: string;
  state: string;
  value: number;
  threshold: number;
  detail: string;
}

interface EnvironmentPeaks {
  mem_mib?: number;
  cpus?: number;
  of_vcpus?: number;
  of_mib?: number;
  at?: string;
}

export interface EnvironmentRepo {
  repo: string;
  /** Under /workspace; "." is /workspace itself. */
  path: string;
  ref?: string | undefined;
}

/** The repository checked out at /workspace, "" without one. */
export function rootRepo(e: { repos: EnvironmentRepo[] }): string {
  return e.repos.find((r) => r.path === ".")?.repo ?? "";
}

export interface CreateEnvironment {
  name?: string | undefined;
  slug?: string | undefined;
  repos?: EnvironmentRepo[] | undefined;
  recipe?: Record<string, string> | undefined;
  isolated?: boolean | undefined;
  profile?: string | undefined;
  github?: string | undefined;
  mode?: "register" | "template_box" | "publish" | undefined;
  ref?: string | undefined;
  refs?: Record<string, string> | undefined;
  vcpus?: number | undefined;
  mem_mib?: number | undefined;
  disk_gb?: number | undefined;
  image?: string | undefined;
}

export interface Environment {
  id: string;
  slug: string;
  name?: string;
  repos: EnvironmentRepo[];
  config_version: number;
  isolated?: boolean;
  peaks?: EnvironmentPeaks;
  /** The template version new boxes start from, 0 before one is published. */
  version_in_use?: number;
  commit_in_use?: string;
  versions_count?: number;
  template_box?: string;
  template_box_state?: string;
  secrets_count?: number;
  active_boxes?: number;
  template_stale?: boolean;
  /** How many boxes were set up with older config. */
  outdated_boxes?: number;
  /** The credential profile set on it; empty takes the default. */
  profile?: string;
  /** The profile that comes to, which its boxes take, and where it's from. */
  box_profile?: string;
  profile_from?: "environment" | "default";
  /** The GitHub account its boxes use; empty is none. */
  github?: string;
  /** How that account was chosen, when the environment was just added. */
  github_note?: string;
}

export interface EnvironmentTemplate {
  environment: string;
  version: number;
  /** The commit of each repository it was built from, by path. */
  commits?: Record<string, string>;
  box: string;
  vcpus: number;
  mem_mib: number;
  created: string;
  secrets?: string;
  image?: string;
  recipe_digest?: string;
  recipe_revision?: number;
  config_version?: number;
  /** New boxes start from it. */
  in_use?: boolean;
}

export interface EnvironmentSecretFile {
  path: string;
  mode?: number;
}

export interface EnvironmentDetail {
  environment: Environment;
  templates: EnvironmentTemplate[];
  recipe_digest?: string;
  version_in_use?: number;
  template_box?: Box;
  secrets_files: EnvironmentSecretFile[];
  secrets_digest?: string;
  active_boxes: Box[];
  template_stale?: boolean;
  stale_reasons?: string[];
  outdated_boxes?: string[];
}

interface EnvironmentRecipe {
  /** The newest revision, 0 before anything was saved. */
  revision: number;
  files: string[];
}

export interface RecipeRevision {
  revision: number;
  /** What made it, such as an edit or an import. */
  note: string;
  files: string[];
  created: string;
}

/** A recipe file; an empty sha is one that isn't there. */
export interface EnvironmentRecipeFile {
  path: string;
  revision: number;
  text: string;
  sha: string;
  binary?: boolean;
}

/** Where to import recipe files from: a GitHub repository's .hutch/, or the template box. */
export type RecipeImportSource = { repo: string; ref?: string | undefined } | { template_box: true };

export interface RecipeImport {
  revision: number;
  files: { path: string; size: number; status: "new" | "changed" | "same" }[];
}

export interface AppliedConfig {
  config_version: number;
  applied: { box: string; changes: string[]; error?: string }[];
  needs_rebuild?: string[];
}

export interface DoctorCheck {
  area?: string;
  name: string;
  status: "ok" | "warn" | "fail";
  detail?: string;
  fix?: string;
}

export interface DoctorResult {
  version: string;
  checks: DoctorCheck[];
}

export type TailnetState =
  | "off"
  | "starting"
  | "needs_login"
  | "needs_machine_auth"
  | "running"
  | "stopped"
  | "error";

/** The lead's embedded Tailscale node (GET /v1/tailnet). Never carries the auth key. */
export interface TailnetStatus {
  state: TailnetState;
  hostname?: string;
  dns_name?: string;
  ips?: string[];
  url?: string;
  auth_url?: string;
  control_url?: string;
  auth_key_stored: boolean;
  error?: string;
}

export interface GitHubRepo {
  id: string;
  full_name: string;
  name: string;
  owner: string;
  private: boolean;
  description?: string;
  default_branch?: string;
  language?: string;
  pushed_at?: string;
  registered: boolean;
  used_by?: string[];
  /** The GitHub account that lists it; a repository two can see is there twice. */
  account: string;
  /** Whether that account can push to it, not only read it. */
  can_push: boolean;
}

/** A GitHub account hutchd is signed in to, apart from credential profiles. */
export interface GitHubAccount {
  login: string;
  main?: boolean;
  git_name: string;
  git_email: string;
  created: string;
  updated: string;
}

/** A sign-in's account, and the environments without one that it linked. */
export interface EnvironmentGitHubAccount {
  login: string;
  main?: boolean;
  /** none: it can't see the repository; unknown: GitHub couldn't be asked. */
  access: "push" | "read" | "none" | "unknown";
  /** For none, those it can't see; for read, those it can't push to. */
  repos?: string[];
}

interface GitHubSignIn extends GitHubAccount {
  linked: string[];
}

interface GitHubReposResponse {
  connected: boolean;
  repos: GitHubRepo[];
  error?: string;
}

interface UpgradeSkipped {
  id: string;
  name: string;
  reason: string;
}

interface UpgradeResult {
  version: string;
  upgraded: string[];
  skipped?: UpgradeSkipped[];
  lead_restarting: boolean;
}

interface UpgradeEvent {
  operation?: string;
  version: string;
  machine?: string;
  worker_id?: string;
  status: string;
  detail?: string;
}

export interface OpStreamEvent {
  type: "operation" | "log" | "done" | "error";
  /** The operation's ID, on the first event (type operation). */
  id?: string;
  stream?: "stdout" | "stderr";
  text?: string;
  /** When it was printed, by hutchd's clock; on the first event, the time there now. */
  at?: string;
  error?: string;
  environment?: Environment;
  box?: Box;
  template?: EnvironmentTemplate;
  commit?: string;
  /** The repository added to a box, and where it is. */
  repo?: EnvironmentRepo;
  /** Why the agent in a new template box didn't start. */
  thread_error?: string;
  checks?: DoctorResult;
  result?: { from: string; to: string; kind: string };
  upgrade?: UpgradeResult;
}

type OperationState = "running" | "done" | "failed" | "canceled" | "interrupted";

/** A long box operation hutchd runs on its own; GET /v1/operations/{id}. */
export interface OperationInfo {
  id: string;
  kind: string;
  box?: string;
  environment?: string;
  state: OperationState;
  waiting?: string;
  progress?: string;
  started: string;
  ended?: string;
  error?: string;
  /** What the endpoint that started it answered with, once it is done. */
  result?: Omit<OpStreamEvent, "type">;
}

export interface CreateThreadOptions {
  agent?: string | undefined;
  cmd?: string | undefined;
  model?: string | undefined;
  reasoning_effort?: string | undefined;
  provider?: string | undefined;
  prompt?: string | undefined;
  rows?: number | undefined;
  cols?: number | undefined;
}

export interface CreateBoxRequest {
  id?: string | undefined;
  environment?: string | undefined;
  image?: string | undefined;
  from?: string | undefined;
  work_from?: string | undefined;
  /** The branch of work_from's worktree to copy instead of its main checkout. */
  from_worktree?: string | undefined;
  branch?: string | undefined;
  worker?: string | undefined;
  vcpus?: number | undefined;
  mem_mib?: number | undefined;
  egress?: EgressMode | undefined;
  domains?: string[] | undefined;
  ttl?: string | undefined;
  profile?: string | undefined;
  /** For a box without an environment, or "none"; unset is the main account. */
  github?: string | undefined;
  /** The logins it's granted; unset takes what it gets on its own. */
  credentials?: string[] | undefined;
  thread?: CreateThreadOptions | undefined;
}

export interface CreatedBox extends Box {
  thread?: Thread;
  thread_error?: string;
}

export interface RunOnceResult {
  box: string;
  exit_code: number;
  stdout: string;
  stderr: string;
  timed_out: boolean;
  warnings?: string[];
}

export interface BatchedBox {
  name: string;
  box?: Box;
  thread_error?: string;
  error?: string;
}

export interface BoxPlan {
  default_agent?: string;
  withheld?: ConfigSetting[];
  template: string;
  size: string;
  worker?: string;
  why: string;
  class?: string;
  warnings?: string[];
  environment: string;
  branch?: string;
  agent?: string;
  cmd?: string;
  model?: string;
  reasoning_effort?: string;
  provider?: string;
  autonomy?: Autonomy;
  logins: string[];
  inbound?: InboundMode | undefined;
  profile?: string;
  github?: string;
  egress: EgressMode;
  domains?: string[];
}

export interface ExecResult {
  exit_code: number;
  stdout: string;
  stderr: string;
  timed_out: boolean;
}

/** A detached command: its output is bounded (1 MiB per stream) and kept in hutchd's memory. */
interface ExecBody {
  command: string;
  dir?: string | undefined;
  user?: string | undefined;
  env?: Record<string, string> | undefined;
  /** Seconds; the server's default is 300 and its maximum 3600. */
  timeout?: number | undefined;
}

export interface DetachedCommand {
  id: string;
  box: string;
  status: "running" | "exited" | "timed_out" | "failed";
  exit_code: number;
  stdout: string;
  stderr: string;
  truncated: boolean;
  error?: string;
}

interface PRResult {
  url?: string;
  exit_code: number;
  stdout: string;
  stderr: string;
}

export interface WorkspaceEntry {
  name: string;
  path: string;
  type: "file" | "dir" | "symlink" | "other";
  target?: "file" | "dir" | "broken" | "other";
  size: number;
  modified?: number;
}

interface WorkspaceListing {
  path: string;
  entries: WorkspaceEntry[];
  truncated?: boolean;
}

export interface WorkspaceFile {
  path: string;
  size: number;
  mode?: string;
  revision?: string;
  binary?: boolean;
  too_large?: boolean;
  content: string;
}

/** A file's size and revision without its content (what the editor polls). */
interface WorkspaceStat {
  path: string;
  size: number;
  revision?: string;
  too_large?: boolean;
}

export interface GitFile {
  path: string;
  orig_path?: string;
  index: string;
  worktree: string;
  kind: "changed" | "renamed" | "untracked" | "conflict";
}

export interface GitStatus {
  operation?: "merge" | "rebase" | "cherry-pick" | "revert" | "";
  head_unpushed?: boolean;
  head_subject?: string;
  base_ahead: number;
  base_behind: number;
  branch?: string;
  detached?: boolean;
  unborn?: boolean;
  commit?: string;
  upstream?: string;
  ahead: number;
  behind: number;
  base?: string;
  files: GitFile[];
  truncated?: boolean;
  repos?: string[];
}

export interface GitBranch {
  remote?: boolean;
  name: string;
  upstream?: string;
  track?: string;
  /** The absolute folder of the checkout that has it checked out. */
  worktree?: string;
}

export interface GitWorktree {
  /** Relative to /workspace; "" for the main checkout. */
  path: string;
  abs: string;
  main?: boolean;
  /** Outside /workspace: listed, not opened here. */
  outside?: boolean;
  branch?: string;
  head?: string;
  detached?: boolean;
  locked?: boolean;
  prunable?: boolean;
  /** Changed and untracked files; -1 when the folder is missing. */
  changes: number;
}

/** A box's checkout for the Git routes: its id (the main checkout), or a
 * worktree or another repository in it. */
export type GitRepo = string | { box: string; wt?: string | undefined; repo?: string | undefined };


export interface GitCommit {
  sha: string;
  short: string;
  author: string;
  email: string;
  time: number;
  refs?: string[];
  subject: string;
  unpushed?: boolean;
}

export interface GitCommitDetail {
  sha: string;
  author: string;
  email: string;
  time: number;
  parents: string[];
  message: string;
  diff: string;
  truncated?: boolean;
}

export interface GitBlame {
  path: string;
  lines: Array<{ sha: string; line: number; text: string }>;
  commits: Record<string, { author: string; time: number; summary: string }>;
}

export interface GitStash {
  index: number;
  message: string;
  time: number;
}

export type GitAction =
  | "stage"
  | "unstage"
  | "discard"
  | "commit"
  | "branch"
  | "switch"
  | "fetch"
  | "pull"
  | "push"
  | "update"
  | "continue"
  | "abort"
  | "resolve"
  | "undo-commit"
  | "amend"
  | "delete-branch"
  | "rename-branch"
  | "checkout-remote"
  | "stash"
  | "stash-pop"
  | "stash-apply"
  | "stash-drop"
  | "revert"
  | "cherry-pick";

interface GitActionBody {
  paths?: string[] | undefined;
  all?: boolean | undefined;
  message?: string | undefined;
  branch?: string | undefined;
  to?: string | undefined;
  strategy?: "merge" | "rebase" | undefined;
  commit?: string | undefined;
  side?: "ours" | "theirs" | undefined;
  force?: boolean | undefined;
  index?: number | undefined;
}

export interface PullRequestStatus {
  number: number;
  url: string;
  state: "OPEN" | "CLOSED" | "MERGED";
  title: string;
  draft?: boolean;
  base: string;
  review?: string;
  checks: { passed: number; failed: number; pending: number; failing?: string[] };
}

export interface GCResult {
  pruned: number;
  pruned_bytes: number;
  deleted: number;
  bytes: number;
}

export interface BucketInfo {
  configured: boolean;
  name?: string;
  provider?: string;
  endpoint?: string;
  region?: string;
  versioning?: "enabled" | "suspended" | "off" | "unknown";
  object_lock: boolean;
  last_upload?: string;
  healthy: boolean;
  warning?: string;
  backups?: {
    boxes: BackupCount;
    snapshots: BackupCount;
    template_versions: BackupCount;
  };
  /** How many only the bucket left behind still has a backup of. */
  keep_old?: number;
  /** The bucket was just changed or disconnected, and hutchd has yet to restart. */
  restarting?: boolean;
}

export interface BucketBlocker {
  kind: string;
  name: string;
  reason: string;
}

export interface BackupCount {
  total: number;
  backed_up: number;
}

export interface BoxPort {
  port: number;
  loopback?: boolean;
}

interface BoxStatus {
  id?: string;
  state?: string;
  ports?: BoxPort[];
  threads?: Thread[];
}

export interface BoxNetwork {
  id: string;
  egress: EgressMode;
  domains: string[];
  inbound: InboundMode;
  source?: Record<string, string>;
  logins_hosts?: string[];
  applied: "live" | "on_wake";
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

export interface ConfigSetting {
  key: string;
  value: unknown;
  display: string;
  layer: string;
  source?: string;
  withheld?: unknown;
  /** Set by config explain. */
  schema?: ConfigKey;
}

/** What the schema says of a setting. */
export interface ConfigKey {
  doc: string;
  type: "string" | "bool" | "int" | "float" | "enum" | "list" | "duration" | "size" | "percent" | "cron";
  enum?: string[];
  min?: string;
  max?: string;
  default?: unknown;
  layers: string[];
  section: string;
  per_machine?: boolean;
  internal?: boolean;
  restart?: boolean;
}

export interface ConfigExplainResult {
  environment?: string;
  machine?: string;
  settings: ConfigSetting[];
}

interface IdentityJWK {
  kty: string;
  crv: string;
  alg: string;
  use: string;
  kid: string;
  x: string;
}

export interface PublicIdentity {
  issuer: string;
  keys: IdentityJWK[];
}

export interface AuthEntry {
  name: string;
  adapter?: string;
  profile?: string;
  kind?: string;
  active?: boolean;
  health: string;
  protocol?: string;
  env?: string;
  base_url?: string;
  hosts?: string[];
  expires_at?: string;
  updated?: string;
  detail?: string;
  account?: string;
  linked?: string[];
}

interface MCPOAuthSignIn {
  name: string;
  profile: string;
  endpoint_url: string;
  resource_url: string;
  hosts: string[];
  health: string;
  expires_at?: string;
  updated?: string;
  scope?: string;
}

export interface MCPOAuthStart {
  session_id: string;
  name: string;
  profile: string;
  resource_url: string;
  authorize_url: string;
  redirect_uri: string;
  expires_at: string;
}

export interface SharedMCPServer {
  name: string;
  profile: string;
  grant: string;
  transport: "http" | "sse" | "stdio";
  url?: string;
  command?: string;
  args?: string[];
  header_names?: string[];
  env_names?: string[];
  key_hosts?: string[];
  key_headers?: string[];
  environment?: string;
  sign_in?: MCPOAuthSignIn;
  created?: string;
  updated?: string;
}

export interface FoundMCPServer {
  name: string;
  agent: string;
  file: string;
  transport: "http" | "sse" | "stdio";
  url?: string;
  command?: string;
  args?: string[];
  header_names?: string[];
  env_names?: string[];
  oauth?: boolean;
  added?: boolean;
}

interface SharedMCPPutBody {
  profile?: string;
  transport?: "http" | "sse" | "stdio";
  url?: string;
  command?: string;
  args?: string[];
  headers?: Record<string, string>;
  env?: Record<string, string>;
  key_hosts?: string[];
  key_headers?: string[];
  environment?: string;
}

export interface Provider {
  name: string; label?: string; custom?: boolean; key_set: boolean; key_hint?: string; keys?: Array<{ hint: string; active: boolean }>; key_url?: string;
  base_url?: string; protocol?: string; key_env?: string; hosts?: string[];
  sign_ins: Array<{ account?: string; agents: string[]; active: boolean; health: string }>;
  agents: Array<{ name: string; native: boolean; credentials?: string[] }>;
  default_for: string[];
}

/** What to seal on hutchd. The key goes in and never comes back out. */
interface AuthSetBody {
  name: string;
  /** The credential profile to seal it in; empty is the default. */
  profile?: string | undefined;
  api_key: string;
  base_url?: string | undefined;
  protocol?: "anthropic" | "openai" | "http" | undefined;
  header?: string | undefined;
  env?: string | undefined;
}

/** An adapter the OAuth wizard can log in; flow is unset when it needs the OAuth settings filled in. */
export interface OAuthStart {
  session_id: string;
  flow: "device" | "pkce";
  user_code?: string;
  verification_uri?: string;
  verification_uri_complete?: string;
  authorize_url?: string;
  expires_at: string;
}

interface OAuthStatus {
  state: "pending" | "done" | "error";
  entry?: AuthEntry;
  error?: string;
  expires_at?: string;
}

/** The user layer: what every new box gets from hutchd. Sealed values never come back. */
export interface UserLayerView {
  version: number;
  git_name: string;
  git_email: string;
  user_setup: string;
  adapters: UserLayerAdapter[];
}

export interface UserLayerAdapter {
  name: string;
  display_name?: string;
  display_order?: number;
  agent: boolean;
  sources: string[];
  files: Array<{ path: string; size: number; kind: "file" | "mcp" | "gateway"; binary?: boolean }>;
  mcp?: {
    file: string;
    key: string;
    secret_fields: string[];
    fields: { url?: string; headers?: string; bearer_env?: string; enabled?: string; type?: string };
    servers: Array<{ name: string; config: Record<string, unknown>; sealed?: string[] }>;
  };
}

interface UserLayerFile {
  path: string;
  kind: "file" | "mcp" | "gateway";
  content: string;
  /** Gateway fields hutchd holds sealed for this file. */
  sealed?: string[];
}

/** A named set of logins, API keys and providers; a box takes exactly one. */
export interface CredentialProfile {
  name: string;
  default?: boolean;
  default_agent?: string;
  models?: Record<string, string>;
  created: string;
}

/** A change to a profile: fields left out stay; "" clears one, and a model's or effort's "" removes it. */
interface CredentialProfileUpdate {
  rename?: string | undefined;
  default_agent?: string | undefined;
  models?: Record<string, string> | undefined;
  reasoning_efforts?: Record<string, string> | undefined;
}

export interface ModelEntry {
  id: string;
  agents: string[];
  /** The levels each agent takes it at; none means unknown. */
  reasoning_efforts?: Record<string, string[]>;
}

export interface ModelList {
  name: string;
  kind: "oauth" | "api_key" | "provider" | "agent";
  protocol?: string;
  agents: string[];
  source: "agent" | "catalog" | "provider" | "adapter";
  note?: string;
  models: ModelEntry[];
}

export interface ModelProvider {
  name: string;
  label?: string;
  models: ModelEntry[] | null;
}

export interface AgentInfo {
  name: string;
  builtin: boolean;
  authenticated?: boolean;
  hosts?: string[];
  sync_paths?: string[];
  threads: number;
  /** The credential profile's model for it when a thread or run gives none. */
  default_model?: string;
  /** Its reasoning effort, likewise. */
  default_effort?: string;
  /** The credential profile's default agent, which runs when none is given. */
  default?: boolean;
  display_name?: string;
  display_order?: number;
  providers?: Record<string, string[]>;
  protocols: string[];
  default_provider?: string;
  credential?: { provider?: string; credential?: "sign-in" | "key"; account?: string; protocol?: string };
}

export interface APIToken {
  id: string;
  name: string;
  scopes: string[];
  boxes?: string[];
  environment?: string;
  /** Credential profiles whose logins it may give boxes: absent is all of them, and empty none. */
  profiles?: string[];
  session?: boolean;
  created: string;
  expires?: string;
  last_used?: string;
}

export interface PortShare {
  id: string;
  box: string;
  port: number;
  /** The lead's port the link is on. */
  machine_port: number;
  /** Why the link doesn't open now. */
  problem?: string;
  created: string;
  expires: string;
  last_used?: string;
}

export interface Webhook {
  id: string;
  url: string;
  events: string[];
  created: string;
  last_at?: string;
  last_status?: number;
  last_error?: string;
}

export const WEBHOOK_EVENTS = ["created", "asleep", "awake", "removed", "failed", "attention", "finished"];

export interface NotifyTestResult {
  ok: boolean;
  command: boolean;
  exit_code: number;
  stdout: string;
  stderr: string;
  error?: string;
  push: NotifyPushResult;
}

interface NotifyPushResult {
  devices: number;
  sent: number;
  /** Devices dropped because their subscription expired. */
  dropped: number;
  errors?: string[];
}

/** A browser subscribed to Web Push; its keys and endpoint are never returned. */
export interface PushDevice {
  id: string;
  name: string;
  service: string;
  created: string;
  last_at?: string;
  last_error?: string;
}

interface PushInfo {
  /** The VAPID public key, base64url: pushManager.subscribe's applicationServerKey. */
  public_key: string;
  devices: PushDevice[];
}

export interface BrowserSession {
  id: string;
  user_agent: string;
  address: string;
  created: string;
  last_used?: string;
  expires: string;
  current?: boolean;
}

/** Who Tailscale says is calling, when api.tailscale_allow checked it. */
export interface TailscaleIdentity {
  /** Empty for a tagged node, which belongs to no user. */
  login?: string;
  node: string;
  tags?: string[];
}

export interface SessionInfo {
  authenticated: boolean;
  token?: APIToken;
  preview_listen?: string;
  /** How the request signed in: tailscale is a caller api.tailscale_allow lets in with no token or cookie. */
  auth_method?: "token" | "session" | "tailscale";
  tailscale?: TailscaleIdentity;
}

export type SSEEvent =
  | { type: "box"; box: Box }
  | { type: "box_removed"; id: string }
  | { type: "thread"; thread: Thread }
  | { type: "thread_removed"; id: string; n: number }
  | { type: "worker"; worker: Worker }
  | { type: "worker_removed"; id: string }
  /** An agent wants you; never part of the state. */
  | { type: "alert"; thread: Thread }
  /** Machine-upgrade progress or skipped machine. */
  | { type: "upgrade"; upgrade: UpgradeEvent }
  /** Machine crossed or recovered from a memory pressure or disk threshold. */
  | { type: "machine_threshold"; machine_threshold: MachineThresholdEvent }
  /** A long operation started or ended. */
  | { type: "operation"; operation: OperationInfo }
  /** The current state has been sent. */
  | { type: "synced" };

/** parseSSE is an event from hutchd's JSON, or null for one this console
 * doesn't know or that lacks what its kind carries. */
function parseSSE(data: string): SSEEvent | null {
  const ev = JSON.parse(data) as Record<string, unknown> & { type?: unknown };
  const has = (k: string) => typeof ev[k] === "object" && ev[k] !== null;
  const id = typeof ev.id === "string" && ev.id !== "";
  switch (ev.type) {
    case "box":
      return has("box") ? (ev as SSEEvent) : null;
    case "thread":
    case "alert":
      return has("thread") ? (ev as SSEEvent) : null;
    case "worker":
      return has("worker") ? (ev as SSEEvent) : null;
    case "upgrade":
      return has("upgrade") ? (ev as SSEEvent) : null;
    case "machine_threshold":
      return has("machine_threshold") ? (ev as SSEEvent) : null;
    case "operation":
      return has("operation") ? (ev as SSEEvent) : null;
    case "box_removed":
    case "worker_removed":
      return id ? (ev as SSEEvent) : null;
    case "thread_removed":
      return id && typeof ev.n === "number" ? (ev as SSEEvent) : null;
    case "synced":
      return { type: "synced" };
    default:
      return null;
  }
}

export interface HeadlessEvent {
  type: string;
  session_id?: string;
  text?: string;
  /** Only a prompt's. */
  attachments?: string[] | undefined;
  tool_name?: string;
  tool_id?: string;
  tool_input?: unknown;
  tool_output?: string;
  is_error?: boolean;
  exit_code?: number;
  error?: string;
  usage?: {
    input_tokens?: number;
    output_tokens?: number;
    cache_read?: number;
    cost_usd?: number;
  };
}

/** A headless agent run as hutchd keeps it. */
export interface Run {
  id: string;
  box: string;
  /** The run that began the conversation this one continues, or itself. */
  conversation: string;
  agent: string;
  session_id?: string;
  prompt: string;
  /** Paths in the box. */
  attachments?: string[];
  state: "running" | "done" | "failed" | "stopped";
  exit_code?: number;
  error?: string;
  started: string;
  ended?: string;
  truncated?: boolean;
  /** Only when one is read. */
  events?: HeadlessEvent[];
}

const runsURL = (boxId: string, kind = "runs", id = "") => `/v1/boxes/${encodeURIComponent(boxId)}/${kind}${id && `/${encodeURIComponent(id)}`}`;

/** The message to show for a caught error: its own, or fallback. */
export function errText(err: unknown, fallback?: string): string {
  return err instanceof Error ? err.message : (fallback ?? String(err));
}

export class APIError extends Error {
  constructor(
    message: string,
    public status: number,
    public code?: string,
    public deletePlan?: DeletePlan,
    /** What's in the way of changing or disconnecting the bucket. */
    public blockers?: BucketBlocker[],
  ) {
    super(message);
  }
}

// Called when a refusal or a lost connection hints that this browser's access
// ended; only GET /v1/session says whether it did.
let doubtAccess = () => {};
export function onAccessDoubt(listener: () => void): () => void {
  doubtAccess = listener;
  return () => {
    doubtAccess = () => {};
  };
}
export function accessDoubted() {
  doubtAccess();
}

/** The error a failed response carries: hutchd's {"error", "code"}, or its text. */
function apiError(resp: Response, text: string): APIError {
  // A proxy's HTML error page is no message.
  let msg = text && !text.trimStart().startsWith("<") ? text.trim() : `${resp.status} ${resp.statusText}`;
  let code: string | undefined;
  let deletePlan: DeletePlan | undefined;
  let blockers: BucketBlocker[] | undefined;
  try {
    const obj = JSON.parse(text) as { error?: string; code?: string; blockers?: BucketBlocker[] } & Partial<DeletePlan>;
    if (resp.status === 409 && Array.isArray(obj.goes) && Array.isArray(obj.lost) && typeof obj.blocked === "string") {
      deletePlan = { goes: obj.goes, lost: obj.lost, blocked: obj.blocked };
      msg = obj.blocked || obj.lost.join(" ");
    }
    if (obj.error) msg = obj.error;
    code = obj.code;
    blockers = obj.blockers;
  } catch {
    // not JSON: the text is the message
  }
  if ((resp.status === 401 || code?.startsWith("tailscale_")) && !resp.url.endsWith("/v1/session")) accessDoubted();
  return new APIError(msg, resp.status, code, deletePlan, blockers);
}

async function readOpStream(resp: Response, onEvent: (ev: OpStreamEvent) => void): Promise<OpStreamEvent | null> {
  if (!resp.ok || !resp.body) throw apiError(resp, await resp.text());
  const reader = resp.body.getReader();
  const decoder = new TextDecoder();
  let buf = "";
  let terminal: OpStreamEvent | null = null;
  for (;;) {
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
          const ev = JSON.parse(dataLines.join("\n")) as OpStreamEvent;
          if (ev.type === "done" || ev.type === "error") {
            terminal = ev;
          }
          onEvent(ev);
        } catch {
          // Ignore malformed SSE event.
        }
      }
    }
  }
  return terminal;
}

class HutchAPI {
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
    if (!resp.ok) throw apiError(resp, text);
    if (!text) return null as T;
    try {
      return JSON.parse(text) as T;
    } catch {
      return text as T;
    }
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
  createBox(body: CreateBoxRequest) {
    return this.request<CreatedBox>("/v1/boxes", { method: "POST", body: JSON.stringify(body) });
  }
  createBoxes(body: CreateBoxRequest & { count: number }) {
    return this.request<{ boxes: BatchedBox[] }>("/v1/boxes/batch", { method: "POST", body: JSON.stringify(body) });
  }
  planBox(body: CreateBoxRequest) {
    return this.request<BoxPlan>("/v1/boxes", { method: "POST", body: JSON.stringify({ ...body, dry_run: true }) });
  }
  /** Runs a command in a new box that is removed when it ends, or when signal gives the call up. */
  runOnce(body: { command: string; image: string }, signal: AbortSignal) {
    return this.request<RunOnceResult>("/v1/run", { method: "POST", body: JSON.stringify(body), signal });
  }
  wakeBox(id: string) {
    return this.request<Box>(`/v1/boxes/${encodeURIComponent(id)}/wake`, { method: "POST" });
  }
  sleepBox(id: string) {
    return this.request<Box>(`/v1/boxes/${encodeURIComponent(id)}/sleep`, { method: "POST" });
  }
  previewDelete(path: string) {
    return this.request<DeletePlan>(`${path}?dry_run=true`, { method: "DELETE" });
  }
  /** Deletes what path names. agreed is the loss someone said yes to: any other is refused. */
  async delete(path: string, agreed: string[]) {
    try {
      return await this.request<Deleted>(path, { method: "DELETE" });
    } catch (err) {
      const plan = err instanceof APIError ? err.deletePlan : undefined;
      if (!plan || plan.blocked || plan.lost.join("\n") !== agreed.join("\n")) throw err;
      return this.request<Deleted>(`${path}?force=true`, { method: "DELETE" });
    }
  }
  listSnapshots() {
    return this.request<Snapshot[]>("/v1/snapshots");
  }
  saveSnapshot(box: string, name: string) {
    return this.request<Snapshot>("/v1/snapshots", { method: "POST", body: JSON.stringify({ box, name }) });
  }
  forkBox(
    id: string,
    body: {
      name?: string | undefined;
      branch?: string | undefined;
      worker?: string | undefined;
      vcpus?: number | undefined;
      mem_mib?: number | undefined;
      profile?: string | undefined;
      ttl?: string | undefined;
    },
  ) {
    return this.request<Box>(`/v1/boxes/${encodeURIComponent(id)}/fork`, {
      method: "POST",
      body: JSON.stringify(body),
    });
  }

  getNetwork(id: string) {
    return this.request<BoxNetwork>(`/v1/boxes/${encodeURIComponent(id)}/network`);
  }
  /** github is an account or "none". */
  patchBox(id: string, body: { ttl?: string | undefined; keep_awake?: string | undefined; github?: string | undefined }) {
    // wake: keeping a sleeping box awake is asking for it to run. Nothing else here wakes one.
    return this.request<Box>(`/v1/boxes/${encodeURIComponent(id)}?wake=1`, { method: "PATCH", body: JSON.stringify(body) });
  }

  patchNetwork(id: string, body: { egress?: EgressMode | undefined; domains?: string[] | undefined; inbound?: InboundMode | undefined }) {
    return this.request<BoxNetwork>(`/v1/boxes/${encodeURIComponent(id)}/network`, {
      method: "PATCH",
      body: JSON.stringify(body),
    });
  }

  createThread(boxId: string, body: { agent?: string | undefined; cmd?: string | undefined; prompt?: string | undefined; rows?: number | undefined; cols?: number | undefined; dir?: string | undefined }) {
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

  /** Starts an exited agent thread again in its own session (hutch attach does this first). */
  resumeThread(boxId: string, n: number) {
    return this.request<{ resumed: boolean }>(`/v1/boxes/${encodeURIComponent(boxId)}/threads/${n}/resume`, {
      method: "POST",
    });
  }
  /** Restarts a running agent on its conversation picker, waking the box; n is the new thread that replaces its own. */
  restartThread(boxId: string, n: number) {
    return this.request<{ n: number }>(
      `/v1/boxes/${encodeURIComponent(boxId)}/threads/${n}/resume?restart=1&wake=1`,
      { method: "POST" },
    );
  }
  /** Moves a box to another credential profile; restart is the threads whose agents hold the login they started with. */
  setBoxProfile(boxId: string, profile: string) {
    return this.request<{ profile: string; asleep?: boolean; restart: Thread[] }>(
      `/v1/boxes/${encodeURIComponent(boxId)}/profile`,
      { method: "PUT", body: JSON.stringify({ profile }) },
    );
  }
  execBox(boxId: string, body: ExecBody, wake = false) {
    return this.request<ExecResult>(`/v1/boxes/${encodeURIComponent(boxId)}/exec${wake ? "?wake=1" : ""}`, {
      method: "POST",
      body: JSON.stringify(body),
    });
  }
  /** Starts a command that keeps running after the request returns. */
  detachBox(boxId: string, body: ExecBody, wake = false) {
    return this.request<DetachedCommand>(`/v1/boxes/${encodeURIComponent(boxId)}/exec${wake ? "?wake=1" : ""}`, {
      method: "POST",
      body: JSON.stringify({ ...body, detach: true }),
    });
  }
  getCommand(boxId: string, id: string) {
    return this.request<DetachedCommand>(`/v1/boxes/${encodeURIComponent(boxId)}/commands/${encodeURIComponent(id)}`);
  }
  /** Clones a repository into a running box; path and ref are hutchd's to choose when left out. */
  async addBoxRepo(box: string, body: { repo: string; path?: string; ref?: string; github?: string; add_to_environment?: boolean }): Promise<EnvironmentRepo> {
    const end = await this.streamOperation(`/v1/boxes/${encodeURIComponent(box)}/repos`, body, { onEvent: () => {} });
    if (!end?.repo) throw new Error(end?.error ?? "Lost the connection to hutchd, which may still be adding it. Reload the page to see.");
    return end.repo;
  }
  openPR(repo: GitRepo, body: { base?: string | undefined; title?: string | undefined; body?: string | undefined; draft?: boolean | undefined }, wake = false) {
    const box = typeof repo === "string" ? repo : repo.box;
    const q = new URLSearchParams();
    if (typeof repo !== "string" && repo.wt) q.set("wt", repo.wt);
    if (typeof repo !== "string" && repo.repo) q.set("repo", repo.repo);
    if (wake) q.set("wake", "1");
    const qs = q.toString();
    return this.request<PRResult>(`/v1/boxes/${encodeURIComponent(box)}/pr${qs ? `?${qs}` : ""}`, {
      method: "POST",
      body: JSON.stringify(body),
    });
  }
  private wsPath(boxId: string, op: string, params: Record<string, string>, wake: boolean) {
    const q = new URLSearchParams(params);
    if (wake) q.set("wake", "1");
    const qs = q.toString();
    return `/v1/boxes/${encodeURIComponent(boxId)}/workspace/${op}${qs ? `?${qs}` : ""}`;
  }
  listWorkspace(boxId: string, path: string, wake = false) {
    return this.request<WorkspaceListing>(this.wsPath(boxId, "list", { path }, wake));
  }
  readWorkspaceFile(boxId: string, path: string, wake = false) {
    return this.request<WorkspaceFile>(this.wsPath(boxId, "file", { path }, wake));
  }
  statWorkspaceFile(boxId: string, path: string) {
    return this.request<WorkspaceStat>(this.wsPath(boxId, "stat", { path }, false));
  }
  writeWorkspaceFile(
    boxId: string,
    body: { path: string; content: string; base_revision?: string | undefined; overwrite?: boolean | undefined },
    wake = false,
  ) {
    return this.request<{ path: string; revision: string; size: number }>(this.wsPath(boxId, "file", {}, wake), {
      method: "PUT",
      body: JSON.stringify(body),
    });
  }
  /** Uploads a file's bytes as they are (up to 32 MiB); without overwrite, an existing file is a 409. */
  uploadWorkspaceFile(boxId: string, path: string, file: Blob, overwrite = false) {
    const params: Record<string, string> = overwrite ? { path, overwrite: "1" } : { path };
    return this.request<{ path: string; revision: string; size: number }>(this.wsPath(boxId, "file", params, false), {
      method: "PUT",
      headers: { "Content-Type": "application/octet-stream" },
      body: file,
    });
  }
  deleteWorkspaceEntry(boxId: string, path: string, opts: { recursive?: boolean | undefined; baseRevision?: string | undefined } = {}) {
    const params: Record<string, string> = { path };
    if (opts.recursive) params.recursive = "1";
    if (opts.baseRevision) params.base_revision = opts.baseRevision;
    return this.request<{ deleted: boolean }>(this.wsPath(boxId, "file", params, false), { method: "DELETE" });
  }
  mkdirWorkspace(boxId: string, path: string) {
    return this.request<{ path: string }>(this.wsPath(boxId, "mkdir", {}, false), {
      method: "POST",
      body: JSON.stringify({ path }),
    });
  }
  renameWorkspace(boxId: string, from: string, to: string) {
    return this.request<{ from: string; to: string }>(this.wsPath(boxId, "rename", {}, false), {
      method: "POST",
      body: JSON.stringify({ from, to }),
    });
  }
  workspaceDownloadURL(boxId: string, path: string) {
    return this.wsPath(boxId, "download", { path }, false);
  }
  gitStatus(repo: GitRepo, wake = false) {
    return this.request<GitStatus>(gitURL(repo, "status", wake ? { wake: "1" } : {}));
  }
  gitDiff(repo: GitRepo, mode: "staged" | "unstaged" | "untracked" | "all", path?: string) {
    return this.request<{ diff: string; truncated?: boolean }>(gitURL(repo, "diff", path ? { mode, path } : { mode }));
  }
  gitPRDraft(repo: GitRepo, base?: string) {
    return this.request<{ title: string; body: string; commits: string[] }>(gitURL(repo, "pr-draft", base ? { base } : {}));
  }
  gitLog(repo: GitRepo, skip = 0, limit = 50, path?: string, ref?: string) {
    const q: Record<string, string> = { skip: String(skip), limit: String(limit) };
    if (path !== undefined) q.path = path;
    if (ref) q.ref = ref;
    return this.request<{ commits: GitCommit[]; more: boolean }>(gitURL(repo, "log", q));
  }
  gitCommit(repo: GitRepo, sha: string, path?: string) {
    return this.request<GitCommitDetail>(gitURL(repo, `commits/${encodeURIComponent(sha)}`, path !== undefined ? { path } : {}));
  }
  gitBlame(repo: GitRepo, path: string, rev?: string) {
    return this.request<GitBlame>(gitURL(repo, "blame", rev ? { path, rev } : { path }));
  }
  gitStashes(repo: GitRepo) {
    return this.request<GitStash[]>(gitURL(repo, "stashes"));
  }
  gitStashDiff(repo: GitRepo, index: number) {
    return this.request<{ diff: string; truncated?: boolean }>(gitURL(repo, `stashes/${index}`));
  }
  gitText(repo: GitRepo, rev: string, path: string) {
    return this.request<{ content?: string; binary?: boolean; too_large?: boolean }>(gitURL(repo, "text", { rev, path }));
  }
  gitApply(repo: GitRepo, body: { patch: string; target: "index" | "worktree"; reverse: boolean }) {
    return this.request<{ status: GitStatus }>(gitURL(repo, "apply"), {
      method: "POST",
      body: JSON.stringify(body),
    });
  }
  gitCompare(repo: GitRepo, from: string, to: string) {
    return this.request<{ diff: string; truncated?: boolean }>(gitURL(repo, "compare", { from, to }));
  }
  gitBlobURL(repo: GitRepo, rev: string, path: string) {
    return gitURL(repo, "blob", { rev, path });
  }
  gitBranches(repo: GitRepo) {
    return this.request<GitBranch[]>(gitURL(repo, "branches"));
  }
  gitPR(repo: GitRepo, branch?: string, cached = false) {
    const q: Record<string, string> = {};
    if (branch) q.branch = branch;
    if (cached) q.cached = "1";
    return this.request<{ pr: PullRequestStatus | null; error?: string; cached?: boolean; age_seconds?: number }>(gitURL(repo, "pr", q));
  }
  gitAction(repo: GitRepo, op: GitAction, body: GitActionBody = {}) {
    return this.request<{ status: GitStatus; output: string; conflicts?: boolean }>(gitURL(repo, op), {
      method: "POST",
      body: JSON.stringify(body),
    });
  }
  gitWorktrees(repo: GitRepo) {
    return this.request<GitWorktree[]>(gitURL(repo, "worktrees"));
  }
  addGitWorktree(repo: GitRepo, body: { branch: string; create?: boolean | undefined; from?: string | undefined }) {
    return this.request<{ path: string; worktrees: GitWorktree[] }>(gitURL(repo, "worktrees"), {
      method: "POST",
      body: JSON.stringify(body),
    });
  }
  removeGitWorktree(repo: GitRepo, body: { path: string; force?: boolean | undefined }) {
    return this.request<{ worktrees: GitWorktree[] }>(gitURL(repo, "worktrees/remove"), {
      method: "POST",
      body: JSON.stringify(body),
    });
  }
  consoleBox(id: string) {
    return this.request<{ id: string; console: string }>(`/v1/boxes/${encodeURIComponent(id)}/console`);
  }
  statusBox(id: string) {
    return this.request<BoxStatus>(`/v1/boxes/${encodeURIComponent(id)}/status`);
  }
  listShares(id: string) {
    return this.request<PortShare[]>(`/v1/boxes/${encodeURIComponent(id)}/shares`);
  }
  createShare(id: string, port: number, expiresIn: string) {
    return this.request<{ share: PortShare; url: string; path: string; note?: string }>(
      `/v1/boxes/${encodeURIComponent(id)}/ports/${port}/shares`,
      { method: "POST", body: JSON.stringify({ expires_in: expiresIn }) },
    );
  }
  deleteShare(id: string, share: string) {
    return this.request<{ deleted: boolean }>(
      `/v1/boxes/${encodeURIComponent(id)}/shares/${encodeURIComponent(share)}`,
      { method: "DELETE" },
    );
  }
  portPreviewLink(id: string, port: number) {
    return this.request<{ url: string; preview_origin?: string; separate_origin: boolean; note?: string }>(
      `/v1/boxes/${encodeURIComponent(id)}/ports/${port}/link`,
    );
  }
  /** The link of an asleep box too: opening it is what wakes the box. */
  desktopLink(id: string) {
    return this.request<{ url: string; preview_origin?: string; note?: string }>(`/v1/boxes/${encodeURIComponent(id)}/desktop/link?wake=1`);
  }


  // Without a size, the one a new box from image gets is marked current.
  listSizes(size?: { cpu: number; memMiB: number }, image?: string) {
    const query = size ? `?cpu=${size.cpu}&mem_mib=${size.memMiB}` : image ? `?image=${encodeURIComponent(image)}` : "";
    return this.request<SizeFit[]>(`/v1/sizes${query}`);
  }
  listWorkers() {
    return this.request<Worker[]>("/v1/workers");
  }
  doctor() {
    return this.request<DoctorResult>("/v1/doctor");
  }
  tailnet() {
    return this.request<TailnetStatus>("/v1/tailnet");
  }
  tailnetUp(body: { auth_key?: string; control_url?: string }) {
    return this.request<TailnetStatus>("/v1/tailnet", { method: "POST", body: JSON.stringify(body) });
  }
  tailnetDown() {
    return this.request<TailnetStatus>("/v1/tailnet", { method: "DELETE" });
  }
  getWorkerMetrics(id: string) {
    return this.request<WorkerMetricsResponse>(`/v1/workers/${encodeURIComponent(id)}/metrics`);
  }
  enrollWorker(body: { name?: string | undefined; address?: string | undefined; ssh?: string | undefined }) {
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
  /** Hands the lead to a connected machine; answers once it has the database. */
  makeLead(id: string) {
    return this.request<LeadHandover>(`/v1/workers/${encodeURIComponent(id)}/lead`, { method: "POST" });
  }
  removeWorker(id: string, lost = false) {
    return this.request<{ deleted: boolean }>(
      `/v1/workers/${encodeURIComponent(id)}${lost ? "?lost=1" : ""}`,
      { method: "DELETE" },
    );
  }
  listEnvironments() {
    return this.request<Environment[]>("/v1/environments");
  }
  /** Every GitHub account's repositories, in one list. */
  listGitHubRepos() {
    return this.request<GitHubReposResponse>("/v1/github/repos");
  }
  /** A GitHub repository's branches, the default one first, and its tags. */
  listBranches(repo: string, github = "") {
    const query = new URLSearchParams({ repo });
    if (github) query.set("github", github);
    return this.request<{ default: string; branches: string[]; tags: string[] }>(`/v1/github/branches?${query}`);
  }
  listGitHubAccounts() {
    return this.request<{ main: string; accounts: GitHubAccount[] }>("/v1/github/accounts");
  }
  /** Signs in to the account a token belongs to, or replaces its login. */
  addGitHubAccount(token: string) {
    return this.request<GitHubSignIn>("/v1/github/accounts", { method: "POST", body: JSON.stringify({ token }) });
  }
  updateGitHubAccount(
    login: string,
    body: { git_name?: string | undefined; git_email?: string | undefined },
  ) {
    return this.request<GitHubAccount>(`/v1/github/accounts/${encodeURIComponent(login)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    });
  }
  removeGitHubAccount(login: string) {
    return this.request<{ removed: string }>(`/v1/github/accounts/${encodeURIComponent(login)}`, { method: "DELETE" });
  }
  setMainGitHubAccount(login: string) {
    return this.request<{ main: string; accounts: GitHubAccount[] }>(
      `/v1/github/accounts/${encodeURIComponent(login)}/main`,
      { method: "POST" },
    );
  }
  /** Every GitHub account, with what it can do with an environment's repository. */
  environmentGitHubAccounts(environment: string) {
    return this.request<{ accounts: EnvironmentGitHubAccount[] }>(`/v1/environments/${encodeURIComponent(environment)}/github`);
  }
  updateEnvironment(
    id: string,
    body: { name?: string; slug?: string; isolated?: boolean; profile?: string; github?: string },
  ) {
    return this.request<Environment>(`/v1/environments/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    });
  }
  getEnvironmentDetail(id: string) {
    return this.request<EnvironmentDetail>(`/v1/environments/${encodeURIComponent(id)}`);
  }
  createEnvironment(body: CreateEnvironment) {
    return this.request<{ environment: Environment; box?: Box; template?: EnvironmentTemplate }>("/v1/environments", {
      method: "POST",
      body: JSON.stringify(createEnvironmentBody(body)),
    });
  }
  setEnvironmentRepos(id: string, repos: EnvironmentRepo[]) {
    return this.request<Environment>(environmentURL(id, "/repos"), { method: "PUT", body: JSON.stringify({ repos }) });
  }
  addEnvironmentRepo(id: string, repo: EnvironmentRepo) {
    return this.request<Environment>(environmentURL(id, "/repos"), { method: "POST", body: JSON.stringify(repo) });
  }
  removeEnvironmentRepo(id: string, path: string) {
    return this.request<Environment>(environmentRepoURL(id, path), { method: "DELETE" });
  }
  getEnvironmentRecipe(id: string) {
    return this.request<EnvironmentRecipe>(environmentURL(id, "/recipe"));
  }
  listRecipeRevisions(id: string) {
    return this.request<RecipeRevision[]>(environmentURL(id, "/recipe/revisions"));
  }
  /** A recipe file at a revision, the newest for 0. */
  getEnvironmentRecipeFile(id: string, path: string, revision = 0) {
    return this.request<EnvironmentRecipeFile>(recipeFileURL(id, path, revision));
  }
  saveEnvironmentRecipeFile(id: string, body: { path: string; text: string; sha?: string | undefined }) {
    return this.request<{ revision: number }>(environmentURL(id, "/recipe/file"), { method: "PUT", body: JSON.stringify(body) });
  }
  deleteEnvironmentRecipeFile(id: string, path: string) {
    return this.request<{ deleted: boolean }>(recipeFileURL(id, path), { method: "DELETE" });
  }
  restoreRecipe(id: string, revision: number) {
    return this.request<EnvironmentRecipe>(environmentURL(id, "/recipe/restore"), { method: "POST", body: JSON.stringify({ revision }) });
  }
  /** Copies recipe files, those at paths; with preview it only says which there are. */
  importRecipe(id: string, from: RecipeImportSource, opts: { paths?: string[]; preview?: boolean }) {
    return this.request<RecipeImport>(environmentURL(id, "/recipe/import"), { method: "POST", body: JSON.stringify({ ...from, ...opts }) });
  }
  applyEnvironmentConfig(id: string, boxes?: string[]) {
    return this.request<AppliedConfig>(environmentURL(id, "/apply-config"), {
      method: "POST",
      body: JSON.stringify(boxes ? { boxes } : {}),
    });
  }
  useTemplateVersion(environment: string, version: number, restoreRecipe: boolean) {
    return this.request<{ version: number }>(`/v1/environments/${encodeURIComponent(environment)}/templates/${version}/use`, {
      method: "POST",
      body: JSON.stringify({ restore_recipe: restoreRecipe }),
    });
  }
  upsertEnvironmentSecret({ environment, ...body }: {
    environment: string;
    path: string;
    mode?: number | undefined;
    text?: string | undefined;
    data_base64?: string | undefined;
  }) {
    return this.request<{ environment: string; digest: string; files: EnvironmentSecretFile[] }>(
      `/v1/environments/${encodeURIComponent(environment)}/secrets/file`,
      { method: "POST", body: JSON.stringify(body) },
    );
  }
  deleteEnvironmentSecret(environmentId: string, filePath: string) {
    return this.request<{ environment: string; digest: string; files: EnvironmentSecretFile[] }>(
      `/v1/environments/${encodeURIComponent(environmentId)}/secrets/file?path=${encodeURIComponent(filePath)}`,
      { method: "DELETE" },
    );
  }
  /** The agents, with a credential profile's default agent and models. */
  listAgents(profile?: string) {
    return this.request<AgentInfo[]>(`/v1/agents${profileQuery(profile)}`);
  }
  listModels(profile?: string) {
    return this.request<{ providers: ModelProvider[]; lists: ModelList[] }>(`/v1/models${profileQuery(profile)}`);
  }

  listProfiles() {
    return this.request<{ default: string; profiles: CredentialProfile[] }>("/v1/credential-profiles");
  }
  /** copy_from copies another profile's API keys, providers, default agent and models (never OAuth logins). */
  createProfile(body: { name: string; copy_from?: string | undefined } & Omit<CredentialProfileUpdate, "rename">) {
    return this.request<CredentialProfile>("/v1/credential-profiles", { method: "POST", body: JSON.stringify(body) });
  }
  updateProfile(name: string, body: CredentialProfileUpdate) {
    return this.request<CredentialProfile>(`/v1/credential-profiles/${encodeURIComponent(name)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    });
  }
  deleteProfile(name: string) {
    return this.request<{ removed: string }>(`/v1/credential-profiles/${encodeURIComponent(name)}`, {
      method: "DELETE",
    });
  }
  setDefaultProfile(name: string) {
    return this.request<{ default: string; profiles: CredentialProfile[] }>(
      `/v1/credential-profiles/${encodeURIComponent(name)}/default`,
      { method: "POST" },
    );
  }

  getConfig() {
    return this.request<Configs>("/v1/config");
  }
  explainConfig(opts?: { environment?: string; machine?: string }) {
    const params = new URLSearchParams();
    if (opts?.environment) params.set("environment", opts.environment);
    if (opts?.machine) params.set("machine", opts.machine);
    const qs = params.toString();
    return this.request<ConfigExplainResult>(`/v1/config/explain${qs ? `?${qs}` : ""}`);
  }
  validateConfig(name: string, content: string, on?: string) {
    return this.request<{ ok: boolean; errors: Array<{ line: number; key?: string; message: string }> }>(
      "/v1/config/validate",
      { method: "POST", body: JSON.stringify({ name, content, on }) },
    );
  }
  /** Sets one key of your config or the machine's (on: one machine's own); null removes it. */
  changeConfig(layer: "user" | "machine", key: string, value: string | null, on?: string) {
    const url = `/v1/config/${layer}/${encodeURIComponent(key)}${on ? `?on=${encodeURIComponent(on)}` : ""}`;
    return this.request<ConfigDoc>(url, value === null ? { method: "DELETE" } : { method: "PUT", body: JSON.stringify({ value }) });
  }
  putConfig(name: string, content: string, baseVersion: number, on?: string) {
    return this.request<ConfigDoc>("/v1/config", {
      method: "PUT",
      body: JSON.stringify({ name, content, base_version: baseVersion, on }),
    });
  }

  keysIdentity() {
    return this.request<PublicIdentity>("/v1/keys/identity");
  }
  listProviders(profile: string) {
    return this.request<{ profile: string; providers: Provider[]; mcp_sign_ins?: MCPOAuthSignIn[] }>(`/v1/providers${profileQuery(profile)}`);
  }
  startMCPOAuth(body: { profile?: string; url: string; name?: string; redirect_uri?: string; client_id?: string; client_secret?: string }) {
    return this.request<MCPOAuthStart>("/v1/mcp/oauth/start", { method: "POST", body: JSON.stringify(body) });
  }
  completeMCPOAuth(id: string, callbackURL: string) {
    return this.request<MCPOAuthSignIn>(`/v1/mcp/oauth/${encodeURIComponent(id)}/complete`, {
      method: "POST",
      body: JSON.stringify({ callback_url: callbackURL }),
    });
  }
  logoutMCPOAuth(name: string, profile: string) {
    return this.request<{ ok: boolean }>(`/v1/mcp/oauth/${encodeURIComponent(name)}${profileQuery(profile)}`, {
      method: "DELETE",
    });
  }
  listMCPServers(profile = "", environment = "") {
    const qs = new URLSearchParams();
    if (profile) qs.set("profile", profile);
    if (environment) qs.set("environment", environment);
    const q = qs.toString();
    return this.request<{ profile: string; servers: SharedMCPServer[] }>(`/v1/mcp${q ? `?${q}` : ""}`);
  }
  putMCPServer(name: string, body: SharedMCPPutBody) {
    return this.request<SharedMCPServer>(`/v1/mcp/${encodeURIComponent(name)}`, {
      method: "PUT",
      body: JSON.stringify(body),
    });
  }
  deleteMCPServer(name: string, profile = "") {
    return this.request<{ ok: boolean }>(`/v1/mcp/${encodeURIComponent(name)}${profileQuery(profile)}`, {
      method: "DELETE",
    });
  }
  listFoundMCPServers(profile = "", agent = "") {
    const qs = new URLSearchParams();
    if (profile) qs.set("profile", profile);
    if (agent) qs.set("agent", agent);
    const q = qs.toString();
    return this.request<{ profile: string; servers: FoundMCPServer[] }>(`/v1/mcp/found${q ? `?${q}` : ""}`);
  }
  promoteFoundMCPServer(body: { profile?: string; agent: string; name: string; file?: string; environment?: string }) {
    return this.request<{ server: SharedMCPServer; oauth_hint?: boolean }>("/v1/mcp/found/promote", {
      method: "POST",
      body: JSON.stringify(body),
    });
  }
  addProvider(body: AuthSetBody) {
    return this.request<Provider>("/v1/providers", { method: "POST", body: JSON.stringify(body) });
  }
  providerKey(name: string, profile: string, key: string) {
    return this.request<Provider>(`/v1/providers/${encodeURIComponent(name)}/key`, { method: "PUT", body: JSON.stringify({ profile, api_key: key }) });
  }
  useProviderKey(name: string, profile: string, hint: string) {
    return this.request<Provider>(`/v1/providers/${encodeURIComponent(name)}/key/active`, { method: "PUT", body: JSON.stringify({ profile, hint }) });
  }
  removeProviderKey(name: string, profile: string, hint: string) {
    return this.request<Provider>(`/v1/providers/${encodeURIComponent(name)}/key?${new URLSearchParams({ profile, hint })}`, { method: "DELETE" });
  }
  removeProvider(name: string, profile: string, key = false) {
    return this.request<Provider>(`/v1/providers/${encodeURIComponent(name)}${key ? "/key" : ""}${profileQuery(profile)}`, { method: "DELETE" });
  }
  startOAuth(provider: string, profile?: string) {
    return this.request<OAuthStart>(profile ? `/v1/providers/${encodeURIComponent(provider)}/oauth` : "/v1/github/oauth", { method: "POST", body: JSON.stringify({ profile }) });
  }
  useProviderSignIn(provider: string, profile: string, account: string, agent?: string) {
    return this.request<{ restart: Thread[] }>(`/v1/providers/${encodeURIComponent(provider)}/sign-ins/active`, { method: "PUT", body: JSON.stringify({ profile, account, agent }) });
  }
  removeProviderSignIn(provider: string, profile: string, account?: string, agent?: string) {
    const qs = new URLSearchParams({ profile });
    if (account) qs.set("account", account);
    if (agent) qs.set("agent", agent);
    return this.request(`/v1/providers/${encodeURIComponent(provider)}/sign-ins?${qs}`, { method: "DELETE" });
  }
  setAgentProvider(agent: string, profile: string, provider: string, credential?: string) {
    return this.request<{ restart: Thread[] }>(`/v1/agents/${encodeURIComponent(agent)}/provider`, { method: "PUT", body: JSON.stringify({ profile, provider, credential }) });
  }
  oauthStatus(id: string) {
    return this.request<OAuthStatus>(`/v1/auth/oauth/${encodeURIComponent(id)}`);
  }
  /** Finishes a PKCE login with the pasted redirect URL or code. */
  completeOAuth(id: string, callbackURL: string) {
    return this.request<AuthEntry>(`/v1/auth/oauth/${encodeURIComponent(id)}/complete`, {
      method: "POST",
      body: JSON.stringify({ callback_url: callbackURL }),
    });
  }
  cancelOAuth(id: string) {
    return this.request<{ cancelled: boolean }>(`/v1/auth/oauth/${encodeURIComponent(id)}`, { method: "DELETE" });
  }
  getUserLayer() {
    return this.request<UserLayerView>("/v1/user");
  }
  getUserFile(adapter: string, path: string) {
    return this.request<UserLayerFile>(`/v1/user/file?${new URLSearchParams({ adapter, path })}`);
  }
  authUsage() {
    return this.request<{ usage: Array<{ box: string; login: string; requests: number }> | null }>("/v1/auth/usage");
  }
  collectGarbage(dryRun: boolean) {
    return this.request<GCResult>("/v1/gc", {
      method: "POST",
      body: JSON.stringify({ dry_run: dryRun }),
    });
  }

  getBucket() {
    return this.request<BucketInfo>("/v1/bucket");
  }
  setBucket(bucket: { endpoint: string; region: string; name: string; access_key: string; secret_key: string }, passphrase: string, replace = false) {
    return this.request<BucketInfo>("/v1/bucket", { method: "PUT", body: JSON.stringify({ bucket, passphrase, replace }) });
  }
  disconnectBucket() {
    return this.request<BucketInfo>("/v1/bucket", { method: "DELETE" });
  }
  replaceBucketKey(access_key: string, secret_key: string) {
    return this.request<BucketInfo>("/v1/bucket/key", { method: "PUT", body: JSON.stringify({ access_key, secret_key }) });
  }
  setBucketPassphrase(passphrase: string) {
    return this.request<BucketInfo>("/v1/bucket/passphrase", { method: "PUT", body: JSON.stringify({ passphrase }) });
  }
  checkBucketPassphrase(passphrase: string) {
    return this.request<{ ok: boolean }>("/v1/bucket/passphrase/check", { method: "POST", body: JSON.stringify({ passphrase }) });
  }

  listSessions() {
    return this.request<BrowserSession[]>("/v1/sessions");
  }
  /** Signs one browser out, or with no id every one. */
  endSessions(id?: string) {
    return this.request<{ ended: number }>(`/v1/sessions${id ? `/${encodeURIComponent(id)}` : ""}`, { method: "DELETE" });
  }
  listTokens(box?: string) {
    const qs = box ? `?box=${encodeURIComponent(box)}` : "";
    return this.request<APIToken[]>(`/v1/tokens${qs}`);
  }
  createToken(body: { name: string; scopes: string[]; boxes?: string[] | undefined; profiles?: string[] | undefined; ttl?: string | undefined }) {
    return this.request<{ token: APIToken; secret: string }>("/v1/tokens", {
      method: "POST",
      body: JSON.stringify(body),
    });
  }
  deleteToken(id: string) {
    return this.request<{ deleted: boolean }>(`/v1/tokens/${encodeURIComponent(id)}`, { method: "DELETE" });
  }

  listWebhooks() {
    return this.request<Webhook[]>("/v1/webhooks");
  }
  addWebhook(body: { url: string; events: string[] }) {
    return this.request<{ webhook: Webhook; secret: string }>("/v1/webhooks", {
      method: "POST",
      body: JSON.stringify(body),
    });
  }
  deleteWebhook(id: string) {
    return this.request<{ deleted: boolean }>(`/v1/webhooks/${encodeURIComponent(id)}`, { method: "DELETE" });
  }
  testWebhook(id: string) {
    return this.request<Webhook>(`/v1/webhooks/${encodeURIComponent(id)}/test`, { method: "POST" });
  }
  testNotify() {
    return this.request<NotifyTestResult>("/v1/notify/test", { method: "POST" });
  }
  getPush() {
    return this.request<PushInfo>("/v1/push");
  }
  subscribePush(body: { name: string; endpoint: string; keys: { p256dh: string; auth: string } }) {
    return this.request<PushDevice>("/v1/push/devices", { method: "POST", body: JSON.stringify(body) });
  }
  unsubscribePush(id: string) {
    return this.request<{ deleted: boolean }>(`/v1/push/devices/${encodeURIComponent(id)}`, { method: "DELETE" });
  }

  // Cookie-authenticated WS URL (no ?token= in URL or browser history!).
  attachWSURL(
    boxId: string,
    opts: { thread?: number | undefined; shell?: boolean | undefined; rows: number; cols: number; wake?: boolean | undefined },
  ): string {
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

  // Cookie-authenticated serial console WebSocket (admin; never wakes the box).
  serialWSURL(boxId: string, opts: { rows: number; cols: number }): string {
    const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
    const q = new URLSearchParams({ rows: String(opts.rows), cols: String(opts.cols) });
    return `${proto}//${window.location.host}/v1/boxes/${encodeURIComponent(boxId)}/serial?${q.toString()}`;
  }

  /** Writes a file's bytes at any path in a box (up to 32 MiB). */
  uploadFile(boxId: string, path: string, file: Blob, wake = false) {
    const q = new URLSearchParams({ path, ...(wake && { wake: "1" }) });
    return this.request<{ path: string; bytes: number }>(`/v1/boxes/${encodeURIComponent(boxId)}/files?${q}`, {
      method: "PUT",
      headers: { "Content-Type": "application/octet-stream" },
      body: file,
    });
  }

  /** Starts a run that goes on by itself: follow it with followRun. */
  startRun(
    boxId: string,
    body: { prompt: string; agent?: string | undefined; model?: string | undefined; reasoning_effort?: string | undefined; provider?: string | undefined; autonomy?: Autonomy | undefined; dir?: string | undefined; session_id?: string | undefined; attachments?: string[] | undefined },
    wake = false,
  ) {
    return this.request<Run>(`${runsURL(boxId, "run")}${wake ? "?wake=1" : ""}`, { method: "POST", body: JSON.stringify({ ...body, detach: true }) });
  }
  /** A box's runs, newest first, without their events. */
  listRuns(boxId: string) {
    return this.request<Run[]>(runsURL(boxId));
  }
  getRun(boxId: string, id: string) {
    return this.request<Run>(runsURL(boxId, "runs", id));
  }
  stopRun(boxId: string, id: string) {
    return this.request<Run>(`${runsURL(boxId, "runs", id)}/stop`, { method: "POST" });
  }

  /** A run's events from the first, until it ends or the connection does. */
  async followRun(boxId: string, id: string, signal: AbortSignal, onEvent: (ev: HeadlessEvent) => void): Promise<void> {
    const resp = await fetch(runsURL(boxId, "runs", id), { credentials: "same-origin", headers: { Accept: "text/event-stream" }, signal });
    if (!resp.ok || !resp.body) throw apiError(resp, await resp.text());
    const reader = resp.body.getReader();
    const decoder = new TextDecoder();
    let buf = "";
    for (;;) {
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
            onEvent(JSON.parse(dataLines.join("\n")) as HeadlessEvent);
          } catch {
            // Ignore malformed SSE event.
          }
        }
      }
    }
  }

  // Stream a long-running POST operation that emits SSE OpStreamEvent messages.
  // The first event (type operation) carries the operation's ID; hutchd goes on
  // with the operation if the stream ends, so null (no done or error) means the
  // connection was lost, not that the operation failed.
  async streamOperation(
    path: string,
    body: Record<string, unknown>,
    opts: { signal?: AbortSignal | undefined; onEvent: (ev: OpStreamEvent) => void },
  ): Promise<OpStreamEvent | null> {
    const resp = await fetch(path, {
      method: "POST",
      credentials: "same-origin",
      headers: {
        "Content-Type": "application/json",
        Accept: "text/event-stream",
      },
      body: JSON.stringify(body),
      signal: opts.signal ?? null,
    });
    return readOpStream(resp, opts.onEvent);
  }

  // Follow an operation again: the same events as its stream, replaying the
  // output hutchd kept from the start.
  async followOperation(
    id: string,
    opts: { signal?: AbortSignal | undefined; onEvent: (ev: OpStreamEvent) => void },
  ): Promise<OpStreamEvent | null> {
    const resp = await fetch(`/v1/operations/${encodeURIComponent(id)}`, {
      credentials: "same-origin",
      headers: { Accept: "text/event-stream" },
      signal: opts.signal ?? null,
    });
    return readOpStream(resp, opts.onEvent);
  }

  /** The newest work on an environment's template, running or ended. */
  listEnvironmentOperations(environment: string) {
    return this.request<OperationInfo[]>(`/v1/operations?${new URLSearchParams({ all: "1", environment })}`);
  }
  getOperation(id: string) {
    return this.request<OperationInfo>(`/v1/operations/${encodeURIComponent(id)}`);
  }
  cancelOperation(id: string) {
    return this.request<OperationInfo>(`/v1/operations/${encodeURIComponent(id)}/cancel`, { method: "POST" });
  }

  subscribeEvents(onEvent: (ev: SSEEvent) => void, onStatus: (connected: boolean) => void): () => void {
    const es = new EventSource("/v1/events", { withCredentials: true });
    es.onopen = () => onStatus(true);
    es.onerror = () => {
      onStatus(false);
      accessDoubted();
    };
    const handle = (msg: MessageEvent<string>) => {
      try {
        const ev = parseSSE(msg.data);
        if (ev) onEvent(ev);
      } catch {
        // Ignore malformed SSE payload.
      }
    };
    // hutchd names every event ("event: box"), and EventSource hands named
    // events only to listeners for that name, never to onmessage.
    for (const type of sseEventTypes) es.addEventListener(type, handle);
    es.onmessage = handle;
    return () => {
      es.close();
      onStatus(false);
    };
  }
}

/** The event names /v1/events sends (internal/api's Event* constants). */
const sseEventTypes: SSEEvent["type"][] = ["box", "box_removed", "thread", "thread_removed", "worker", "worker_removed", "alert", "upgrade", "machine_threshold", "operation", "synced"];

export const api = new HutchAPI();

function profileQuery(profile?: string) {
  return profile ? `?${new URLSearchParams({ profile })}` : "";
}

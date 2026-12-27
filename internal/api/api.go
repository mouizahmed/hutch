// Package api holds the methods and types shared by the CLI, server, and hutchd.
package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
)

// BoxExecDetach starts a command that outlives the call and BoxCommand reads
// it; both are served by hutchd only.
const (
	BoxExecDetach = "box.exec_detach"
	BoxCommand    = "box.command"
)

// Methods the server serves to the CLI. The box.* methods are also served by
// hutchd to the server, which forwards them to the box's worker.
const (
	BoxList     = "box.list"
	BoxBoot     = "box.boot"
	BoxFork     = "box.fork"
	BoxNewBatch = "box.batch"
	BoxSleep    = "box.sleep"
	BoxWake     = "box.wake"
	BoxCreated  = "box.created" // hutchd only: a box's create has ended
	BoxRm       = "box.rm"
	BoxExec     = "box.exec"
	BoxExecIn   = "box.exec_in" // a stream: exec with the caller's input
	BoxGuest    = "box.guest"   // a stream to a box's hutch-guest, lead to worker
	BoxRun      = "box.run"     // a stream: headless structured agent run
	BoxPTY      = "box.pty"
	BoxAttach   = "box.attach"    // a stream: attach to a native persistent thread PTY
	BoxThreadOp = "box.thread_op" // hutchd only: native persistent thread control
	BoxConsole  = "box.console"
	BoxSerial   = "box.serial"
	BoxRename   = "box.rename" // hutchd only
	// BoxSetStore gives a sleeping box that has none a place in the bucket.
	BoxSetStore = "box.set_store" // hutchd only
	BoxFiles    = "box.files"     // hutchd only
	// BoxGuestVersion is the protocol version a running box's hutch-guest speaks.
	BoxGuestVersion = "box.guest_version" // hutchd only
	BoxRestore      = "box.restore"       // hutchd only
	BoxResize       = "box.resize"
	BoxProfile      = "box.profile"
	BoxPlan         = "box.plan"
	BoxArchive      = "box.archive" // hutchd only
	BoxStatus       = "box.status"
	BoxDial         = "box.dial"
	BoxNetwork      = "box.network"
	BoxSave         = "box.save"
	// Events is a stream of Event: the current boxes, threads, and workers, then
	// each change.
	Events = "events"

	UserGet       = "user.get"
	UserPutConfig = "user.put_config"

	ProviderList      = "provider.list"
	ProviderAdd       = "provider.add"
	ProviderRm        = "provider.rm"
	ProviderKeyPut    = "provider.key.put"
	ProviderKeyRm     = "provider.key.rm"
	ProviderKeyUse    = "provider.key.use"
	ProviderOAuth     = "provider.oauth"
	ProviderSignInRm  = "provider.signin.rm"
	ProviderSignInUse = "provider.signin.use"
	AgentProvider     = "agent.provider"
	AuthOAuthStart    = "auth.oauth_start"
	AuthOAuthComplete = "auth.oauth_complete"
	CheckProvider     = "auth.check_provider"
	AuthUsage         = "auth.usage"
	MCPOAuthList      = "mcp.oauth.list"
	MCPOAuthStart     = "mcp.oauth.start"
	MCPOAuthComplete  = "mcp.oauth.complete"
	MCPOAuthLogout    = "mcp.oauth.logout"
	MCPList           = "mcp.list"
	MCPPut            = "mcp.put"
	MCPRm             = "mcp.rm"
	MCPFound          = "mcp.found"
	MCPPromote        = "mcp.promote"
	// Credential profiles: each holds a whole set of logins, API keys and
	// custom providers, and a box or environment takes one.
	ProfileList    = "auth.profile_list"
	ProfileCreate  = "auth.profile_create"
	ProfileUpdate  = "auth.profile_update"
	ProfileRm      = "auth.profile_rm"
	ProfileDefault = "auth.profile_default"
	ModelsList     = "models.list"
	// GitHub accounts: an environment is linked to one, and its boxes use it.
	GitHubList   = "github.list"
	GitHubAdd    = "github.add"
	GitHubUpdate = "github.update"
	GitHubRm     = "github.rm"
	GitHubMain   = "github.main"

	ImageBuild = "image.build" // hutchd only
	ImageSweep = "image.sweep" // hutchd only; keep the named images

	TemplateList       = "template.list"
	TemplateRm         = "template.rm"
	TemplateUse        = "template.use"
	EnvironmentRm      = "env.rm"
	EnvironmentProfile = "env.profile"
	EnvironmentGitHub  = "env.github"
	EnvironmentList    = "env.list"

	ThreadNew    = "thread.new"
	ThreadSend   = "thread.send"
	ThreadRm     = "thread.rm"
	ThreadRename = "thread.rename"
	ThreadResume = "thread.resume"

	ConfigGet = "config.get"
	ConfigPut = "config.put"

	TokenCreate = "token.create"
	TokenList   = "token.list"
	TokenRm     = "token.rm"
	WebhookAdd  = "webhook.add"
	WebhookList = "webhook.list"
	WebhookRm   = "webhook.rm"
	WebhookTest = "webhook.test"
	ShareCreate = "share.create"
	ShareList   = "share.list"
	ShareRm     = "share.rm"
	APIInfo     = "api.info"
	WebLogin    = "web.login"
	// The lead's embedded Tailscale node: read, join, and leave.
	TailnetGet  = "tailnet.status"
	TailnetUp   = "tailnet.up"
	TailnetDown = "tailnet.down"
	// MCPMessage is one MCP JSON-RPC message for hutchd's MCP server, with all
	// of the caller's authority; its result is the reply, or null.
	MCPMessage = "mcp.message"
	// V1 turns its stream into an HTTP connection to the /v1 API, with all of
	// the caller's authority.
	V1 = "v1"

	SizesList      = "sizes.list"
	WorkerList     = "worker.list"
	WorkerHello    = "worker.hello"
	WorkerSettings = "worker.settings"
	WorkerReport   = "worker.report"
	WorkerMetrics  = "worker.metrics" // periodic host load, pressure, memory and disk sample
	WorkerThreads  = "worker.threads" // a box's threads changed state, between reports
	WorkerKeys     = "worker.keys"    // the keys proxy's table, to the worker
	// A worker's keys proxy asks the lead for a certificate, a box's identity
	// token, or a login's refresh.
	WorkerKeysCert            = "worker.keys_cert"
	WorkerKeysIdentity        = "worker.keys_identity"
	WorkerKeysRefresh         = "worker.keys_refresh"
	WorkerKeysRefreshInjected = "worker.keys_refresh_injected"
	// A worker without the bucket's key asks the lead to presign its reads and
	// chunk creates, and sends it the manifests (and, where the bucket doesn't
	// enforce presigned creates, the chunks) it writes.
	WorkerBucketSign = "worker.bucket_sign"
	WorkerBucketPut  = "worker.bucket_put"

	ServerInit     = "server.init"
	ServerGC       = "server.gc"
	BoxMove        = "box.move"
	WorkerRm       = "worker.rm"
	WorkerDrain    = "worker.drain" // stop or resume placing new boxes on a machine
	Hello          = "hello"
	NotifyTest     = "notify.test"
	BucketGet      = "bucket.get"
	BucketKey      = "bucket.key"      // replace the lead's access key for its bucket
	Doctor         = "doctor"          // the server's checks
	DoctorTemplate = "doctor.template" // diagnostic builds of a recipe, from scratch
	KeysIdentity   = "keys.identity"   // public box identity verification keys
	WorkerDoctor   = "worker.doctor"   // hutchd only
	WorkerUpgrade  = "worker.upgrade"  // stream a release bundle to a worker, checkpoint, install, and restart
	MachineToken   = "machine.token"   // a one-time token for hutch machine add
	MachineLead    = "machine.lead"    // hand the lead to another machine
	MachineLogs    = "machine.logs"    // a machine's hutchd log, streamed; also served by hutchd
	MachineMetrics = "machine.metrics" // a machine's last hour of host metric samples
	// The lead hands another machine the lead, and tells the rest where it is.
	WorkerTakeLead = "worker.take_lead"
	WorkerLead     = "worker.lead"
	// Long box operations run on hutchd's own lifetime, not their caller's; these
	// list, read and cancel them.
	OperationList   = "operation.list"
	OperationGet    = "operation.get"
	OperationCancel = "operation.cancel"
	OperationGiveUp = "operation.give_up" // cancel only while a create waits for room
)

// OperationState is where a long operation is. A running operation ends done,
// failed, or canceled; interrupted is one hutchd stopped before it finished.
type OperationState string

const (
	OperationRunning     OperationState = "running"
	OperationDone        OperationState = "done"
	OperationFailed      OperationState = "failed"
	OperationCanceled    OperationState = "canceled"
	OperationInterrupted OperationState = "interrupted"
)

// What a long operation does.
const (
	OpMove              = "move"
	OpResize            = "resize"
	OpFork              = "fork"
	OpSnapshot          = "snapshot"
	OpCreateBoxes       = "create_boxes"
	OpBoot              = "boot"
	OpTemplateBox       = "template_box"
	OpTemplateBuild     = "template_build"
	OpTemplatePublish   = "template_publish"
	OpTemplateDoctor    = "template_doctor"
	OpEnvironmentCreate = "environment_create"
	OpUpgrade           = "upgrade"
	OpDefaultTemplate   = "default_template"
	OpGC                = "gc"
)

// An Operation is a long box operation hutchd runs on its own, whoever started
// it: a caller that goes away stops following it, and it carries on.
type Operation struct {
	ID          string         `json:"id"`
	Kind        string         `json:"kind" doc:"move, resize, fork, snapshot, boot, create_boxes, template_box, template_build, template_publish, template_doctor, environment_create, upgrade or default_template"`
	Box         string         `json:"box,omitempty" doc:"The box it works on, when it has one"`
	Environment string         `json:"environment,omitempty" doc:"The environment whose template it works on"`
	State       OperationState `json:"state" doc:"running, done, failed, canceled or interrupted"`
	Started     time.Time      `json:"started"`
	Ended       *time.Time     `json:"ended,omitempty"`
	Error       string         `json:"error,omitempty" doc:"Why it failed, was canceled or was interrupted"`
	Waiting     string         `json:"waiting,omitempty" doc:"What it is waiting for before it can go on, as another operation on its box"`
	Progress    string         `json:"progress,omitempty" doc:"How far it has got: how many boxes of a batch are made"`
	// Result is what the operation returned, as JSON, once it is done, and what a
	// canceled batch of boxes had made. It is what
	// the endpoint that started it answers with: for a move, resize or environment
	// operation, that endpoint's done event.
	Result json.RawMessage `json:"result,omitempty"`
}

// OperationListParams: All includes the ended ones still kept; Environment
// limits it to the work on one's template.
type OperationListParams struct {
	All         bool   `json:"all,omitempty"`
	Environment string `json:"environment,omitempty"`
}

// Check is one hutch doctor result: Status ok, warn, or fail, with a fix for the others.
type Check struct {
	Area   string `json:"area"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
	Fix    string `json:"fix,omitempty"`
}

// DoctorResult is the server's checks and its version.
type DoctorResult struct {
	Version    string  `json:"version"`
	Checks     []Check `json:"checks"`
	Goroutines int     `json:"goroutines,omitempty" doc:"Number of goroutines in the lead hutchd process"`
}

// Plan is what hutch new would do, without doing it.
type Plan struct {
	Template string   `json:"template"` // "v3 (recipe @ 1a2b3c)"
	Size     string   `json:"size"`
	Worker   string   `json:"worker,omitempty"`
	Why      string   `json:"why"`
	Class    string   `json:"class,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	// Profile is the credential profile the box would take, and GitHub the
	// account it would use.
	Profile string `json:"profile"`
	GitHub  string `json:"github,omitempty"`
	// Logins are those the box would be granted. An isolated environment's box
	// gets none.
	Logins   []string `json:"logins"`
	Isolated bool     `json:"isolated,omitempty"`
	// Egress, Domains and Allow are the box's network policy.
	Egress  keys.EgressMode `json:"egress"`
	Domains []string        `json:"domains,omitempty"`
	Allow   []string        `json:"allow,omitempty"`
	// Inbound is set for a box made with another's Git work, which keeps its lock.
	Inbound InboundMode `json:"inbound,omitempty"`
	// Autonomy and DefaultAgent are what a terminal started in it would take.
	Autonomy     agents.Autonomy `json:"autonomy,omitempty"`
	DefaultAgent string          `json:"default_agent,omitempty"`
	// Withheld is what the environment asks for and the box wouldn't get.
	Withheld []ConfigSetting `json:"withheld,omitempty"`
}

// ResizeParams changes a box's size; zero values keep what it has.
type ResizeParams struct {
	ID        string `json:"id"`
	VCPUs     int    `json:"vcpus,omitempty"`
	MemMiB    int    `json:"mem_mib,omitempty"`
	DiskBytes int64  `json:"disk_bytes,omitempty"`
}

type MoveParams struct {
	ID string `json:"id"`
	To string `json:"to,omitempty"` // a worker; empty lets the scheduler choose
}

// MoveResult says how a box moved: warm (everything survived) or cold (its disk
// survived; processes restarted, agents' threads exited).
type MoveResult struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
}

// Protocol is the API's version, raised when a change breaks older CLIs or an
// older hutchd. hutchd accepts CLIs of its protocol and the one before.
const Protocol = 1

// LinkProtocol is the worker link's version; the lead accepts workers at it and
// the one before. 2: workers get no bucket key, and write through the lead
// (WorkerBucketSign, WorkerBucketPut).
const LinkProtocol = 2

// LinkHello is the lead's hello to a worker: what it speaks, its term, and the
// worker's ID from its certificate.
type LinkHello struct {
	Protocol int    `json:"protocol"`
	Term     int64  `json:"term"`
	WorkerID string `json:"worker_id"`
}

// MachineTokenParams carries the lead's address as the CLI reaches it, used
// unless machine.address is set.
type MachineTokenParams struct {
	Address string `json:"address"`
	SSH     string `json:"ssh,omitempty"` // the SSH host of the machine being added
}

type MachineLeadParams struct {
	ID      string `json:"id"`
	Address string `json:"address"` // the host workers dial to reach it
	// Self is the SSH host the CLI reaches the current lead at, kept for when
	// the lead is handed back to it.
	Self string `json:"self,omitempty"`
}

// TakeLeadParams is what a lead hands over: its database, as it stood when
// changes stopped, the master key, and the bucket.
type TakeLeadParams struct {
	DB     []byte        `json:"db"`
	Master []byte        `json:"master"`
	Bucket bucket.Config `json:"bucket"`
}

// BucketSignParams asks the lead to presign reads of the objects Get (chunks,
// and its environments' manifests), and creates of the chunks Put of box Box, which
// the worker stores at Store.
type BucketSignParams struct {
	Get   []string `json:"get,omitempty"`
	Box   string   `json:"box,omitempty"`
	Store *Store   `json:"store,omitempty"`
	Put   []string `json:"put,omitempty"`
}

// BucketPutParams has the lead write object Key of box Box, stored at Store: a
// manifest under the store, which the lead checks, or a chunk the bucket can't
// take on a presigned create.
type BucketPutParams struct {
	Box   string `json:"box"`
	Store Store  `json:"store"`
	Key   string `json:"key"`
	Data  []byte `json:"data"`
}

// LeadParams points a worker at a new lead's link address and term.
type LeadParams struct {
	Address string `json:"address"`
	Term    int64  `json:"term"`
}

type MachineRmParams struct {
	ID string `json:"id"`
	// Lost: the machine is gone. Its boxes come back elsewhere from the bucket.
	Lost bool `json:"lost,omitempty"`
	// Down: it wasn't fenced, as you say it's off; one still writing to the
	// bucket is refused.
	Down bool `json:"down,omitempty"`
}

// MachineDrainParams sets whether a machine takes new boxes.
type MachineDrainParams struct {
	ID       string `json:"id"`
	Draining bool   `json:"draining"`
}

// MachineTokenResult is a one-time enrollment token and the address to dial.
type MachineTokenResult struct {
	Token string `json:"token"`
	Lead  string `json:"lead"` // host:port
}

// Handshake is the CLI's and hutchd's protocol and version, exchanged on connecting.
type Handshake struct {
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
	// SSH is the SSH target the CLI reached the lead at, recorded if empty.
	SSH string `json:"ssh,omitempty"`
	// LeadDown is set by a worker serving its own boxes while its lead is
	// unreachable, saying so.
	LeadDown string `json:"lead_down,omitempty"`
}

// BucketInfo describes the machine's backup bucket and its health, if it has one; never its credentials.
type BucketInfo struct {
	Configured bool       `json:"configured" doc:"Whether a backup bucket is configured"`
	Name       string     `json:"name,omitempty" doc:"Bucket name"`
	Provider   string     `json:"provider,omitempty" doc:"Inferred storage provider (AWS S3, Cloudflare R2, Backblaze B2, Hetzner Object Storage, or S3-compatible)"`
	Endpoint   string     `json:"endpoint,omitempty" doc:"Custom S3-compatible endpoint URL, if any"`
	Region     string     `json:"region,omitempty" doc:"Bucket region"`
	Versioning string     `json:"versioning,omitempty" doc:"enabled, suspended, off, or unknown"`
	ObjectLock bool       `json:"object_lock" doc:"Whether S3 Object Lock is enabled"`
	LastUpload *time.Time `json:"last_upload,omitempty" doc:"Time of the last successful backup upload"`
	Healthy    bool       `json:"healthy" doc:"Whether the bucket is configured and reachable"`
	Warning    string     `json:"warning,omitempty" doc:"Warning when unconfigured, unreachable, or protection is off"`
}

// BucketKeyParams gives the lead a new access key for the bucket it has.
type BucketKeyParams struct {
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
}

// MinPassphrase is the shortest recovery passphrase accepted.
const MinPassphrase = 12

// ServerInitParams connects the server to its bucket and backs up its master key
// there, wrapped by the recovery passphrase.
type ServerInitParams struct {
	Bucket     bucket.Config `json:"bucket"`
	Passphrase string        `json:"passphrase"`
	// Address, when restoring onto a worker to promote it: the host other
	// machines dial to reach it as their lead.
	Address string `json:"address,omitempty"`
}

// GCResult counts the backup manifests and chunks removed (or eligible in a preview).
type GCResult struct {
	Manifests   int   `json:"manifests"`
	Pruned      int   `json:"pruned"` // manifests removed by retention or with no environment record
	PrunedBytes int64 `json:"pruned_bytes"`
	Chunks      int   `json:"chunks"`
	Deleted     int   `json:"deleted"`
	Bytes       int64 `json:"bytes"` // chunk bytes
}

// Config documents the machine keeps: "machine" (the machine layer) and "user"
// (the authoritative copy of the user config). Version 0 means never written.
type ConfigDoc struct {
	Name    string `json:"name"`
	Version int64  `json:"version"`
	Content string `json:"content"`
}

type Configs struct {
	Machine ConfigDoc `json:"machine"`
	User    ConfigDoc `json:"user"`
	// On holds each machine's own machine config, by machine name, over Machine.
	On map[string]ConfigDoc `json:"on,omitempty"`
}

// ConfigPutParams replaces a document if it is still at BaseVersion.
type ConfigPutParams struct {
	Name        string `json:"name"`
	On          string `json:"on,omitempty"` // with "machine": one machine's own config
	BaseVersion int64  `json:"base_version"`
	Content     string `json:"content"`
}

// ConfigPutResult holds the new document, or on a conflict the server's current one.
type ConfigPutResult struct {
	Doc      ConfigDoc `json:"doc"`
	Conflict bool      `json:"conflict,omitempty"`
}

// ConfigSetting is one key's effective value and where it came from, matching
// hutch config get/explain --json.
type ConfigSetting struct {
	Key      string `json:"key"`
	Value    any    `json:"value"`
	Display  string `json:"display"`
	Layer    string `json:"layer"`
	Source   string `json:"source,omitempty"`
	Withheld any    `json:"withheld,omitempty"`
}

// ConfigExplainResult is the effective configuration for an optional environment
// and machine, matching hutch config explain --json.
type ConfigExplainResult struct {
	Environment string          `json:"environment,omitempty"`
	Machine     string          `json:"machine,omitempty"`
	Settings    []ConfigSetting `json:"settings"`
}

// ConfigSettingOf converts a resolved config.Setting into its wire form.
func ConfigSettingOf(s config.Setting) ConfigSetting {
	return ConfigSetting{
		Key:      s.Path,
		Value:    s.Raw,
		Display:  s.String(),
		Layer:    s.Layer.String(),
		Source:   s.Source,
		Withheld: s.Withheld,
	}
}

// ExplainConfig converts a resolved config.Config into its wire form.
func ExplainConfig(c *config.Config, machine string) ConfigExplainResult {
	all := c.All()
	out := ConfigExplainResult{
		Environment: c.EnvironmentID,
		Machine:     machine,
		Settings:    make([]ConfigSetting, 0, len(all)),
	}
	for _, st := range all {
		out.Settings = append(out.Settings, ConfigSettingOf(st))
	}
	return out
}

// DoctorParams carries the default agent of the environment doctor runs in, which
// the machine's settings don't know.
type DoctorParams struct {
	DefaultAgent string `json:"default_agent,omitempty"`
}

type KeysCertParams struct {
	Host   string `json:"host"`
	Public []byte `json:"public"` // PKIX DER
}

type KeysIdentityParams struct {
	Box  string `json:"box"`
	Host string `json:"host"`
}

type KeysRefreshedParams struct {
	Adapter   string        `json:"adapter"`
	Changes   []keys.Change `json:"changes"`
	ExpiresAt time.Time     `json:"expires_at,omitempty"`
}

// WorkerSettingsParams carries the server-layer keys hutchd uses, and the bucket
// with the keys of the environments it hosts.
// Only the lead's own worker gets the bucket's key (Bucket); the others get
// BucketURLs and reach the rest of the bucket through the lead.
type WorkerSettingsParams struct {
	IdleInterval    time.Duration `json:"idle_interval"`
	ThreadInterval  time.Duration `json:"thread_interval"`
	WorkingWindow   time.Duration `json:"working_window"`
	RedrawWindow    time.Duration `json:"redraw_window"`
	EchoWindow      time.Duration `json:"echo_window"`
	Checkpoint      time.Duration `json:"checkpoint"`
	FirstCheckpoint time.Duration `json:"first_checkpoint"`
	// ChunkCache is the share of the worker's disk downloaded chunks may use, in percent.
	ChunkCache float64 `json:"chunk_cache"`
	// Refresh is half the GC grace period: older chunks are written again when reused.
	Refresh time.Duration  `json:"refresh"`
	Bucket  *bucket.Config `json:"bucket,omitempty"`
	// BucketURLs are what a worker without the key does in the bucket while it
	// may be cut off from the lead: write its heartbeat and read the lead record.
	// They last a week; the lead sends new ones daily. A worker kept away from
	// the lead longer stops writing its heartbeat.
	BucketURLs *bucket.URLs      `json:"bucket_urls,omitempty"`
	Keys       map[string][]byte `json:"keys,omitempty"` // environment ID → key
	// Overcommit above 1 turns on memory pressure handling, at these shares of the
	// worker's memory, in percent; boxes count at their peak over PeakWindow.
	Overcommit     float64       `json:"overcommit,omitempty"`
	MemoryHigh     float64       `json:"memory_high,omitempty"`
	MemoryCritical float64       `json:"memory_critical,omitempty"`
	PeakWindow     time.Duration `json:"peak_window,omitempty"`
	// DiskReserve is machine.disk_reserve in percent: boxes are frozen when free
	// disk falls below half of it, and run again once it is back above it.
	DiskReserve float64 `json:"disk_reserve,omitempty"`
	// PressureStall: memory stalls this long within a second trigger a check at once.
	PressureStall time.Duration `json:"pressure_stall,omitempty"`
	// ReconnectMax is the longest wait between a linked worker's reconnects.
	ReconnectMax time.Duration `json:"reconnect_max,omitempty"`
	// LeadCheck is how often a worker without its lead reads the lead record.
	LeadCheck time.Duration `json:"lead_check,omitempty"`
	// RegistryMirrors are persisted for standalone image builds during setup and upgrade.
	RegistryMirrors []string `json:"registry_mirrors,omitempty"`
}

// NewWorkerSettings is the part of the worker's settings that comes from config.
func NewWorkerSettings(c *config.Config) WorkerSettingsParams {
	return WorkerSettingsParams{IdleInterval: c.Duration("idle.check_interval"), ThreadInterval: c.Duration("threads.check_interval"), WorkingWindow: c.Duration("threads.working_window"), RedrawWindow: c.Duration("threads.redraw_window"), EchoWindow: c.Duration("threads.echo_window"),
		Checkpoint: c.Duration("checkpoint.interval"), FirstCheckpoint: c.Duration("checkpoint.first_after"), ChunkCache: c.Percent("machine.chunk_cache"), Refresh: c.Duration("gc.grace") / 2,
		Overcommit: c.Float("machine.overcommit"), MemoryHigh: c.Percent("machine.memory_high"), MemoryCritical: c.Percent("machine.memory_critical"),
		PeakWindow: c.Duration("machine.peak_window"), PressureStall: c.Duration("machine.pressure_stall"), DiskReserve: c.Percent("machine.disk_reserve"), ReconnectMax: c.Duration("machines.reconnect_max"),
		LeadCheck: c.Duration("machines.lead_check"), RegistryMirrors: c.List("machine.registry_mirrors")}
}

// Store places a box's backups in the bucket (see worker.Store).
type Store struct {
	Environment string `json:"project"` // the name saved boxes have it under
	Prefix      string `json:"prefix"`
	Owner       string `json:"owner,omitempty"` // the box's ownership number (durable.ManifestName)
	// Shared is the namespace of the default template a fork's source is, or
	// shares with, so the fork shares it too.
	Shared string `json:"shared,omitempty"`
}

// RestoreParams creates box ID on a worker from generation Generation in the bucket.
type RestoreParams struct {
	ID         string `json:"id"`
	Store      Store  `json:"store"`
	Generation int    `json:"generation"`
}

// Idle is a box's idle policy, resolved from its environment when the box is created.
type Idle struct {
	Timeout      time.Duration `json:"timeout"`
	CPUThreshold float64       `json:"cpu_threshold"`
}

type Box struct {
	ID          string    `json:"id"`
	Worker      string    `json:"worker,omitempty"`
	Machine     string    `json:"machine,omitempty"` // its worker's name, once there's more than one
	State       BoxState  `json:"state"`
	Image       string    `json:"image"`
	VCPUs       int       `json:"vcpus"`
	MemMiB      int       `json:"mem_mib"`
	Generation  int       `json:"generation"`
	Uploaded    int       `json:"uploaded,omitempty"` // the generation the bucket has
	Class       string    `json:"class"`
	ReachIP     string    `json:"reach_ip,omitempty"`
	Created     time.Time `json:"created"`
	Threads     []Thread  `json:"threads,omitempty"`
	Environment string    `json:"environment,omitempty"`
	// Withheld is, in the answer that made the box, what its environment's
	// hutch.toml asks for and it didn't get.
	Withheld []ConfigSetting `json:"withheld,omitempty"`
	// Warnings are what failed or was skipped when it was set up. They stay
	// with its disk: a copy or a template version of it has them too.
	Warnings []string `json:"warnings,omitempty" doc:"What failed or was skipped when the box was set up, like a failed on-create.sh. The box is usable. They stay until the box is removed, and a copy of it has them too"`
	// Profile is the credential profile its logins come from; empty for a box
	// granted none.
	Profile string `json:"profile,omitempty"`
	// GitHub is the account it uses, its environment's or the main one without a
	// environment; empty for a box without GitHub.
	GitHub string  `json:"github,omitempty"`
	Kind   BoxKind `json:"kind,omitempty"`
	Branch string  `json:"branch,omitempty"`
	Base   string  `json:"base,omitempty"`
	// Changes and Unpushed are uncommitted files and commits on no remote, from the
	// box's latest report; Added and Removed are that work's lines.
	Changes  int `json:"changes,omitempty"`
	Unpushed int `json:"unpushed,omitempty"`
	Added    int `json:"added,omitempty"`
	Removed  int `json:"removed,omitempty"`
	// Path is the laptop directory /workspace also appears at; threads start there.
	Path string `json:"path,omitempty"`
	// UID names an environment box in the bucket, kept through moves and restores
	// (empty for boxes from before it, named by ID); Owner is its ownership
	// number (durable.ManifestName).
	UID   string `json:"uid,omitempty"`
	Owner string `json:"owner,omitempty"`
	// Usage is what the box's model requests through the keys proxy came to,
	// per login, since the machine started.
	Usage []BoxUsage `json:"usage,omitempty"`
	// Network policy persisted on the box (open | deny | allowlist; inbound: proxy | locked).
	Egress  keys.EgressMode `json:"egress,omitempty"`
	Domains []string        `json:"domains,omitempty"`
	Inbound InboundMode     `json:"inbound,omitempty"`
	// Allow, from a worker, is the box's network.allow.
	Allow []string `json:"allow,omitempty"`
	// Expires is when the lead removes the box, running or asleep, with its
	// backups (set by a ttl at creation).
	Expires *time.Time `json:"expires,omitempty"`
	// ConfigVersion is the environment's config_version the box is set up with.
	ConfigVersion int `json:"config_version,omitempty"`
	// Creating is set until the box's setup, and then its on-create.sh, have
	// ended.
	Creating string `json:"creating,omitempty" doc:"Set while the box is being created: setup, where only a delete is accepted, then on_create, where commands, terminals, files and ports work too"`
	// StaleGuest, from a worker, says a fork cold booted because its template
	// version's saved memory holds an older guest. The lead refreshes the version on
	// it and clears it: it's never stored or shown.
	StaleGuest bool `json:"stale_guest,omitempty"`
	// Size, from a worker, is the disk a snapshot it just made takes. It's never
	// shown here (Snapshot.SizeBytes).
	Size int64 `json:"size_bytes,omitempty"`
	// Rev, from a worker, rises with every change of its record of the box. The
	// lead ignores a lower one than it has from that machine, and never shows it.
	Rev int64 `json:"rev,omitempty"`
}

// Snapshot is a copy of a box, kept under a name until it's deleted. Boxes start
// from it as they do from a box.
type Snapshot struct {
	Name        string    `json:"name"`
	Box         string    `json:"box,omitempty" doc:"The box it was saved from, which may be gone, or another by now"`
	Environment string    `json:"environment,omitempty"`
	Created     time.Time `json:"created"`
	SizeBytes   int64     `json:"size_bytes" doc:"The disk its files take, with what they share with its box and others"`
	VCPUs       int       `json:"vcpus"`
	MemMiB      int       `json:"mem_mib"`
	Machine     string    `json:"machine" doc:"The machine it's on, where boxes from it are made"`
	InBucket    bool      `json:"in_bucket" doc:"Whether it outlives its machine"`
}

// SnapshotParams saves Box as the snapshot Name.
type SnapshotParams struct {
	Box  string `json:"box" doc:"The box to save. A running one is saved first and runs on"`
	Name string `json:"name" doc:"The snapshot's name, which no box or other snapshot has: up to 63 lowercase letters, digits and hyphens"`
}

// BoxUsage is one login's proxied requests and tokens from one box.
type BoxUsage struct {
	Login        string    `json:"login"`
	Requests     int64     `json:"requests"`
	Errors       int64     `json:"errors,omitempty"`
	InputTokens  int64     `json:"input_tokens,omitempty"`
	OutputTokens int64     `json:"output_tokens,omitempty"`
	LastUsed     time.Time `json:"last_used"`
}

// InboundMode is who may reach a box's ports.
type InboundMode string

const (
	// InboundProxy: your clients, through hutchd's port forwarding (the default).
	InboundProxy InboundMode = "proxy"
	// InboundLocked: nobody; forwards and previews are refused.
	InboundLocked InboundMode = "locked"
)

// ParseInboundMode reads a mode as a person writes it, in any case.
func ParseInboundMode(s string) (InboundMode, error) {
	switch m := InboundMode(strings.ToLower(strings.TrimSpace(s))); m {
	case InboundProxy, InboundLocked:
		return m, nil
	}
	return "", fmt.Errorf("invalid inbound mode %q (want \"proxy\" or \"locked\")", s)
}

// BoxState is where a box's VM is, as its worker reports it.
type BoxState string

// Box.Creating's values.
const (
	CreatingSetup    = "setup"
	CreatingOnCreate = "on_create"
)

const (
	BoxRunning BoxState = "running"
	BoxAsleep  BoxState = "asleep"
	// Archived boxes keep only their disk; waking them is a cold boot.
	BoxArchived BoxState = "archived"
	// Failed boxes did not boot; they are kept so their console can be read.
	BoxFailed BoxState = "failed"
	// Crashed: recorded as running, but its VM process is gone. Only a worker's
	// own listing says it; the next report rolls the box back (Crash).
	BoxCrashed BoxState = "crashed"
)

// Sleeping reports whether a box is asleep or archived: it wakes on use.
func (s BoxState) Sleeping() bool { return s == BoxAsleep || s == BoxArchived }

// String is the state in words: whether a sleeping box still has its memory only
// decides how it wakes.
func (s BoxState) String() string {
	if s == BoxArchived {
		s = BoxAsleep
	}
	return string(s)
}

// BoxKind tells the boxes you work in from the ones Hutch keeps for templates.
type BoxKind string

const (
	// BoxWork is an ordinary box.
	BoxWork BoxKind = ""
	// The template box of an environment: where builds run and template threads work.
	BoxTemplate BoxKind = "template"
	// A frozen template version: never woken, only forked.
	BoxVersion BoxKind = "version"
	// A named copy of a box that is never started, only copied: `hutch snapshot`.
	BoxSnapshot BoxKind = "snapshot"
	// A machine's default template: the base image with every agent, asleep,
	// that boxes without an environment fork. Hidden, and rebuilt rather than moved.
	BoxDefault BoxKind = "default"
)

// Yours reports whether it's a box someone made and may want back, rather than one
// of Hutch's own.
func (k BoxKind) Yours() bool { return k == BoxWork || k == BoxSnapshot }

// RootPath is the path of the repository checked out at /workspace itself.
const RootPath = "."

// EnvironmentRepo is one repository an environment checks out.
type EnvironmentRepo struct {
	Repo string `json:"repo"`           // host/owner/name
	Path string `json:"path,omitempty"` // under /workspace; "." is /workspace itself
	Ref  string `json:"ref,omitempty"`  // empty is the default branch
}

// Environment is what templates are built for and boxes start from: its
// repositories and settings. Slug names its boxes.
type Environment struct {
	ID    string            `json:"id"` // env_<12 hex>, never changes
	Slug  string            `json:"slug"`
	Name  string            `json:"name"`
	Repos []EnvironmentRepo `json:"repos"`
	// ConfigVersion counts changes to what its boxes are set up with.
	ConfigVersion int    `json:"config_version"`
	Isolated      bool   `json:"isolated,omitempty"`
	Peaks         *Peaks `json:"peaks,omitempty"` // measured in the latest template build
	// Profile is the credential profile set on the environment; empty takes
	// the default one. BoxProfile is the one that comes
	// to, which new boxes take unless they name another, and ProfileFrom where
	// it's from.
	Profile     string        `json:"profile,omitempty"`
	BoxProfile  string        `json:"box_profile,omitempty"`
	ProfileFrom ProfileSource `json:"profile_from,omitempty"`
	// GitHub is the account its boxes use, by username; empty is none.
	GitHub string `json:"github,omitempty"`
	// GitHubNote says which account it took by default, and what that can't push
	// to, when it was just added.
	GitHubNote string `json:"github_note,omitempty"`
}

// RootRepo is the repository checked out at /workspace, "" without one.
func (e Environment) RootRepo() string {
	for _, r := range e.Repos {
		if r.Path == RootPath {
			return r.Repo
		}
	}
	return ""
}

// ProfileSource is where an environment's credential profile comes from.
type ProfileSource string

const (
	ProfileFromEnvironment ProfileSource = "environment"
	ProfileFromDefault     ProfileSource = "default"
)

// Peaks is the most memory and CPU a template build used, and the box it ran in.
type Peaks struct {
	MemMiB  int       `json:"mem_mib"`
	CPUs    float64   `json:"cpus"` // busy vCPUs
	OfVCPUs int       `json:"of_vcpus"`
	OfMiB   int       `json:"of_mib"`
	At      time.Time `json:"at"`
}

// Template is one frozen template version of an environment.
type Template struct {
	Environment string `json:"environment"`
	Version     int    `json:"version"`
	// Commits is the commit of each repository it was built from, by path.
	Commits map[string]string `json:"commits"`
	// RecipeDigest and ConfigVersion are the recipe and environment settings
	// it was built with.
	RecipeDigest string `json:"recipe_digest,omitempty"`
	// RecipeRevision is the recipe revision it was built from, 0 without one.
	RecipeRevision int       `json:"recipe_revision,omitempty"`
	ConfigVersion  int       `json:"config_version,omitempty"`
	Box            string    `json:"box"`
	VCPUs          int       `json:"vcpus"`
	MemMiB         int       `json:"mem_mib"`
	Created        time.Time `json:"created"`
	// Image is what its image was built from: the base images, pinned by digest.
	Image string `json:"image,omitempty"`
	// Agents is the agent set it was installed with (Server.agentSetKey); the
	// server compares it, so it never leaves it.
	Agents string `json:"-"`
	InUse  bool   `json:"in_use,omitempty"` // new boxes start from it
}

// RootCommit is the commit of the repository at /workspace.
func (t Template) RootCommit() string { return t.Commits[RootPath] }

// MaxSecretsSize bounds an environment's secret files together: they travel to
// a box in one message. Each counts its contents, its path and 256 bytes.
const MaxSecretsSize = 1 << 20

// Secrets are an environment's secret files; Digest identifies their contents.
type Secrets struct {
	Environment string            `json:"environment"`
	Digest      string            `json:"digest"`
	Files       []guestproto.File `json:"files,omitempty"`
	Warning     string            `json:"warning,omitempty"` // set when storing them needs the user's attention
}

// PlanParams asks what a ForkParams would make, without making it.
type PlanParams struct {
	ForkParams
	// Terminal says an agent's terminal would be started in the box: Agent's,
	// else the default one's.
	Terminal bool   `json:"terminal,omitempty"`
	Agent    string `json:"agent,omitempty"`
}

// TemplateParams describes a build: the environment's recipe and its
// repositories at Commits, in a fresh VM of the environment's size.
type TemplateParams struct {
	// Environment is its ID, slug or root repository.
	Environment string            `json:"environment"`
	Repos       []EnvironmentRepo `json:"repos,omitempty"`
	CloneURL    string            `json:"clone_url"`
	// Commits is the commit to build of each repository, by path.
	Commits      map[string]string `json:"commits,omitempty"`
	RecipeDigest string            `json:"recipe_digest,omitempty"`
	// Ref is where a new template box's branch starts: a branch, tag or commit
	// on origin. Empty is the default branch. Builds use Commits.
	Ref string `json:"ref,omitempty"`
	// Refs is that, or what to build, for each repository by path.
	Refs         map[string]string `json:"refs,omitempty"`
	VCPUs        int               `json:"vcpus"`
	MemMiB       int               `json:"mem_mib"`
	DiskBytes    int64             `json:"disk_bytes"`
	Idle         Idle              `json:"idle"`
	Credentials  []string          `json:"credentials,omitempty"`
	Profile      string            `json:"profile,omitempty"`
	Allow        []string          `json:"allow,omitempty"`
	Egress       keys.EgressMode   `json:"egress,omitempty"`
	Domains      []string          `json:"domains,omitempty"`
	BuildTimeout time.Duration     `json:"build_timeout"`
	QuietTimeout time.Duration     `json:"quiet_timeout"`
	// Recipe is the recipe, path → content. It is the Dockerfile's build context.
	Recipe map[string][]byte `json:"recipe,omitempty"`
	// Image is a published image to build from instead of the recipe's Dockerfile.
	Image string `json:"image,omitempty"`
	// Pins are the base images of the version being rebuilt, at their digests.
	Pins []string `json:"pins,omitempty"`
	// Worker pins the build to one worker: a template built for its machine class.
	Worker string `json:"worker,omitempty"`
	// Twice makes doctor build again and compare the two.
	Twice bool `json:"twice,omitempty"`
	// Agents are the agents its build installed, set when it's published, so a
	// dry run can say which one a box would lack.
	Agents []string `json:"agents,omitempty"`
}

// RootCommit is the commit to build of the repository at /workspace.
func (p TemplateParams) RootCommit() string { return p.Commits[RootPath] }

type EnvironmentParams struct {
	// Environment is its ID, slug or root repository. environment.init may
	// leave it empty and describe a new one.
	Environment string `json:"environment,omitempty"`
	// Slug, Name, Repos and Isolated are what environment.init makes a new
	// environment with.
	Slug     string            `json:"slug,omitempty"`
	Name     string            `json:"name,omitempty"`
	Repos    []EnvironmentRepo `json:"repos,omitempty"`
	Isolated bool              `json:"isolated,omitempty"`
	// Profile is the credential profile its boxes take. Empty leaves it as it
	// is for environment.init, and clears it for environment.profile.
	Profile string `json:"profile,omitempty"`
	// GitHub is the account its boxes use. Empty lets environment.init pick one that
	// can push, for a new environment, and is none for environment.github.
	GitHub string `json:"github,omitempty"`
}

// TemplateRmParams names a template version to remove. Force removes one that
// boxes were forked from.
type TemplateRmParams struct {
	Environment string `json:"environment"`
	Version     int    `json:"version"`
	Force       bool   `json:"force,omitempty"`
}

// TemplateUseParams names the template version new boxes are to start from.
type TemplateUseParams struct {
	Environment   string `json:"environment"`
	Version       int    `json:"version"`
	RestoreRecipe bool   `json:"restore_recipe,omitempty"`
}

type TemplateUseResult struct {
	Version        int  `json:"version" doc:"The version now in use"`
	RecipeDiffers  bool `json:"recipe_differs,omitempty" doc:"The version was built from another recipe than the current one"`
	RecipeRevision int  `json:"recipe_revision,omitempty" doc:"The recipe revision that made it, absent when none is kept"`
	RecipeRestored bool `json:"recipe_restored,omitempty"`
}

// UserLayer is the part of the user layer synced from a laptop: no secrets.
type UserLayer struct {
	Files     map[string][]guestproto.File `json:"files,omitempty"` // config files, by adapter
	GitName   string                       `json:"git_name,omitempty"`
	GitEmail  string                       `json:"git_email,omitempty"`
	UserSetup string                       `json:"user_setup,omitempty"` // ~/.config/hutch/user-setup.sh
}

// Credentials are one adapter's captured login files, or with a "/mcp" suffix the
// secrets split out of its MCP config.
type Credentials struct {
	Part    string            `json:"part"`
	Version int64             `json:"version"`
	Files   []guestproto.File `json:"files,omitempty"`
	Updated time.Time         `json:"updated"`
	Digest  string            `json:"digest,omitempty"` // MCP change detection without returning file contents
}

type UserState struct {
	Version     int64         `json:"version"`
	Layer       UserLayer     `json:"layer"`
	Credentials []Credentials `json:"credentials"` // files without data
}

type UserPutConfigParams struct {
	BaseVersion int64     `json:"base_version"`
	Layer       UserLayer `json:"layer"`
	// MCP secrets split out of config, by adapter; they replace each adapter's "/mcp" part.
	Secrets map[string][]guestproto.File `json:"secrets,omitempty"`
	// GatewaySecrets are remote gateway secret fields split out of config, by adapter;
	// they replace each adapter's "/gateway" part so real gateway tokens never enter boxes.
	GatewaySecrets map[string][]guestproto.File `json:"gateway_secrets,omitempty"`
	// KeepSecrets leaves the stored MCP and gateway secrets alone, for updates that don't carry them.
	KeepSecrets bool `json:"keep_secrets,omitempty"`
}

// ProviderAddParams adds a custom provider and seals its key on hutchd.
type ProviderAddParams struct {
	Name     string `json:"name"`
	Profile  string `json:"profile,omitempty"` // credential profile; "" is the default profile
	APIKey   string `json:"api_key"`           // real secret; sealed on hutchd, never returned
	BaseURL  string `json:"base_url"`          // HTTPS; the only host the key is sent to
	Protocol string `json:"protocol"`          // "anthropic", "openai", or "http"
	Header   string `json:"header,omitempty"`  // auth header the key goes in (default: Authorization: Bearer for http, X-Api-Key for anthropic)
	Env      string `json:"env,omitempty"`     // env var holding the placeholder for protocol "http" (default: <NAME>_API_KEY)
}

type AuthUseResult struct {
	Profile string   `json:"profile"`
	Restart []Thread `json:"restart"`
}

// ModelsParams names the credential profile whose models to list; "" is the default.
type ModelsParams struct {
	Profile string `json:"profile,omitempty"`
}

// CredentialProfile is a named set of logins, API keys and custom providers.
// A box takes exactly one. GitHub is apart from them (GitHubAccount).
type CredentialProfile struct {
	Name    string `json:"name"`
	Default bool   `json:"default,omitempty"`
	// DefaultAgent runs in its boxes when a thread or run names none (empty:
	// claude); Models is each agent's model when one names none, by agent.
	DefaultAgent string            `json:"default_agent,omitempty"`
	Models       map[string]string `json:"models,omitempty"`
	Created      time.Time         `json:"created"`
}

type CredentialProfilesResult struct {
	Default  string              `json:"default"`
	Profiles []CredentialProfile `json:"profiles"`
}

// ProfileParams names a profile for create, update, rm and default. Create
// takes CopyFrom (its API keys, custom providers, default agent and models,
// never OAuth logins); create and update take the defaults,
// where nil leaves a field as it is and "" clears it, and update takes Rename.
// Models changes only the agents it names; "" removes one's model.
type ProfileParams struct {
	Name         string            `json:"name"`
	CopyFrom     string            `json:"copy_from,omitempty"`
	Rename       string            `json:"rename,omitempty"`
	DefaultAgent *string           `json:"default_agent,omitempty"`
	Models       map[string]string `json:"models,omitempty"`
}

// GitHubAccount is a GitHub account hutchd is signed in to, known by its
// username. GitName and GitEmail are its boxes' commit identity.
type GitHubAccount struct {
	Login    string    `json:"login"`
	Main     bool      `json:"main,omitempty"`
	GitName  string    `json:"git_name"`
	GitEmail string    `json:"git_email"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"` // its last sign-in
}

// GitHubAccounts is every account; boxes without an environment use Main.
type GitHubAccounts struct {
	Main     string          `json:"main"`
	Accounts []GitHubAccount `json:"accounts"`
}

// GitHubSignIn is the account a sign-in was for, and the environments without an
// account that it linked.
type GitHubSignIn struct {
	GitHubAccount
	Linked []string `json:"linked"`
}

// GitHubParams names an account for update, rm and main; update sets the fields
// that aren't nil. Add takes only Token.
type GitHubParams struct {
	Login    string  `json:"login,omitempty"`
	Token    string  `json:"token,omitempty"`
	GitName  *string `json:"git_name,omitempty"`
	GitEmail *string `json:"git_email,omitempty"`
}

// AuthEntry reports the non-secret status and health of one stored login,
// API key, custom provider, or synced remote gateway credential.
type AuthEntry struct {
	Name    string `json:"name"`
	Adapter string `json:"adapter,omitempty"`
	// Profile is the credential profile it's in; empty for a gateway
	// credential, which comes from the user layer and goes with every profile.
	Profile   string    `json:"profile,omitempty"`
	Kind      string    `json:"kind"`   // "oauth", "api_key", "provider", "gateway"
	Active    bool      `json:"active"` // selected for agents that use one credential at a time
	Health    string    `json:"health"` // "valid", "expiring", "expired", "revoked", "api_key", "missing"
	Protocol  string    `json:"protocol,omitempty"`
	Env       string    `json:"env,omitempty"`
	BaseURL   string    `json:"base_url,omitempty"`
	Hosts     []string  `json:"hosts,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	Updated   time.Time `json:"updated,omitempty"`
	Detail    string    `json:"detail,omitempty"`
	// Account is the sign-in's account label or the API key's masked suffix.
	Account string `json:"account,omitempty"`
	// Linked is the environments a sign-in to GitHub (gh) linked to the account.
	Linked []string `json:"linked,omitempty"`
}

type AuthOAuthStartParams struct {
	Adapter string `json:"adapter"`
	Profile string `json:"profile,omitempty"`
}

type AuthOAuthStartResult struct {
	SessionID               string           `json:"session_id"`
	Flow                    agents.OAuthFlow `json:"flow"`
	UserCode                string           `json:"user_code,omitempty"`
	VerificationURI         string           `json:"verification_uri,omitempty"`
	VerificationURIComplete string           `json:"verification_uri_complete,omitempty"`
	AuthorizeURL            string           `json:"authorize_url,omitempty"`
	ExpiresAt               time.Time        `json:"expires_at"`
}

type AuthOAuthCompleteParams struct {
	SessionID   string `json:"session_id"`
	CallbackURL string `json:"callback_url,omitempty"` // for pkce flow: pasted redirect URL or auth code
}

type AuthUsageResult struct {
	Usage []keys.Usage `json:"usage"`
}

// MCPOAuthSignIn is the non-secret status of one host-side MCP server OAuth sign-in.
type MCPOAuthSignIn struct {
	Name        string    `json:"name"`
	Profile     string    `json:"profile"`
	EndpointURL string    `json:"endpoint_url"`
	ResourceURL string    `json:"resource_url"`
	Hosts       []string  `json:"hosts"`
	Health      string    `json:"health"` // "valid", "expiring", "expired", "revoked"
	ExpiresAt   time.Time `json:"expires_at,omitempty"`
	Updated     time.Time `json:"updated,omitempty"`
	Scope       string    `json:"scope,omitempty"`
}

type MCPOAuthListParams struct {
	Profile string `json:"profile,omitempty"`
}

type MCPOAuthListResult struct {
	Profile string           `json:"profile"`
	SignIns []MCPOAuthSignIn `json:"sign_ins"`
}

type MCPOAuthStartParams struct {
	Profile      string `json:"profile,omitempty"`
	URL          string `json:"url"`
	Name         string `json:"name,omitempty"`
	RedirectURI  string `json:"redirect_uri,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	Scope        string `json:"scope,omitempty"`
}

type MCPOAuthStartResult struct {
	SessionID    string    `json:"session_id"`
	Name         string    `json:"name"`
	Profile      string    `json:"profile"`
	ResourceURL  string    `json:"resource_url"`
	AuthorizeURL string    `json:"authorize_url"`
	RedirectURI  string    `json:"redirect_uri"`
	ExpiresAt    time.Time `json:"expires_at"`
}

type MCPOAuthLogoutParams struct {
	Profile string `json:"profile,omitempty"`
	Name    string `json:"name"`
}

// MCPServer is the non-secret view of one shared MCP server in a profile.
type MCPServer struct {
	Name        string          `json:"name"`
	Profile     string          `json:"profile"`
	Grant       string          `json:"grant"`
	Transport   string          `json:"transport"` // http, sse, or stdio
	URL         string          `json:"url,omitempty"`
	Command     string          `json:"command,omitempty"`
	Args        []string        `json:"args,omitempty"`
	HeaderNames []string        `json:"header_names,omitempty"`
	EnvNames    []string        `json:"env_names,omitempty"`
	KeyHosts    []string        `json:"key_hosts,omitempty"`
	KeyHeaders  []string        `json:"key_headers,omitempty"`
	Environment string          `json:"environment,omitempty"`
	SignIn      *MCPOAuthSignIn `json:"sign_in,omitempty"`
	Created     time.Time       `json:"created,omitempty"`
	Updated     time.Time       `json:"updated,omitempty"`
}

type MCPListParams struct {
	Profile     string `json:"profile,omitempty"`
	Environment string `json:"environment,omitempty"`
}

type MCPListResult struct {
	Profile string      `json:"profile"`
	Servers []MCPServer `json:"servers"`
}

// MCPPutParams creates or updates a shared MCP server. Headers (http, sse) or Env (stdio),
// when sent, replace the saved secrets, and a name sent with a blank value keeps its saved value;
// left out, they're kept.
type MCPPutParams struct {
	Profile     string            `json:"profile,omitempty"`
	Name        string            `json:"name"`
	Transport   string            `json:"transport,omitempty"` // http (default for url), sse, or stdio (default for command)
	URL         string            `json:"url,omitempty"`
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	KeyHosts    []string          `json:"key_hosts,omitempty"`
	KeyHeaders  []string          `json:"key_headers,omitempty"`
	Environment string            `json:"environment,omitempty"`
}

type MCPRmParams struct {
	Profile string `json:"profile,omitempty"`
	Name    string `json:"name"`
}

// MCPFoundServer is an MCP server discovered in a synced agent config file.
type MCPFoundServer struct {
	Name        string   `json:"name"`
	Agent       string   `json:"agent"`
	File        string   `json:"file"`
	Transport   string   `json:"transport"` // http, sse, or stdio
	URL         string   `json:"url,omitempty"`
	Command     string   `json:"command,omitempty"`
	Args        []string `json:"args,omitempty"`
	HeaderNames []string `json:"header_names,omitempty"`
	EnvNames    []string `json:"env_names,omitempty"`
	OAuth       bool     `json:"oauth,omitempty"`
	Added       bool     `json:"added,omitempty"`
}

type MCPFoundParams struct {
	Profile string `json:"profile,omitempty"`
	Agent   string `json:"agent,omitempty"`
}

type MCPFoundResult struct {
	Profile string           `json:"profile"`
	Servers []MCPFoundServer `json:"servers"`
}

type MCPPromoteParams struct {
	Profile     string `json:"profile,omitempty"`
	Agent       string `json:"agent"`
	Name        string `json:"name"`
	File        string `json:"file,omitempty"`
	Environment string `json:"environment,omitempty"`
}

type MCPPromoteResult struct {
	Server    MCPServer `json:"server"`
	OAuthHint bool      `json:"oauth_hint,omitempty"`
}

// ModelList is the models one login or custom provider offers, or with kind
// "agent", an agent with no login yet.
type ModelList struct {
	Name     string `json:"name"` // the login ("claude", "codex:work"), provider ("provider/openrouter") or agent
	Kind     string `json:"kind"` // oauth, api_key, provider or agent
	Protocol string `json:"protocol,omitempty"`
	// Agents are the agents that can use this login or provider.
	Agents []string `json:"agents"`
	// Source is where the list came from: "agent" (the agent's own list
	// command), "catalog" (other agents' own lists, for an agent with none, like
	// Claude Code), "provider" (the provider's model list) or "adapter" (the
	// adapter's models, when none is available; Note says why).
	Source string  `json:"source"`
	Note   string  `json:"note,omitempty"`
	Models []Model `json:"models"`
}

// Model is a model ID as --model takes it, and the agents that can run it.
type Model struct {
	ID     string   `json:"id"`
	Agents []string `json:"agents"`
}

type ModelsResult struct {
	// Providers is the same models grouped by the provider that serves them.
	Providers []ModelProvider `json:"providers"`
	Lists     []ModelList     `json:"lists"`
}

// ModelProvider is the models one provider offers, built-in or custom, and
// the agents that can run each. Source and Note are as on ModelList.
type ModelProvider struct {
	Name     string  `json:"name"`
	Label    string  `json:"label,omitempty"`
	Custom   bool    `json:"custom,omitempty"`
	Protocol string  `json:"protocol,omitempty"`
	Source   string  `json:"source"`
	Note     string  `json:"note,omitempty"`
	Models   []Model `json:"models"`
}

// Provider is where model requests go, with the status of its credentials in
// one profile. No secret is in it beyond the last four characters of a key.
type Provider struct {
	Name   string `json:"name"`
	Label  string `json:"label,omitempty"`
	Custom bool   `json:"custom,omitempty"`
	// KeySet is whether the profile holds an API key for the provider.
	KeySet  bool   `json:"key_set"`
	KeyHint string `json:"key_hint,omitempty"` // the key in use: its last four characters
	// Keys are every key the profile holds for the provider, told apart by
	// their last four characters, one of them in use.
	Keys       []ProviderKey `json:"keys,omitempty"`
	KeyUpdated time.Time     `json:"key_updated,omitempty"`
	KeyURL     string        `json:"key_url,omitempty"` // where to get a key (built-in)
	KeyEnv     string        `json:"key_env,omitempty"` // the variable boxes see it in
	Hosts      []string      `json:"hosts,omitempty"`
	// Protocol and BaseURL are a custom provider's.
	Protocol string `json:"protocol,omitempty"`
	BaseURL  string `json:"base_url,omitempty"`
	// SignIns are the subscription accounts signed in to the provider.
	SignIns []ProviderSignIn `json:"sign_ins"`
	// Agents can use the provider, natively or by its endpoint.
	Agents []ProviderAgent `json:"agents"`
	// DefaultFor are the agents whose default provider it is.
	DefaultFor []string `json:"default_for"`
}

// ProviderSignIn is one account signed in to a provider, and the agents that
// use it (Codex and OpenCode share ChatGPT accounts).
type ProviderSignIn struct {
	Account   string    `json:"account,omitempty"`
	Agents    []string  `json:"agents"`
	Active    bool      `json:"active"`
	Health    string    `json:"health"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
}

// ProviderAgent is an agent that can use a provider. Native agents reach it
// with the credential kinds named ("key", "sign-in"); the others are pointed
// at its endpoint and need a key.
type ProviderAgent struct {
	Name        string   `json:"name"`
	Native      bool     `json:"native"`
	Credentials []string `json:"credentials,omitempty"`
}

// AgentCredential describes an agent's default route in the profile.
type AgentCredential struct {
	Name       string `json:"name"`
	Provider   string `json:"provider,omitempty"`
	Credential string `json:"credential,omitempty"` // "sign-in" or "key"
	Account    string `json:"account,omitempty"`
	Protocol   string `json:"protocol,omitempty"` // endpoint routes only
}

type ProvidersResult struct {
	Profile    string            `json:"profile"`
	Providers  []Provider        `json:"providers"`
	Agents     []AgentCredential `json:"agents"`
	MCPSignIns []MCPOAuthSignIn  `json:"mcp_sign_ins,omitempty"`
}

// ProviderRPCParams identifies a provider operation over the CLI connection.
type ProviderRPCParams struct {
	Credential string `json:"credential,omitempty"`
	Name       string `json:"name"`
	Profile    string `json:"profile,omitempty"`
	Agent      string `json:"agent,omitempty"`
	Account    string `json:"account,omitempty"`
	Provider   string `json:"provider,omitempty"`
	APIKey     string `json:"api_key,omitempty"`
	Hint       string `json:"hint,omitempty"`
	BaseURL    string `json:"base_url,omitempty"`
	Protocol   string `json:"protocol,omitempty"`
	Header     string `json:"header,omitempty"`
	Env        string `json:"env,omitempty"`
}

// ProviderKey is one of a provider's API keys; no more of it than the end is shown.
type ProviderKey struct {
	Hint   string `json:"hint"`
	Active bool   `json:"active"`
}

// ProviderKeyUseParams selects which of a provider's keys is in use.
type ProviderKeyUseParams struct {
	Hint    string `json:"hint"`
	Profile string `json:"profile,omitempty"`
}

// ProviderKeyParams seals a provider's API key and makes it the one in use.
type ProviderKeyParams struct {
	APIKey  string `json:"api_key"` // real secret; sealed on hutchd, never returned
	Profile string `json:"profile,omitempty"`
}

// ProviderOAuthParams starts a sign-in to a provider. Agent picks which of
// the agents that sign in to it runs the flow; empty is the first.
type ProviderOAuthParams struct {
	Agent   string `json:"agent,omitempty"`
	Profile string `json:"profile,omitempty"`
}

// ProviderSignInParams selects an account for a provider's agent.
type ProviderSignInParams struct {
	Agent   string `json:"agent,omitempty"`
	Account string `json:"account,omitempty"`
	Profile string `json:"profile,omitempty"`
}

// AgentProviderParams sets an agent's default provider in a profile.
type AgentProviderParams struct {
	Credential string `json:"credential,omitempty"`
	Provider   string `json:"provider"`
	Profile    string `json:"profile,omitempty"`
}

type FilesParams struct {
	ID         string           `json:"id"`
	Files      guestproto.Files `json:"files"`
	Generation int              `json:"generation,omitempty"` // required when keeping workspace edits
}

type ThreadOpParams struct {
	ID string              `json:"id"`
	Op guestproto.ThreadOp `json:"op"`
}

type AttachParams struct {
	ID   string `json:"id"`
	N    int    `json:"n"`
	Rows int    `json:"rows"`
	Cols int    `json:"cols"`
}

// DialParams opens a stream to a port on a box's loopback: after a guestproto "ok"
// response, raw bytes.
type DialParams struct {
	ID   string `json:"id"`
	Port int    `json:"port"`
}

type RenameParams struct {
	ID    string `json:"id"`
	NewID string `json:"new_id"`
	Store *Store `json:"store,omitempty"`
	// Archived: also a box without memory, which a template version can't be.
	Archived bool `json:"archived,omitempty"`
	// With Generation, only the box made at Created and still asleep at that one.
	Created    time.Time `json:"created,omitzero"`
	Generation int       `json:"generation,omitempty"`
}

// Means reports whether p means the box made at created and saved as generation.
func (p RenameParams) Means(created time.Time, generation int) bool {
	return p.Generation == 0 || p.Generation == generation && p.Created.Equal(created)
}

// SetStoreParams gives box ID, asleep and without one, its place in the bucket.
type SetStoreParams struct {
	ID    string `json:"id"`
	Store Store  `json:"store"`
}

// A Thread is a terminal in a box running an agent or a command, as the box last
// reported it (threads.md).
type Thread struct {
	Box      string          `json:"box"`
	N        int             `json:"n"`
	Agent    string          `json:"agent,omitempty"` // empty for a command
	Autonomy agents.Autonomy `json:"autonomy,omitempty"`
	Title    string          `json:"title"`
	Created  time.Time       `json:"created"`
	State    ThreadStatus    `json:"state,omitempty"`
	Dir      string          `json:"dir,omitempty"` // where it started, when the box reports it
	// Unread: it stopped working while nobody was looking at it.
	Unread bool `json:"unread,omitempty"`
}

// ThreadTarget names one thread, with a new name for rename.
type ThreadTarget struct {
	Box   string `json:"box"`
	N     int    `json:"n"`
	Title string `json:"title,omitempty"`
	// Restart has a resume restart an agent that's still running, in a new
	// terminal that replaces its own.
	Restart bool `json:"restart,omitempty"`
}

// BoxProfileParams moves a box to another credential profile.
type BoxProfileParams struct {
	ID      string `json:"id"`
	Profile string `json:"profile"`
}

// BoxProfileResult is a box moved to a credential profile. One that's asleep
// gets the profile's logins when it wakes.
type BoxProfileResult struct {
	Box     string `json:"box"`
	Profile string `json:"profile"`
	Asleep  bool   `json:"asleep,omitempty"`
	// Restart is the terminals whose agents are running, with the login they
	// started with in memory until they're restarted (a resume with restart).
	Restart []Thread `json:"restart"`
}

// ThreadStatus is what a thread is doing.
type ThreadStatus string

const (
	ThreadWorking ThreadStatus = "working"
	ThreadWaiting ThreadStatus = "waiting"
	ThreadExited  ThreadStatus = "exited"
	// ThreadVerifying: the agent's turn ended and hutchd runs the environment's
	// verify.sh before telling you; the server sets it, the box never reports it.
	ThreadVerifying ThreadStatus = "verifying"
)

// ThreadBusy reports whether a thread is under way rather than wanting you.
func ThreadBusy(state ThreadStatus) bool { return state == ThreadWorking || state == ThreadVerifying }

// Report is sent by hutchd after each activity check and after it puts a box to sleep.
type Report struct {
	Boxes []BoxReport `json:"boxes"`
	Disk  Disk        `json:"disk"`
	// Uploading counts boxes with saves not yet in the bucket; a worker isn't
	// stopped until it's zero.
	Uploading int `json:"uploading"`
	// The worker's memory in MiB, and, under overcommit, "high" when it asks the
	// server to move a working box off it, and the boxes it slept at critical.
	MemTotal     int             `json:"mem_total,omitempty"`
	MemAvailable int             `json:"mem_available,omitempty"`
	Load         *LoadAvg        `json:"load,omitempty"`
	MemPressure  *MemoryPressure `json:"mem_pressure,omitempty"`
	Pressure     string          `json:"pressure,omitempty"`
	ForceSlept   []string        `json:"force_slept,omitempty"`
	// DiskPaused and DiskResumed are the boxes the worker froze, and let run
	// again, since its last report, as its disk filled and emptied.
	DiskPaused  []string `json:"disk_paused,omitempty"`
	DiskResumed []string `json:"disk_resumed,omitempty"`
	// WokeCold records successful cold wakes after the machine refused its saved memory.
	WokeCold []ColdWake `json:"woke_cold,omitempty"`
	Crashed  []Crash    `json:"crashed,omitempty"`
	// Usage is what the worker's keys proxy counted for its boxes since it
	// started; the lead shows it in hutch auth usage.
	Usage []keys.Usage `json:"usage,omitempty"`
}

// ColdWake names a box whose processes restarted, and why its saved memory was refused.
type ColdWake struct {
	Box    string `json:"box"`
	Reason string `json:"reason"`
}

// Crash is a box whose VM died and was rolled back to its save from Since
// (asleep or archived), or failed when it had none.
type Crash struct {
	Box   string    `json:"box"`
	State BoxState  `json:"state"`
	Since time.Time `json:"since"`
	How   string    `json:"how"` // how its VM ended, in a few words
	// Slept: it was asleep, and its last save was lost to a power cut.
	Slept bool `json:"slept,omitempty"`
	// Kept: its files are as they were, and only its programs ended.
	Kept bool `json:"kept,omitempty"`
	// Repaired: but for what couldn't be saved of a damaged disk.
	Repaired bool `json:"repaired,omitempty"`
}

type BoxReport struct {
	Box        Box                   `json:"box"`
	Threads    []ThreadState         `json:"threads,omitempty"`
	LastActive time.Time             `json:"last_active"`
	Git        *guestproto.GitStatus `json:"git,omitempty"`
	// MemMiB is the host memory the box's VM holds now; PeakMiB its highest
	// over the peak window.
	MemMiB  int `json:"mem_mib,omitempty"`
	PeakMiB int `json:"peak_mib,omitempty"`
}

type ThreadState struct {
	N          int          `json:"n"`
	State      ThreadStatus `json:"state"`
	LastOutput time.Time    `json:"last_output"`
	Bell       time.Time    `json:"bell"`             // when it last rang the bell
	Viewed     bool         `json:"viewed,omitempty"` // a client shows it now
	// What its window carries (guestproto.ThreadStatus).
	Agent    string          `json:"agent,omitempty"`
	Autonomy agents.Autonomy `json:"autonomy,omitempty"`
	Prompt   string          `json:"prompt,omitempty"`
	Name     string          `json:"name,omitempty"`
	Created  time.Time       `json:"created"`
	Title    string          `json:"title,omitempty"`
	Dir      string          `json:"dir,omitempty"`
}

// WorkerThreadsParams reports a box's thread states when they change.
type WorkerThreadsParams struct {
	Box     string        `json:"box"`
	Threads []ThreadState `json:"threads"`
}

// An Event is one change: a box (without its threads) or thread as it is now, a
// worker, or a box, thread, or worker removed.
type Event struct {
	Type   EventType `json:"type"`
	Box    *Box      `json:"box,omitempty"`
	Thread *Thread   `json:"thread,omitempty"`
	Worker *Worker   `json:"worker,omitempty"`
	// Operation is a long operation's new state.
	Operation *Operation `json:"operation,omitempty"`
	// Finished is how a finished event's task ended, with Thread the thread.
	Finished *Finished `json:"finished,omitempty"`
	// Upgrade is a machine-upgrade progress or skipped event.
	Upgrade *UpgradeEvent `json:"upgrade,omitempty"`
	// MachineThreshold is a machine crossing or recovering from a pressure or disk threshold.
	MachineThreshold *MachineThresholdEvent `json:"machine_threshold,omitempty"`
	// ID and N name what was removed; ID and Usage, whose usage changed.
	ID    string     `json:"id,omitempty"`
	N     int        `json:"n,omitempty"`
	Usage []BoxUsage `json:"usage,omitempty"`
}

// EventType says what an Event carries.
type EventType string

const (
	EventBox           EventType = "box"
	EventBoxRemoved    EventType = "box_removed"
	EventThread        EventType = "thread"
	EventThreadRemoved EventType = "thread_removed"
	EventWorker        EventType = "worker"
	EventWorkerRemoved EventType = "worker_removed"
	// EventAlert is an agent wanting you: it rang the bell or exited while no
	// one looked. Sent once, never part of the state.
	EventAlert EventType = "alert"
	// EventFinished is an agent's task ending (Thread, Finished): it exited, or
	// its turn ended and the verify loop, if it checked the turn, settled. Sent
	// once, never part of the state.
	EventFinished EventType = "finished"
	// EventSynced follows the current state when a stream starts.
	EventSynced EventType = "synced"
	// EventUsage is a box's new usage (ID, Usage), at most every UsageEvery.
	EventUsage EventType = "usage"
	// EventOperation is a long operation as it is now, sent as it starts and
	// when it ends; a stream also starts with the running ones.
	EventOperation EventType = "operation"
	// EventUpgrade reports progress and skipped machines during a fleet upgrade.
	EventUpgrade EventType = "upgrade"
	// EventMachineThreshold reports a machine crossing or recovering from a memory pressure or disk threshold.
	EventMachineThreshold EventType = "machine_threshold"
)

// MachineThresholdEvent describes a machine crossing or recovering from a pressure or disk threshold.
type MachineThresholdEvent struct {
	WorkerID  string  `json:"worker_id"`
	Machine   string  `json:"machine"`
	Resource  string  `json:"resource"`  // "memory_pressure" or "disk"
	State     string  `json:"state"`     // "high" or "recovered"
	Value     float64 `json:"value"`     // current PSI some_avg10 or disk used %
	Threshold float64 `json:"threshold"` // trigger threshold (%)
	Detail    string  `json:"detail"`
}

// UpgradeEvent describes one step of a fleet upgrade on /v1/events.
type UpgradeEvent struct {
	Operation string `json:"operation,omitempty"`
	Version   string `json:"version"`
	Machine   string `json:"machine,omitempty"`
	WorkerID  string `json:"worker_id,omitempty"`
	Status    string `json:"status"` // started, checkpointing, upgrading, upgraded, skipped, done, error
	Detail    string `json:"detail,omitempty"`
}

// WorkerUpgradeParams is sent by the lead on a WorkerUpgrade stream before the
// .tar.gz bundle bytes.
type WorkerUpgradeParams struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
}

// WorkerUpgradeResult is written back on the WorkerUpgrade stream before the
// worker restarts itself.
type WorkerUpgradeResult struct {
	Version      string `json:"version,omitempty"`
	GuestChanged bool   `json:"guest_changed,omitempty"`
	Error        string `json:"error,omitempty"`
}

// UpgradeSkipped names an unreachable or un-upgraded worker and why.
type UpgradeSkipped struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// UpgradeResult is the outcome of POST /v1/upgrade.
type UpgradeResult struct {
	Version        string           `json:"version"`
	Upgraded       []string         `json:"upgraded"`
	Skipped        []UpgradeSkipped `json:"skipped,omitempty"`
	LeadRestarting bool             `json:"lead_restarting"`
}

// Finished is how a task ended: Verify is passed, failed, pending (CI still
// running when verify.ci_timeout passed) or none (nothing was checked), and
// Attempts how many times the checks ran in the round.
type Finished struct {
	Verify   string `json:"verify"`
	Attempts int    `json:"attempts"`
}

// A finished event's Verify.
const (
	VerifyPassed  = "passed"
	VerifyFailed  = "failed"
	VerifyPending = "pending"
	VerifyNone    = "none"
)

// UsageEvery is how often a busy box's usage events come at most.
const UsageEvery = 10 * time.Second

type ThreadParams struct {
	Box      string          `json:"box"`
	Agent    string          `json:"agent,omitempty"`
	Cmd      string          `json:"cmd,omitempty"`
	Prompt   string          `json:"prompt,omitempty"`
	Autonomy agents.Autonomy `json:"autonomy,omitempty"`
	Model    string          `json:"model,omitempty"`    // passed through the adapter's model setting; empty for its default
	Provider string          `json:"provider,omitempty"` // named custom provider configured via hutch auth provider add
	// Profile is the credential profile whose provider and defaults a check
	// before the box exists uses; a box's own profile wins once it does.
	Profile string `json:"profile,omitempty"`
	// Environment is, likewise, the one the box will be in.
	Environment string `json:"environment,omitempty"`
	// Resume continues this agent session, from Files written first (hutch cloud).
	Resume string            `json:"resume,omitempty"`
	Files  []guestproto.File `json:"files,omitempty"`
	// Dir is where the thread starts, within the box's Path (default: Path).
	Dir  string `json:"dir,omitempty"`
	Rows int    `json:"rows,omitempty"`
	Cols int    `json:"cols,omitempty"`
}

type SendParams struct {
	Box     string `json:"box"`
	N       int    `json:"n"`
	Message string `json:"message"`
}

type Worker struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Class    string    `json:"class"`
	Version  string    `json:"version"`
	Online   bool      `json:"online"`
	LastSeen time.Time `json:"last_seen"`
	CPUs     int       `json:"cpus,omitempty"`
	MemMiB   int       `json:"mem_mib,omitempty"`
	Arch     string    `json:"arch,omitempty"`
	// Classes are the machine classes it restores warm; Class, the newest, is new boxes'.
	Classes []string `json:"classes,omitempty"`
	Disk    Disk     `json:"disk"`
	Boxes   []Box    `json:"boxes,omitempty"`
	// ReservedMiB is the memory its awake boxes reserve, and UsedMiB what its
	// last report found in use; set by the server.
	ReservedMiB int  `json:"reserved_mib,omitempty"`
	UsedMiB     int  `json:"used_mib,omitempty"`
	Gone        bool `json:"gone,omitempty"` // removed; its boxes restore elsewhere
	// Draining workers take no new boxes.
	Draining bool `json:"draining,omitempty"`
	// Lead is the machine whose hutchd leads; the others are linked workers.
	Lead bool `json:"lead,omitempty"`
	// Link is the worker's link protocol, from its hello.
	Link int `json:"link,omitempty"`
	// SSH is the host it was added with, which a fence reaches it through.
	SSH string `json:"ssh,omitempty"`
	// NoBoxes: set up to only coordinate (hutch setup --no-boxes); it has no
	// box runtime.
	NoBoxes bool `json:"no_boxes,omitempty"`
	// Load is the machine's CPU load averages from /proc/loadavg.
	Load *LoadAvg `json:"load,omitempty"`
	// MemPressure is the machine's Linux PSI memory stall percentages from /proc/pressure/memory.
	MemPressure *MemoryPressure `json:"mem_pressure,omitempty"`
}

// LoadAvg is a machine's 1-, 5-, and 15-minute CPU load averages.
type LoadAvg struct {
	Load1  float64 `json:"load1"`
	Load5  float64 `json:"load5"`
	Load15 float64 `json:"load15"`
}

// MemoryPressure is Linux PSI memory stall percentages (0-100).
type MemoryPressure struct {
	SomeAvg10 float64 `json:"some_avg10"`
	FullAvg10 float64 `json:"full_avg10"`
}

// WorkerMetricsParams carries a periodic host metric sample from worker to lead.
type WorkerMetricsParams struct {
	At           time.Time       `json:"at"`
	Disk         Disk            `json:"disk"`
	MemTotal     int             `json:"mem_total,omitempty"`
	MemAvailable int             `json:"mem_available,omitempty"`
	Load         *LoadAvg        `json:"load,omitempty"`
	MemPressure  *MemoryPressure `json:"mem_pressure,omitempty"`
}

// WorkerMetricSample is one historical telemetry reading for a machine.
type WorkerMetricSample struct {
	At          time.Time       `json:"at"`
	Load        *LoadAvg        `json:"load,omitempty"`
	MemPressure *MemoryPressure `json:"mem_pressure,omitempty"`
	MemTotalMiB int             `json:"mem_total_mib,omitempty"`
	MemUsedMiB  int             `json:"mem_used_mib,omitempty"`
	Disk        Disk            `json:"disk"`
}

// WorkerMetricsResponse is returned by GET /v1/workers/{id}/metrics.
type WorkerMetricsResponse struct {
	WorkerID string               `json:"worker_id"`
	Samples  []WorkerMetricSample `json:"samples"`
}

// Disk is a worker's data volume, in bytes.
type Disk struct {
	Total   int64   `json:"total,omitempty"`
	Free    int64   `json:"free,omitempty"`
	Used    int64   `json:"used,omitempty"`
	UsedPct float64 `json:"used_pct,omitempty"`
}

// GVisorClass reports whether a machine class is gVisor's: such a machine's boxes
// take memory as they use it, their size a cap.
func GVisorClass(class string) bool { return strings.Contains(class, "/gvisor-") }

// FirecrackerClass reports whether class is a Firecracker machine class.
func FirecrackerClass(class string) bool { return strings.Contains(class, "/fc-") }

// DefaultImage is the image environments without a Dockerfile use.
const DefaultImage = "base"

// DefaultImageRef is how an environment's Dockerfile names the default image (FROM it).
// Builds on the machine take it from the machine's own copy, never a registry.
const DefaultImageRef = "ghcr.io/mouizahmed/hutch-default"

// ImageBuildParams builds image Name: from a Dockerfile in Files (the build
// context), from a published image Ref, or with neither, Hutch's default image.
type ImageBuildParams struct {
	Name       string            `json:"name"`
	Files      map[string][]byte `json:"files,omitempty"`
	Ref        string            `json:"ref,omitempty"`
	CacheBytes int64             `json:"cache_bytes"`
	// Pins are base images ("ref@sha256:…") to use at those digests.
	Pins []string `json:"pins,omitempty"`
	// Reuse keeps an existing image of that name instead of building it again.
	Reuse bool `json:"reuse,omitempty"`
	// NoCache reruns Dockerfile steps; doctor uses a separate temporary image name.
	NoCache bool `json:"no_cache,omitempty"`
}

type Image struct {
	Name    string    `json:"name"`
	Sources []string  `json:"sources"` // base images, pinned by digest
	Built   time.Time `json:"built"`
}

type BootParams struct {
	ID        string          `json:"id"`
	Image     string          `json:"image"`
	VCPUs     int             `json:"vcpus"`
	MemMiB    int             `json:"mem_mib"`
	DiskBytes int64           `json:"disk_bytes,omitempty"`
	Worker    string          `json:"worker,omitempty"`
	Idle      Idle            `json:"idle"`
	Allow     []string        `json:"allow,omitempty"` // private host:port targets the box may reach
	Egress    keys.EgressMode `json:"egress,omitempty"`
	Domains   []string        `json:"domains,omitempty"` // allowed DNS domains when Egress is allowlist
	Store     *Store          `json:"store,omitempty"`
	Creating  bool            `json:"creating,omitempty"` // set by the server: it's being created until box.created
	// Credentials are the logins the box is granted, as for a fork. Unset (null)
	// grants all of them; an empty list grants none.
	Credentials []string `json:"credentials"`
	// Profile is the credential profile the grants are in; empty is the
	// default profile.
	Profile string `json:"profile,omitempty"`
	// Agents makes it a box to work in, with every agent: of the default image,
	// a fork of the machine's default template; of another, installed at boot.
	// Without it, a boot is just the image (and the user layer).
	Agents bool `json:"agents,omitempty"`
	// TTL, like 1h, is how long the box lives before the lead removes it.
	TTL string `json:"ttl,omitempty"`
}

// ForkParams forks Source, or with Environment the environment's newest template version,
// then checks out Base (empty: the repo's default branch) on branch hutch/<id>.
type ForkParams struct {
	// WorkFrom uses the running box's environment template and copies its Git work.
	WorkFrom string `json:"work_from,omitempty"`
	// FromWorktree is the branch of WorkFrom's worktree to copy instead of /workspace.
	FromWorktree string `json:"from_worktree,omitempty"`
	Source       string `json:"source,omitempty"`
	Environment  string `json:"environment,omitempty"`
	Base         string `json:"base,omitempty"`
	ID           string `json:"id"`
	Idle         Idle   `json:"idle"`
	// Logins the box gets ("*": all), resolved from the environment's grants.
	// Unset (null) keeps a fork's source's; an empty list grants none.
	Credentials []string `json:"credentials"`
	// Profile is the credential profile they're in: empty keeps a fork's
	// source's, or takes the environment's or the default.
	Profile string          `json:"profile,omitempty"`
	Allow   []string        `json:"allow,omitempty"`
	Egress  keys.EgressMode `json:"egress,omitempty"`
	Domains []string        `json:"domains,omitempty"` // allowed DNS domains when Egress is allowlist
	Store   *Store          `json:"store,omitempty"`   // set by the server
	Path    string          `json:"path,omitempty"`
	Worker  string          `json:"worker,omitempty"` // the machine to place it on (hutch new --on)
	// FreshGuest, set by the server for a fork of a template version, makes the
	// worker cold boot the fork with its own hutch-guest when the version's
	// saved memory holds an older guest protocol.
	FreshGuest bool `json:"fresh_guest,omitempty"`
	// Creating, set by the server, is as BootParams'.
	Creating bool `json:"creating,omitempty"`
	// Snapshot, set by the server, makes a snapshot of Source, which isn't started.
	Snapshot bool `json:"snapshot,omitempty"`
	// With Environment, Branch makes the box take over an existing branch at Commit
	// instead of starting hutch/<id> (hutch cloud), with Delta applied. With a
	// Source in an environment, it names the fork's new branch (default hutch/<id>).
	Branch string `json:"branch,omitempty"`
	Commit string `json:"commit,omitempty"`
	Delta  *Delta `json:"delta,omitempty"`
	// TTL, like 1h, is how long the box lives before the lead removes it.
	TTL string `json:"ttl,omitempty"`
	// VCPUs and MemMiB resize a copy of Source; unset keeps the source's.
	VCPUs  int `json:"vcpus,omitempty"`
	MemMiB int `json:"mem_mib,omitempty"`
	// Inbound, set by the server for a copy, is its source's inbound setting.
	Inbound InboundMode `json:"-"`
}

// Delta is local work a box starts with: commits origin lacks, as a bundle of
// HEAD; staged and unstaged changes, as binary diffs; and untracked files, or a
// whole directory outside an environment, as a tar extracted into /workspace.
type Delta struct {
	Bundle   []byte `json:"bundle,omitempty"`
	Staged   []byte `json:"staged,omitempty"`
	Unstaged []byte `json:"unstaged,omitempty"`
	Files    []byte `json:"files,omitempty"`
}

func (d *Delta) Size() int {
	if d == nil {
		return 0
	}
	return len(d.Bundle) + len(d.Staged) + len(d.Unstaged) + len(d.Files)
}

type IDParams struct {
	ID string `json:"id"`
}

// RmParams removes a box. Without Force, a box whose latest report has
// uncommitted files or unpushed commits is refused.
type RmParams struct {
	ID    string `json:"id"`
	Force bool   `json:"force,omitempty"`
}

// RemoveParams has a machine remove its copy of box ID, if that is the box
// meant: names are used again, and a copy may be another's or newer.
type RemoveParams struct {
	ID          string `json:"id"`
	Environment string `json:"environment,omitempty"` // its storage namespace
	UID         string `json:"uid,omitempty"`
	Owner       string `json:"owner,omitempty"` // no copy with a higher ownership number
	// Gen: only a copy at this owner still asleep at this generation.
	Gen      int  `json:"gen,omitempty"`
	Creating bool `json:"creating,omitempty"` // only a box still being created
}

// Means reports whether p means b, as its machine has it. Boxes stored nowhere
// are Hutch's own, and go by name.
func (p RemoveParams) Means(b Box) bool {
	switch {
	case p.ID != b.ID || p.Creating && b.Creating == "":
		return false
	case p.Gen > 0:
		return p.UID == b.UID && p.Owner == b.Owner && p.Gen == b.Generation && b.State.Sleeping()
	case p.UID == "" || b.UID == "":
		return true
	// The lead's record of a box outside an environment names none.
	case p.UID != b.UID || b.Environment != "" && p.Environment != b.Environment:
		return false
	}
	return !durable.OwnerLess(p.Owner, b.Owner)
}

type EnvironmentRmParams struct {
	Environment string `json:"environment"`
	Force       bool   `json:"force,omitempty"`
}

// DeletePlan describes the effects and current blockers of a deletion.
type DeletePlan struct {
	Goes    []string `json:"goes"`
	Lost    []string `json:"lost"`
	Blocked string   `json:"blocked"`
}

func (p *DeletePlan) Error() string {
	if p.Blocked != "" {
		return p.Blocked
	}
	return strings.Join(p.Lost, " ")
}

// RmResult says, in a sentence, what of a deleted box or template version is
// still to be freed, and when. It's empty when all of it is.
type RmResult struct {
	Pending string `json:"pending,omitempty"`
}

type ExecParams struct {
	ID   string   `json:"id"`
	Argv []string `json:"argv"`
	User string   `json:"user,omitempty"`
	Dir  string   `json:"dir,omitempty"`
	Env  []string `json:"env,omitempty"`
	// Timeout is how many seconds the command may run, 0 for no limit. The
	// caller's own limit applies too; this one holds in a copy of the box.
	Timeout int `json:"timeout,omitempty"`
}

// DetachParams starts a command that keeps running after the call returns.
type DetachParams struct {
	ExecParams
	Stdin      []byte `json:"stdin,omitempty"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
}

// CommandParams names a detached command of a box.
type CommandParams struct {
	Box string `json:"box"`
	ID  string `json:"id"`
}

// Command statuses.
const (
	CommandRunning  = "running"
	CommandExited   = "exited"
	CommandTimedOut = "timed_out"
	CommandFailed   = "failed" // it could not run; Error says why
)

// Command is a detached command: its status, and its output up to a bound.
// Env and stdin are never kept.
type Command struct {
	ID        string     `json:"id"`
	Box       string     `json:"box"`
	Status    string     `json:"status"`
	ExitCode  int        `json:"exit_code"`
	Stdout    string     `json:"stdout"`
	Stderr    string     `json:"stderr"`
	Truncated bool       `json:"truncated"` // an output stream hit the bound and the rest was dropped
	Error     string     `json:"error,omitempty"`
	Started   time.Time  `json:"started"`
	Finished  *time.Time `json:"finished,omitempty"`
}

// RunningCommand identifies an exec that depends on the current lead.
type RunningCommand struct {
	Box        string `json:"box"`
	Executable string `json:"executable"`
	ID         string `json:"id,omitempty"` // detached commands only
}

type PTYParams struct {
	ID   string   `json:"id"`
	Argv []string `json:"argv"`
	User string   `json:"user,omitempty"`
	Term string   `json:"term,omitempty"`
	Rows int      `json:"rows"`
	Cols int      `json:"cols"`
}

type ConsoleParams struct {
	ID     string `json:"id"`
	Follow bool   `json:"follow,omitempty"`
}

// MachineLogsParams reads a machine's hutchd log, newest lines last. Lines
// bounds how many (default 200, at most 1000). Since is a duration like 10m or
// an RFC 3339 time. Follow keeps sending new lines until the caller goes away.
type MachineLogsParams struct {
	ID     string `json:"id,omitempty"` // the worker, when asked of the lead
	Lines  int    `json:"lines,omitempty"`
	Since  string `json:"since,omitempty"`
	Follow bool   `json:"follow,omitempty"`
}

// RunParams describes a headless structured agent run inside a box.
type RunParams struct {
	ID        string          `json:"id"`
	Agent     string          `json:"agent,omitempty"`
	Prompt    string          `json:"prompt"`
	Autonomy  agents.Autonomy `json:"autonomy,omitempty"`
	Model     string          `json:"model,omitempty"`
	SessionID string          `json:"session_id,omitempty"`
	Dir       string          `json:"dir,omitempty"`
	Provider  string          `json:"provider,omitempty"` // named custom provider (hutch auth provider add)
}

// APIToken is a scoped bearer token for the HTTP/JSON API and MCP endpoint.
type APIToken struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Scopes      []string   `json:"scopes"`
	Boxes       []string   `json:"boxes,omitempty"`
	Environment string     `json:"environment,omitempty"`
	Profiles    []string   `json:"profiles,omitzero" doc:"Credential profiles whose logins the token may give boxes. Absent: every profile. Empty: none."`
	Session     bool       `json:"session,omitempty"`
	Created     time.Time  `json:"created"`
	Expires     *time.Time `json:"expires,omitempty"`
	LastUsed    *time.Time `json:"last_used,omitempty"`
}

// HasScope reports whether the token grants scope ("admin" implies all scopes).
func (t *APIToken) HasScope(scope string) bool {
	if t == nil {
		return false
	}
	for _, s := range t.Scopes {
		if s == "admin" || s == scope {
			return true
		}
	}
	return false
}

// AllowsBox reports whether the token may access boxID (empty Boxes allows all).
func (t *APIToken) AllowsBox(boxID string) bool {
	if t == nil {
		return false
	}
	if len(t.Boxes) == 0 {
		return true
	}
	for _, b := range t.Boxes {
		if b == boxID {
			return true
		}
	}
	return false
}

// AllowsEnvironment reports whether the token may access environment (empty Environment allows all).
func (t *APIToken) AllowsEnvironment(environment string) bool {
	if t == nil {
		return false
	}
	if t.Environment == "" {
		return true
	}
	return environment != "" && t.Environment == environment
}

type TokenCreateParams struct {
	Name        string   `json:"name"`
	Scopes      []string `json:"scopes,omitempty" doc:"Token scopes: admin (implies all), boxes:read, boxes:write, exec, run, events, logins. Without admin, granting box logins requires logins and an explicit credentials list."`
	Boxes       []string `json:"boxes,omitempty"`
	Environment string   `json:"environment,omitempty" doc:"Optional environment slug or canonical repo (host/owner/repo); restricts the token to that environment's boxes and events."`
	// Profiles: nil allows every credential profile, and empty none.
	Profiles []string `json:"profiles,omitzero" doc:"Optional credential profiles whose logins the token may give boxes; unset allows every profile, and [] none. Not for admin tokens."`
	TTL      string   `json:"ttl,omitempty"`
}

type TokenCreateResult struct {
	Token  APIToken `json:"token"`
	Secret string   `json:"secret"`
}

// WebhookEvents are the events a webhook can ask for; one with none gets all.
var WebhookEvents = []string{"created", "asleep", "awake", "removed", "failed", "attention", "finished"}

// Webhook is an endpoint the lead sends events to, signed with a secret that
// is shown only when it's added.
type Webhook struct {
	ID      string    `json:"id"`
	URL     string    `json:"url"`
	Events  []string  `json:"events"`
	Created time.Time `json:"created"`
	// The last delivery attempt: when, the endpoint's HTTP status (0 when it
	// didn't answer), and its error, empty when it succeeded.
	LastAt     *time.Time `json:"last_at,omitempty"`
	LastStatus int        `json:"last_status,omitempty"`
	LastError  string     `json:"last_error,omitempty"`
}

type WebhookAddParams struct {
	URL    string   `json:"url"`
	Events []string `json:"events,omitempty"`
	// Secret signs deliveries; empty for one made up and returned once.
	Secret string `json:"secret,omitempty"`
}

type WebhookAddResult struct {
	Webhook Webhook `json:"webhook"`
	Secret  string  `json:"secret"`
}

// PortShare is a revocable link to one box port on the preview listener. Its
// key is returned only when it's created.
type PortShare struct {
	ID       string     `json:"id"`
	Box      string     `json:"box"`
	Port     int        `json:"port"`
	Created  time.Time  `json:"created"`
	Expires  time.Time  `json:"expires"`
	LastUsed *time.Time `json:"last_used,omitempty"`
}

type ShareCreateParams struct {
	Box  string `json:"box"`
	Port int    `json:"port"`
	// ExpiresIn is a duration such as 24h or 7d: 24h when empty, at most 30d.
	ExpiresIn string `json:"expires_in,omitempty" doc:"How long the link works, such as 1h, 24h or 7d (default 24h, at most 30d)"`
}

type ShareCreateResult struct {
	Share PortShare `json:"share"`
	// URL opens the port for anyone who has it; Path is the same link without
	// its origin, for a caller that reaches the preview listener by another name.
	URL  string `json:"url" doc:"The share link on the preview listener; shown only now"`
	Path string `json:"path" doc:"The share link's path and query, for building it on another origin"`
}

type ShareListParams struct {
	Box string `json:"box"`
}

type ShareRmParams struct {
	Box string `json:"box"`
	ID  string `json:"id"`
}

type APIInfoResult struct {
	Listen        string `json:"listen,omitempty"`
	PreviewListen string `json:"preview_listen,omitempty"`
	WebEnabled    bool   `json:"web_enabled"`
	Active        bool   `json:"active"`
	Version       string `json:"version"`
}

type WebLoginResult struct {
	Code          string    `json:"code"`
	Listen        string    `json:"listen"`
	PreviewListen string    `json:"preview_listen,omitempty"`
	ExpiresAt     time.Time `json:"expires_at"`
	// TailnetURL is the console on the lead's tailnet node, when it's running.
	TailnetURL string `json:"tailnet_url,omitempty"`
}

// Tailnet states.
const (
	TailnetOff          = "off"
	TailnetStarting     = "starting"
	TailnetNeedsLogin   = "needs_login"
	TailnetNeedsApprove = "needs_machine_auth"
	TailnetRunning      = "running"
	TailnetStopped      = "stopped"
	TailnetError        = "error"
)

// TailnetStatus is the lead's embedded Tailscale node. It never carries the
// auth key, only whether one is stored.
type TailnetStatus struct {
	State         string   `json:"state" doc:"off, starting, needs_login (open auth_url to approve), needs_machine_auth (approve the device in the tailnet's admin console), running, stopped or error"`
	Hostname      string   `json:"hostname,omitempty" doc:"The node's name on the tailnet, kept across lead handovers"`
	DNSName       string   `json:"dns_name,omitempty" doc:"The node's MagicDNS name, like hutch-homelab.tail1234.ts.net"`
	IPs           []string `json:"ips,omitempty" doc:"The node's tailnet addresses"`
	URL           string   `json:"url,omitempty" doc:"The Hutch Console on the tailnet, when running: https://<name>/ when the tailnet has HTTPS certificates, else http://<name>:<port>/"`
	AuthURL       string   `json:"auth_url,omitempty" doc:"Where to approve this node, while it needs a login"`
	ControlURL    string   `json:"control_url,omitempty" doc:"The coordination server, when not Tailscale's (Headscale)"`
	AuthKeyStored bool     `json:"auth_key_stored" doc:"Whether an auth key is stored, sealed; the key itself is never returned"`
	Error         string   `json:"error,omitempty" doc:"Why the node isn't running, if it failed"`
}

// TailnetUpParams joins the lead to a tailnet: with an auth key, or without one
// by approving the node at the returned auth_url.
type TailnetUpParams struct {
	AuthKey    string `json:"auth_key,omitempty" doc:"A Tailscale or Headscale auth key; stored sealed, never returned. Omit to approve the node in a browser"`
	ControlURL string `json:"control_url,omitempty" doc:"The coordination server, like https://headscale.example.com; empty for Tailscale's"`
}

type NetworkParams struct {
	ID      string          `json:"id"`
	Egress  keys.EgressMode `json:"egress"`
	Domains []string        `json:"domains,omitempty"`
	Allow   []string        `json:"allow,omitempty"` // network.allow
}

// NotifyTestResult is the outcome of a test notification: notify.command, when
// set, and a Web Push to every subscribed device.
type NotifyTestResult struct {
	OK       bool             `json:"ok" doc:"Whether notify.command, if it ran, exited 0 and every push was accepted or its device dropped"`
	Command  bool             `json:"command" doc:"Whether notify.command is set and ran"`
	ExitCode int              `json:"exit_code"`
	Stdout   string           `json:"stdout"`
	Stderr   string           `json:"stderr"`
	Error    string           `json:"error,omitempty"`
	Push     NotifyPushResult `json:"push"`
}

// NotifyPushResult is how a notification's Web Push went.
type NotifyPushResult struct {
	Devices int      `json:"devices" doc:"Subscribed devices it was sent to"`
	Sent    int      `json:"sent" doc:"Pushes the push service accepted"`
	Dropped int      `json:"dropped" doc:"Devices dropped because the push service said their subscription is gone (404 or 410)"`
	Errors  []string `json:"errors,omitempty" doc:"Why the other pushes failed, one per device"`
}

// PushInfo is this machine's Web Push setup: the VAPID public key a browser
// subscribes with, and the subscribed devices.
type PushInfo struct {
	PublicKey string       `json:"public_key" doc:"The VAPID public key (uncompressed P-256 point, base64url): a browser's pushManager.subscribe applicationServerKey"`
	Devices   []PushDevice `json:"devices"`
}

// PushDevice is a browser subscribed to Web Push. Its subscription's keys and
// endpoint are kept sealed and never returned.
type PushDevice struct {
	ID        string     `json:"id" doc:"push_ and the first 16 hex digits of the SHA-256 of the subscription's endpoint"`
	Name      string     `json:"name"`
	Service   string     `json:"service" doc:"The push service's host, like fcm.googleapis.com or web.push.apple.com"`
	Created   time.Time  `json:"created"`
	LastAt    *time.Time `json:"last_at,omitempty" doc:"When a push to it was last tried"`
	LastError string     `json:"last_error,omitempty" doc:"Why the last push failed, if it did"`
}

// PushSubscribeParams is a browser's PushSubscription (its toJSON()) and a
// name for the device.
type PushSubscribeParams struct {
	Name     string   `json:"name,omitempty" doc:"What to call the device, like iPhone; Browser when empty"`
	Endpoint string   `json:"endpoint" doc:"The push service URL; https only"`
	Keys     PushKeys `json:"keys"`
}

// PushKeys are a subscription's keys, base64url.
type PushKeys struct {
	P256DH string `json:"p256dh" doc:"The browser's P-256 public key"`
	Auth   string `json:"auth" doc:"The 16-byte authentication secret"`
}

// SecretsDigest identifies a set of secret files by their paths and contents.
func SecretsDigest(files []guestproto.File) string {
	sorted := append([]guestproto.File(nil), files...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Path != sorted[j].Path {
			return sorted[i].Path < sorted[j].Path
		}
		return bytes.Compare(sorted[i].Data, sorted[j].Data) < 0
	})
	h := sha256.New()
	var num [24]byte
	for _, f := range sorted {
		h.Write([]byte(f.Path))
		h.Write([]byte{0})
		h.Write(strconv.AppendInt(num[:0], int64(len(f.Data)), 10))
		h.Write([]byte{0})
		h.Write(f.Data)
	}
	var sum [sha256.Size]byte
	return hex.EncodeToString(h.Sum(sum[:0]))
}

// MaxBoxBatch is how many boxes one call makes at most.
const MaxBoxBatch = 20

// BoxBatch is what became of each box of a call that made several, in order.
type BoxBatch struct {
	Boxes []BatchedBox `json:"boxes"`
}

// BatchedBox is one box of a batch: the box and its terminal, or why it wasn't made.
type BatchedBox struct {
	Name        string  `json:"name"`
	Box         *Box    `json:"box,omitempty"`
	Thread      *Thread `json:"thread,omitempty"`
	ThreadError string  `json:"thread_error,omitempty"`
	Error       string  `json:"error,omitempty"`
}

// BoxBatchParams is box.batch: count boxes, each booted as Boot or copied as
// Fork says, with a terminal as Thread says. Name is their prefix.
type BoxBatchParams struct {
	Count  int           `json:"count"`
	Name   string        `json:"name,omitempty"`
	Boot   *BootParams   `json:"boot,omitempty"`
	Fork   *ForkParams   `json:"fork,omitempty"`
	Thread *ThreadParams `json:"thread,omitempty"`
}

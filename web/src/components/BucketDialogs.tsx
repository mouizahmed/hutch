import { useState, type ReactNode } from "react";
import { CheckboxButton, CheckboxField, Input, Label, TextField } from "react-aria-components";
import { ModalFrame } from "./Modals";
import { PixelSelect } from "./PixelSelect";
import { Spinner } from "./Loading";
import { PixelCheck as Check } from "./PixelIcons";
import { api, APIError, type BucketBlocker, type BucketInfo } from "../lib/api";
import { blockerRoute, bucketConfig, bucketProvider, bucketProviders, passphraseProblem, sentence, type BucketForm } from "../lib/bucket";
import { useAction } from "../lib/hooks";
import { routeToPath, type Route } from "../lib/routes";

export type BucketDialogName = "setup" | "change" | "disconnect" | "key" | "passphrase" | "check";

/** Where the things in the way of leaving a bucket are dealt with. */
export interface BlockerLinks {
  boxes: readonly string[];
  onNavigate: (route: Route) => void;
  onOpenOperation: (id: string) => void;
}

export function BucketDialog({ name, ...props }: { name: BucketDialogName } & Props) {
  if (name === "setup") return <SetUp {...props} />;
  if (name === "change") return <SetUp {...props} change />;
  if (name === "disconnect") return <Disconnect {...props} />;
  if (name === "key") return <ReplaceKey {...props} />;
  if (name === "passphrase") return <ChangePassphrase {...props} />;
  return <CheckPassphrase {...props} />;
}

interface Props {
  bucket: BucketInfo;
  links: BlockerLinks;
  onChanged: () => void;
  /** The bucket was changed or disconnected: answer is how it is now. */
  onSwitched: (answer: BucketInfo) => void;
  onClose: () => void;
}

/** A form that stays, with what was typed, until its request succeeds. */
function FormDialog({
  title,
  cli,
  submit,
  working,
  ready,
  run,
  done,
  doneTitle,
  links,
  back,
  onClose,
  children,
}: {
  title: string;
  /** The title once it's done, if title still says what's left to do. */
  doneTitle?: string | undefined;
  /** For a change that can be refused for what's in the way. */
  links?: BlockerLinks | undefined;
  cli: string;
  submit: string;
  working: string;
  ready: boolean;
  /** False when there is more to fill in. */
  run: () => Promise<boolean>;
  done: ReactNode;
  back?: (() => void) | undefined;
  onClose: () => void;
  children: ReactNode;
}) {
  const { busy, error, setError, run: act } = useAction();
  const [finished, setFinished] = useState(false);
  const [blockers, setBlockers] = useState<BucketBlocker[] | null>(null);
  return (
    <ModalFrame title={finished ? (doneTitle ?? title) : title} footerHint={cli} dismissable={false} onClose={() => !busy && onClose()}>
      {blockers && links ? (
        <Refused blockers={blockers} links={links} onBack={() => setBlockers(null)} onClose={onClose} />
      ) : finished ? (
        <div className="ui-form">
          <div role="status" className="space-y-2 text-ui-body text-ink-2">
            {done}
          </div>
          <div className="flex justify-end">
            <button type="button" autoFocus onClick={onClose} className="ui-button-primary px-4">
              Done
            </button>
          </div>
        </div>
      ) : (
        <form
          autoComplete="off"
          onSubmit={(e) => {
            e.preventDefault();
            if (!ready || busy) return;
            void act("That didn't work. Try again.", async () => {
              try {
                setFinished(await run());
              } catch (err) {
                if (!(err instanceof APIError && err.blockers)) throw err;
                setBlockers(err.blockers);
              }
            });
          }}
        >
          <fieldset disabled={busy} className="ui-form min-w-0">
            {children}
            {error && (
              <div role="alert" className="rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-ui-body break-words text-err">
                {sentence(error)}
              </div>
            )}
            {busy && (
              <div role="status" className="flex items-center gap-2 text-ui-body text-ink-2">
                <Spinner />
                {working}
              </div>
            )}
            <div className="flex justify-end gap-2">
              <button
                type="button"
                onClick={() => {
                  setError(null);
                  (back ?? onClose)();
                }}
                className="ui-button-secondary px-4"
              >
                {back ? "Back" : "Cancel"}
              </button>
              <button type="submit" disabled={!ready || busy} className="ui-button-primary px-4 disabled:opacity-45">
                {submit}
              </button>
            </div>
          </fieldset>
        </form>
      )}
    </ModalFrame>
  );
}

function Refused({
  blockers,
  links,
  onBack,
  onClose,
}: {
  blockers: BucketBlocker[];
  links: BlockerLinks;
  onBack: () => void;
  onClose: () => void;
}) {
  const link = "text-ui-meta text-ink underline";
  return (
    <div className="ui-form">
      <p role="alert" className="text-ui-body text-err">
        Nothing was changed. First:
      </p>
      <ul className="max-h-[50vh] divide-y-2 divide-bg overflow-y-auto">
        {blockers.map((b) => {
          const route = blockerRoute(b, links.boxes);
          const name = b.kind === "operation" ? "Operation" : b.name;
          return (
            <li key={`${b.kind} ${b.name} ${b.reason}`} className="py-2.5 text-ui-body">
              <div className="flex items-baseline justify-between gap-3">
                <span className="min-w-0 font-mono font-medium break-words text-ink">{name}</span>
                {route && (
                  <a
                    href={routeToPath(route)}
                    className={link}
                    onClick={(e) => {
                      if (e.metaKey || e.ctrlKey || e.shiftKey) return;
                      e.preventDefault();
                      onClose();
                      links.onNavigate(route);
                    }}
                  >
                    Open {route.page}
                  </a>
                )}
                {b.kind === "operation" && (
                  <button
                    type="button"
                    className={`${link} cursor-pointer`}
                    onClick={() => {
                      onClose();
                      links.onOpenOperation(b.name);
                    }}
                  >
                    View log
                  </button>
                )}
              </div>
              <p className="text-ink-2">{sentence(b.reason)}</p>
            </li>
          );
        })}
      </ul>
      <div className="flex justify-end gap-2">
        <button type="button" onClick={onClose} className="ui-button-secondary px-4">
          Close
        </button>
        <button type="button" autoFocus onClick={onBack} className="ui-button-primary px-4">
          Back
        </button>
      </div>
    </div>
  );
}

function Field({
  label,
  value,
  onChange,
  secret = false,
  placeholder,
  hint,
  autoFocus = false,
}: {
  label: string;
  value: string;
  onChange: (v: string) => void;
  secret?: boolean;
  placeholder?: string;
  hint?: string;
  autoFocus?: boolean;
}) {
  return (
    <TextField value={value} onChange={onChange} type={secret ? "password" : "text"} autoFocus={autoFocus}>
      <Label className="ui-label">{label}</Label>
      {/* new-password keeps the browser from filling in this site's login. */}
      <Input className="ui-input w-full" autoComplete={secret ? "new-password" : "off"} spellCheck={false} placeholder={placeholder ?? ""} />
      {hint && <p className="mt-1 text-ui-meta text-ink-3">{hint}</p>}
    </TextField>
  );
}

/** A new passphrase, typed twice, and the tick that it's saved. */
function useNewPassphrase() {
  const [passphrase, setPassphrase] = useState("");
  const [again, setAgain] = useState("");
  const [saved, setSaved] = useState(false);
  return {
    passphrase,
    ready: !!passphrase && !!again && saved,
    check() {
      const problem = passphraseProblem(passphrase, again);
      if (problem) throw new Error(problem);
    },
    fields: (
      <>
        <p className="text-ui-body text-ink-2">
          The recovery passphrase opens the backups on a new machine. Hutch doesn't store it: without it nobody can read them, so keep it
          somewhere safe that isn't this machine.
        </p>
        <Field label="Recovery passphrase" value={passphrase} onChange={setPassphrase} secret autoFocus hint="At least 12 characters." />
        <Field label="Passphrase again" value={again} onChange={setAgain} secret />
        <CheckboxField isSelected={saved} onChange={setSaved}>
          <CheckboxButton className="group flex cursor-pointer items-center gap-2.5 text-ui-body text-ink">
            <span className="flex h-5 w-5 shrink-0 items-center justify-center rounded-[2px] border border-line-strong bg-bg text-transparent group-data-focus-visible:border-accent group-data-selected:text-accent">
              <Check className="h-4 w-4" />
            </span>
            I've saved the passphrase
          </CheckboxButton>
        </CheckboxField>
      </>
    ),
  };
}

function KeysLink({ href, children }: { href: string | undefined; children: string }) {
  if (!href) return null;
  return (
    <a href={href} target="_blank" rel="noreferrer" className="text-ui-meta text-ink underline">
      {children}
    </a>
  );
}

const command = (c: string) => <code className="font-mono text-ink">{c}</code>;

const restarting = "hutchd is restarting. Running boxes keep running.";

/** Sets up the first bucket, or changes to another. */
function SetUp({ bucket, links, onChanged, onSwitched, onClose, change = false }: Props & { change?: boolean }) {
  const [old] = useState(bucket.name);
  const [providerName, setProviderName] = useState("AWS S3");
  const provider = bucketProvider(providerName);
  const [form, setForm] = useState<BucketForm>({ region: provider.region, endpoint: "", name: "", accessKey: "", secretKey: "" });
  const set = (key: keyof BucketForm) => (v: string) => setForm((f) => ({ ...f, [key]: v }));
  const [step, setStep] = useState<1 | 2>(1);
  const pass = useNewPassphrase();
  const config = bucketConfig(provider, form);

  const action = change ? "Change bucket" : "Set up backups";
  return (
    <FormDialog
      title={`${action} · ${step} of 2`}
      doneTitle={change ? "Bucket changed" : "Backups are set up"}
      links={change ? links : undefined}
      cli={change ? "CLI: hutch machine bucket --change" : "CLI: hutch machine bucket"}
      submit={step === 1 ? "Next" : action}
      working="Checking the bucket and writing the first backup…"
      ready={step === 1 ? !!(config.name && config.region && config.access_key && config.secret_key && (!provider.endpoint || config.endpoint)) : pass.ready}
      back={step === 2 ? () => setStep(1) : undefined}
      onClose={onClose}
      run={async () => {
        if (step === 1) {
          setStep(2);
          return false;
        }
        pass.check();
        const answer = await api.setBucket(config, pass.passphrase, change);
        if (change) onSwitched(answer);
        else onChanged();
        return true;
      }}
      done={
        <>
          <p className="text-ink">Everything durable now goes to {config.name}, encrypted.</p>
          {change ? (
            <p>
              {restarting} Then your boxes upload again. Keep {old} until the Backups tab says they're all there: it's left as it is.
            </p>
          ) : (
            <p>Your boxes are uploading now. The Backups tab shows how many are backed up.</p>
          )}
          <p>
            A browser can't save the details a restore needs. Run {command("hutch machine bucket")} once on your computer.
          </p>
        </>
      }
    >
      {step === 1 ? (
        <>
          {change && (
            <p className="text-ui-body text-ink-2">
              Your boxes upload again, to the new bucket. <span className="font-mono text-ink">{old}</span> is left as it is: keep it
              until everything is uploaded.
            </p>
          )}
          <div>
            <div className="ui-label">Provider</div>
            <PixelSelect
              value={providerName}
              ariaLabel="Provider"
              mono={false}
              options={bucketProviders.map((p) => ({ value: p.name, label: p.name === "S3-compatible" ? "Another S3-compatible" : p.name }))}
              onChange={(name) => {
                setProviderName(name);
                setForm((f) => ({ ...f, region: bucketProvider(name).region, endpoint: "" }));
              }}
            />
            <KeysLink href={provider.keys}>Where to make its access keys</KeysLink>
          </div>
          {provider.endpoint && <Field label="Endpoint" value={form.endpoint} onChange={set("endpoint")} {...provider.endpoint} />}
          {provider.regionField && <Field value={form.region} onChange={set("region")} {...provider.regionField} />}
          <Field label="Bucket" value={form.name} onChange={set("name")} hint="An empty bucket. Hutch doesn't create it." />
          <Field label="Access key" value={form.accessKey} onChange={set("accessKey")} />
          <Field label="Secret key" value={form.secretKey} onChange={set("secretKey")} secret />
        </>
      ) : (
        pass.fields
      )}
    </FormDialog>
  );
}

function Disconnect({ bucket, links, onSwitched, onClose }: Props) {
  const [old] = useState(bucket.name ?? "");
  const [typed, setTyped] = useState("");
  return (
    <FormDialog
      title="Disconnect bucket"
      doneTitle="Bucket disconnected"
      links={links}
      cli="CLI: hutch machine bucket --disconnect"
      submit="Disconnect"
      working="Disconnecting the bucket…"
      ready={typed === old}
      onClose={onClose}
      run={async () => {
        onSwitched(await api.disconnectBucket());
        return true;
      }}
      done={
        <>
          <p className="text-ink">The machine has no backup bucket now.</p>
          <p>
            {restarting} Nothing was deleted from {old}.
          </p>
        </>
      }
    >
      <p className="text-ui-body text-ink-2">
        Losing this machine would then lose its boxes and templates. Nothing is deleted from{" "}
        <span className="font-mono text-ink">{old}</span>. hutchd restarts, and running boxes keep running.
      </p>
      <Field label="The bucket's name" value={typed} onChange={setTyped} autoFocus hint={`Type ${old} to disconnect it.`} />
    </FormDialog>
  );
}

function ReplaceKey({ bucket, onChanged, onClose }: Props) {
  const [accessKey, setAccessKey] = useState("");
  const [secretKey, setSecretKey] = useState("");
  const keys = bucketProvider(bucket.provider).keys;
  return (
    <FormDialog
      title="Replace key"
      cli="CLI: hutch machine bucket --key"
      submit="Replace key"
      working="Checking the new key against the bucket…"
      ready={!!(accessKey.trim() && secretKey.trim())}
      onClose={onClose}
      run={async () => {
        await api.replaceBucketKey(accessKey.trim(), secretKey.trim());
        onChanged();
        return true;
      }}
      done={
        <>
          <p className="text-ink">The machine uses the new key.</p>
          <p>Revoke the old key at your provider: until then, any copy of it still works.</p>
          <KeysLink href={keys}>Where its keys are</KeysLink>
          <p>Saved bucket details on your computers still hold the old key. Run {command("hutch machine bucket")} on each.</p>
        </>
      }
    >
      <p className="text-ui-body text-ink-2">
        A new key for <span className="font-mono text-ink">{bucket.name}</span>. It must be able to read, write, list and delete there.
      </p>
      <KeysLink href={keys}>Where to make one</KeysLink>
      <Field label="Access key" value={accessKey} onChange={setAccessKey} autoFocus />
      <Field label="Secret key" value={secretKey} onChange={setSecretKey} secret />
    </FormDialog>
  );
}

function ChangePassphrase({ bucket, onChanged, onClose }: Props) {
  const pass = useNewPassphrase();
  return (
    <FormDialog
      title="Change passphrase"
      cli="CLI: hutch machine bucket --passphrase"
      submit="Change passphrase"
      working="Locking the machine's key with the new passphrase…"
      ready={pass.ready}
      onClose={onClose}
      run={async () => {
        pass.check();
        await api.setBucketPassphrase(pass.passphrase);
        onChanged();
        return true;
      }}
      done={
        <>
          <p className="text-ink">The recovery passphrase is changed.</p>
          <p>Saved bucket details on your computers still open with the old one. Run {command("hutch machine bucket")} on each.</p>
          <p>If the old passphrase leaked, replace the access key too, and revoke the old key at your provider.</p>
          {bucket.versioning !== "off" && <p>If the bucket keeps versions, older ones still hold the key locked with the old passphrase.</p>}
        </>
      }
    >
      {pass.fields}
    </FormDialog>
  );
}

function CheckPassphrase({ onClose }: Props) {
  const [passphrase, setPassphrase] = useState("");
  return (
    <FormDialog
      title="Check passphrase"
      cli="CLI: hutch machine bucket --check-passphrase"
      submit="Check"
      working="Checking it against the bucket's keys…"
      ready={!!passphrase}
      onClose={onClose}
      run={async () => {
        const { ok } = await api.checkBucketPassphrase(passphrase);
        if (!ok) throw new Error("That isn't the recovery passphrase. Try again, or set a new one with Change passphrase.");
        return true;
      }}
      done={<p className="text-ink">That's the recovery passphrase.</p>}
    >
      <Field label="Recovery passphrase" value={passphrase} onChange={setPassphrase} secret autoFocus />
    </FormDialog>
  );
}

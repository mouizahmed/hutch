import { useState, type ReactNode } from "react";
import { CheckboxButton, CheckboxField, Input, Label, TextField } from "react-aria-components";
import { ModalFrame } from "./Modals";
import { PixelSelect } from "./PixelSelect";
import { Spinner } from "./Loading";
import { PixelCheck as Check } from "./PixelIcons";
import { api, type BucketInfo } from "../lib/api";
import { bucketConfig, bucketProvider, bucketProviders, passphraseProblem, type BucketForm } from "../lib/bucket";
import { useAction } from "../lib/hooks";

export type BucketDialogName = "setup" | "key" | "passphrase" | "check";

export function BucketDialog({ name, ...props }: { name: BucketDialogName } & Props) {
  if (name === "setup") return <SetUp {...props} />;
  if (name === "key") return <ReplaceKey {...props} />;
  if (name === "passphrase") return <ChangePassphrase {...props} />;
  return <CheckPassphrase {...props} />;
}

interface Props {
  bucket: BucketInfo;
  onChanged: () => void;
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
  back,
  onClose,
  children,
}: {
  title: string;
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
  return (
    <ModalFrame title={title} footerHint={cli} dismissable={false} onClose={() => !busy && onClose()}>
      {finished ? (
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
            void act("That didn't work. Try again.", async () => setFinished(await run()));
          }}
        >
          <fieldset disabled={busy} className="ui-form min-w-0">
            {children}
            {error && (
              <div role="alert" className="rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-ui-body break-words text-err">
                {error}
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
          Hutch doesn't store it. Without it, nobody can read the backups, so put it somewhere safe that isn't this machine.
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

function SetUp({ onChanged, onClose }: Props) {
  const [providerName, setProviderName] = useState("AWS S3");
  const provider = bucketProvider(providerName);
  const [form, setForm] = useState<BucketForm>({ region: provider.region, endpoint: "", name: "", accessKey: "", secretKey: "" });
  const set = (key: keyof BucketForm) => (v: string) => setForm((f) => ({ ...f, [key]: v }));
  const [step, setStep] = useState<1 | 2>(1);
  const pass = useNewPassphrase();
  const config = bucketConfig(provider, form);
  const typedEndpoint = typeof provider.endpoint === "object" ? provider.endpoint : undefined;

  return (
    <FormDialog
      title={`Set up backups · ${step} of 2`}
      cli="CLI: hutch machine bucket"
      submit={step === 1 ? "Next" : "Set up backups"}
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
        await api.setBucket(config, pass.passphrase);
        onChanged();
        return true;
      }}
      done={
        <>
          <p className="text-ink">Backups are set up. Everything durable now goes to {config.name}, encrypted.</p>
          <p>Your boxes are uploading now. The Backups tab shows how many are backed up.</p>
          <p>
            A browser can't save the details a restore needs. Run {command("hutch machine bucket")} once on your computer.
          </p>
        </>
      }
    >
      {step === 1 ? (
        <>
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
          {typedEndpoint && <Field label="Endpoint" value={form.endpoint} onChange={set("endpoint")} {...typedEndpoint} />}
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

function ReplaceKey({ bucket, onChanged, onClose }: Props) {
  const [accessKey, setAccessKey] = useState("");
  const [secretKey, setSecretKey] = useState("");
  // An unknown address is "S3-compatible", which has no page of its own.
  const keys = bucketProvider(bucket.provider ?? "S3-compatible").keys;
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

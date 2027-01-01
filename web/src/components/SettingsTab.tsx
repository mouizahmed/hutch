import { useState } from "react";
import { Button, SwitchButton, SwitchField } from "react-aria-components";
import { api, type ConfigDoc, type ConfigSetting, type Environment } from "../lib/api";
import { groupSettings, resetTarget, saveTarget, settingText, type SettingTarget } from "../lib/configEffective";
import { useAction, useLoad } from "../lib/hooks";
import { SearchInput } from "./Filter";
import { ModalFrame } from "./Modals";
import { PixelSelect } from "./PixelSelect";
import { SkeletonLine } from "./Loading";
import { FoldedRows, FoldingCard, SettingRow } from "./Sections";

/** A wrong value in these can cut off the page that changes it. */
const CUTS_OFF = ["api.listen", "api.hosts", "api.tailscale_allow", "api.web"];

export function Toggle({ label, on, disabled, onChange, children }: { label: string; on: boolean; disabled?: boolean; onChange: (on: boolean) => void; children?: string }) {
  return (
    <SwitchField aria-label={label} isSelected={on} isDisabled={disabled ?? false} onChange={onChange}>
      <SwitchButton className="group flex h-11 cursor-pointer items-center gap-2.5 text-ui-meta text-ink-2 data-disabled:opacity-45">
        <span className="flex h-[22px] w-[38px] shrink-0 items-center border border-line-strong bg-bg px-[2px] group-data-focus-visible:outline-2 group-data-focus-visible:outline-accent group-data-selected:border-accent">
          <span className="h-[16px] w-[16px] bg-ink-3 transition-transform group-data-selected:translate-x-[16px] group-data-selected:bg-accent" />
        </span>
        {children}
      </SwitchButton>
    </SwitchField>
  );
}

interface RowProps {
  setting: ConfigSetting;
  machine: string;
  environment: Environment | undefined;
  onSaved: (target: SettingTarget, doc: ConfigDoc) => Promise<void> | void;
  onOpenEnvironment: (id: string) => void;
}

function Row({ setting: s, machine, environment, onSaved, onOpenEnvironment }: RowProps) {
  const [typed, setTyped] = useState<string | null>(null);
  const [asking, setAsking] = useState<{ target: SettingTarget; value: string | null } | null>(null);
  const { busy, error, setError, run } = useAction();
  const schema = s.schema;
  if (!schema) return null;
  const save = saveTarget(s, machine);
  const reset = resetTarget(s, machine);
  const value = s.value ?? schema.default;
  const current = settingText(s.value);

  const write = (target: SettingTarget, next: string | null) => {
    setAsking(null);
    void run(`Failed to change ${s.key}`, async () => {
      const doc = await api.changeConfig(target.layer, s.key, next, target.on);
      await onSaved(target, doc);
      setTyped(null);
    });
  };
  const change = (target: SettingTarget, next: string | null) => {
    if (CUTS_OFF.includes(s.key)) setAsking({ target, value: next });
    else write(target, next);
  };

  const source =
    s.layer === "user"
      ? "your config"
      : s.layer === "environment"
        ? `${environment?.slug ?? "the environment"}'s hutch.toml`
        : reset?.on
          ? `${reset.on}'s config`
          : "the machine config";

  let control;
  if (!save) {
    control = (
      <div className="flex w-full max-w-[280px] flex-wrap items-center justify-between gap-2">
        <span className="font-mono text-ui-meta break-all text-ink">{current || "not set"}</span>
        <Button onPress={() => onOpenEnvironment(environment?.id ?? "")} className="ui-button-secondary px-4">
          {environment ? `Edit in ${environment.slug}` : "Set per environment"}
        </Button>
      </div>
    );
  } else if (schema.type === "bool") {
    control = <Toggle label={s.key} on={value === true} disabled={busy} onChange={(on) => change(save, String(on))} />;
  } else if (schema.type === "enum") {
    control = (
      <PixelSelect
        ariaLabel={s.key}
        value={settingText(value)}
        onChange={(next) => {
          if (next !== settingText(value)) change(save, next);
        }}
        options={[...(value === undefined ? [{ value: "", label: "not set" }] : []), ...(schema.enum ?? []).map((v) => ({ value: v, label: v }))]}
        className="max-w-[280px]"
      />
    );
  } else {
    control = (
      <form
        className="flex w-full max-w-[280px] gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          if (typed !== null) change(save, typed);
        }}
      >
        <input
          type="text"
          aria-label={s.key}
          aria-invalid={!!error}
          value={typed ?? current}
          placeholder={settingText(schema.default) || "not set"}
          onChange={(e) => {
            setTyped(e.target.value);
            setError(null);
          }}
          onKeyDown={(e) => {
            if (e.key !== "Escape") return;
            setTyped(null);
            setError(null);
          }}
          autoCapitalize="off"
          spellCheck={false}
          className="ui-input min-w-0 flex-1 aria-invalid:border-err-line"
        />
        {typed !== null && typed !== current && (
          <button type="submit" disabled={busy} className="ui-button-secondary px-4 disabled:opacity-45">
            Save
          </button>
        )}
      </form>
    );
  }

  const range = schema.min && schema.max ? `${schema.min} to ${schema.max}` : "";
  const fallback = settingText(schema.default);
  const withheld = settingText(s.withheld);
  return (
    <SettingRow
      title={<span className="font-mono break-all">{s.key}</span>}
      help={
        <>
          {/* A sentence's capital, leaving words like vCPUs as they are. */}
          <p className={/^\S[a-z]*(\s|$)/.test(schema.doc) ? "first-letter:uppercase" : ""}>{schema.doc}</p>
          <p className="mt-0.5">{[fallback && `Default ${fallback}`, range, schema.restart && "Applies after hutchd restarts"].filter(Boolean).join(" · ")}</p>
          {s.layer !== "default" && (
            <p className="mt-1 flex flex-wrap items-center gap-x-2 text-ink-2">
              Set in {source}
              {reset && (
                <Button isDisabled={busy} onPress={() => change(reset, null)} aria-label={`Reset ${s.key}`} className="cursor-pointer text-ink underline underline-offset-2">
                  Reset
                </Button>
              )}
            </p>
          )}
        </>
      }
      warning={withheld ? `Not granted: ${withheld}` : undefined}
    >
      {control}
      {error && (
        <p role="alert" className="w-full text-ui-meta text-err">
          {error}
        </p>
      )}
      {asking && (
        <ModalFrame title={`${asking.value === null ? "Reset" : "Change"} ${s.key}?`} onClose={() => setAsking(null)}>
          <div className="ui-form">
            <p className="text-ui-body text-ink-2">
              This can cut off this page. If it does, run <code>hutch config set</code> on the machine to put it back.
            </p>
            <div className="flex justify-end gap-2">
              <button type="button" onClick={() => setAsking(null)} className="ui-button-secondary px-4">
                Cancel
              </button>
              <button type="button" onClick={() => write(asking.target, asking.value)} className="ui-button-primary px-4">
                {asking.value === null ? "Reset" : "Change"}
              </button>
            </div>
          </div>
        </ModalFrame>
      )}
    </SettingRow>
  );
}

/** Each setting with its own control, by the sections of the settings reference. */
export function SettingsTab({
  environments,
  machines,
  onSaved,
  onOpenEnvironment,
}: {
  environments: Environment[];
  machines: string[];
  onSaved: (target: SettingTarget, doc: ConfigDoc) => void;
  onOpenEnvironment: (id: string) => void;
}) {
  const [environment, setEnvironment] = useState("");
  const [machine, setMachine] = useState("");
  const [query, setQuery] = useState("");
  const [changedOnly, setChangedOnly] = useState(false);
  // What's shown says which choices it was resolved for: rows of the last ones aren't saved to these.
  const [explained, reload] = useLoad(
    async () => ({ environment, machine, settings: (await api.explainConfig({ environment, machine })).settings }),
    [environment, machine],
    "Failed to load the settings",
  );
  const data = explained.data?.environment === environment && explained.data.machine === machine ? explained.data : undefined;
  const sections = groupSettings(data?.settings ?? [], query, changedOnly);
  const filtering = !!query.trim() || changedOnly;

  const row = (s: ConfigSetting) => (
    <Row
      key={`${environment} ${machine} ${s.key}`}
      setting={s}
      machine={machine}
      environment={environments.find((e) => e.id === environment)}
      onSaved={async (target, doc) => {
        onSaved(target, doc);
        await reload();
      }}
      onOpenEnvironment={onOpenEnvironment}
    />
  );

  return (
    <div className="space-y-4">
      <div className="flex flex-col gap-2 lg:flex-row lg:flex-wrap lg:items-center">
        <SearchInput label="Search settings" value={query} onChange={setQuery} />
        <div className="min-w-0 lg:w-[240px]">
          <PixelSelect
            ariaLabel="Environment"
            value={environment}
            onChange={setEnvironment}
            options={[{ value: "", label: "No environment" }, ...environments.map((e) => ({ value: e.id, label: e.slug }))]}
          />
        </div>
        <div className="min-w-0 lg:w-[200px]">
          <PixelSelect
            ariaLabel="Machine"
            value={machine}
            onChange={setMachine}
            options={[{ value: "", label: "All machines" }, ...machines.map((m) => ({ value: m, label: m }))]}
          />
        </div>
        <Toggle label="Changed only" on={changedOnly} onChange={setChangedOnly}>
          Changed only
        </Toggle>
      </div>

      {explained.status === "error" && (
        <p role="alert" className="rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-ui-meta text-err">
          {explained.error}
        </p>
      )}
      {!data && explained.status !== "error" && (
        <div role="status" aria-label="Loading settings" className="space-y-1">
          {Array.from({ length: 11 }, (_, i) => (
            <div key={i} className="ui-card-header rounded-[2px]">
              <SkeletonLine width={i % 2 ? "96px" : "128px"} />
            </div>
          ))}
        </div>
      )}
      {data && sections.length === 0 && <p className="py-6 text-center text-ui-body text-ink-3">No settings match.</p>}

      <div className="space-y-1">
        {sections.map((section) =>
          filtering ? (
            <section key={section.title} aria-label={section.title} className="rounded-[2px] bg-surface">
              <div className="ui-card-header">
                <h2 className="text-ui-section font-medium text-ink">{section.title}</h2>
              </div>
              <div className="divide-y-2 divide-bg">{[...section.rows, ...section.internal].map(row)}</div>
            </section>
          ) : (
            <FoldingCard
              key={section.title}
              id={`settings.${section.title}`}
              title={section.title}
              note={section.changed > 0 && `${section.changed} changed`}
            >
              <div className="divide-y-2 divide-bg">
                {section.rows.map(row)}
                {section.rows.length === 0 ? (
                  section.internal.map(row)
                ) : section.internal.length > 0 ? (
                  <FoldedRows title={`Internal settings (${section.internal.length})`}>{section.internal.map(row)}</FoldedRows>
                ) : null}
              </div>
            </FoldingCard>
          ),
        )}
      </div>
    </div>
  );
}

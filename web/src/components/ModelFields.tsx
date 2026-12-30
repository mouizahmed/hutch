import { useState } from "react";
import { Button, ComboBox, ListBox, ListBoxItem, Popover } from "react-aria-components";
import { agentModels, agentProviders, defaultProvider, type ProfileModels } from "../lib/models";
import { ComboInput } from "./ComboInput";
import { SkeletonText } from "./Loading";
import { PixelCheck as Check, PixelChevronDown as ChevronDown } from "./PixelIcons";
import { PixelSelect } from "./PixelSelect";

// The first choice's key: an empty one is no selection.
const DEFAULT = " default";

/** How many models are listed at once: a gateway has hundreds, to search through. */
const LISTED = 100;

/** The provider an agent's requests go to; "" is the profile's default for it. */
export function ProviderSelect({ from, agent, value, onChange }: { from: ProfileModels; agent: string; value: string; onChange: (provider: string) => void }) {
  const options = agentProviders(from.providers, agent);
  const def = defaultProvider(from, agent);
  const label = options.find((o) => o.name === def)?.label;
  return (
    <PixelSelect
      ariaLabel="Provider"
      value={value}
      onChange={onChange}
      options={[
        { value: "", label: label ? `${label} (default)` : "Default" },
        ...options.filter((o) => !label || o.name !== def).map((o) => ({ value: o.name, label: o.usable ? o.label : `${o.label}, no key`, disabled: !o.usable })),
      ]}
    />
  );
}

/** A model of an agent's provider, or any other typed in; "" is the default. */
export function ModelPicker({
  from,
  agent,
  provider,
  value,
  ariaLabel = "Model",
  placeholder,
  onChange,
  onCommit,
}: {
  from: ProfileModels;
  agent: string;
  provider: string;
  value: string;
  ariaLabel?: string;
  /** What runs without one. */
  placeholder?: string | undefined;
  onChange: (model: string) => void;
  /** One was picked, or the box left: what to save, where each change isn't. */
  onCommit?: (model: string) => void;
}) {
  // What's in the box while it's being edited; null shows the value.
  const [typed, setTyped] = useState<string | null>(null);
  const models = agentModels(from, agent, provider);
  const shown = typed ?? value;
  const chosen = shown === "" ? DEFAULT : models.includes(shown) ? shown : null;
  // A chosen model doesn't narrow the list.
  const q = chosen ? "" : shown.trim().toLowerCase();
  const matches = models.filter((m) => m.toLowerCase().includes(q));
  const set = (model: string) => {
    setTyped(model);
    onChange(model.trim());
  };
  // Another provider's default model isn't this one's.
  const def = provider ? "" : from.agents.find((a) => a.name === agent)?.default_model;

  return (
    <ComboBox
      aria-label={ariaLabel}
      menuTrigger="focus"
      allowsCustomValue
      allowsEmptyCollection
      defaultFilter={() => true}
      inputValue={shown}
      onInputChange={set}
      value={chosen}
      onChange={(key) => {
        if (key === null) return;
        const model = key === DEFAULT ? "" : String(key);
        set(model);
        onCommit?.(model);
      }}
      onBlur={() => {
        setTyped(null);
        onCommit?.(shown.trim());
      }}
      className="group relative w-full"
    >
      <ComboInput loaded={!!from.models} placeholder={placeholder ?? (def || "default")} className="ui-input w-full pr-10" />
      <Button className="absolute top-0 right-0 flex h-11 w-10 cursor-pointer items-center justify-center text-ink-2 outline-none">
        <ChevronDown className="h-4 w-4 transition-transform duration-150 group-data-open:rotate-180" />
      </Button>
      <Popover
        placement="bottom start"
        offset={4}
        className="max-w-[420px] min-w-[max(var(--trigger-width),260px)] border border-line-2 bg-bg text-ink shadow-lg outline-none"
      >
        <ListBox
          className="max-h-[260px] overflow-y-auto py-1.5 outline-none"
          renderEmptyState={() => (
            <div className="px-3 py-2 text-ui-meta text-ink-2">
              {!from.models ? (
                <SkeletonText lines={4} label="Loading models" className="py-1" />
              ) : q ? (
                <>
                  Use <span className="font-mono break-all text-ink">{shown.trim()}</span>
                </>
              ) : (
                "No models listed. Type one's name."
              )}
            </div>
          )}
        >
          {[...(q || !models.length ? [] : [DEFAULT]), ...matches.slice(0, LISTED)].map((m) => (
            <ListBoxItem
              key={m}
              id={m}
              textValue={m}
              className="flex cursor-pointer items-center gap-2.5 px-3 py-2 font-mono text-ui-body text-ink-2 outline-none select-none data-focused:bg-surface-2 data-focused:text-ink data-hovered:bg-surface-2 data-hovered:text-ink data-selected:text-ink"
            >
              {({ isSelected }) => (
                <>
                  <span className="min-w-0 flex-1 truncate">{m === DEFAULT ? "Default" : m}</span>
                  {isSelected && <Check className="h-5 w-5 shrink-0 text-accent" />}
                </>
              )}
            </ListBoxItem>
          ))}
        </ListBox>
        {matches.length > 0 && (
          <div className="border-t border-line px-3 py-2 text-ui-meta text-ink-3">
            {matches.length > LISTED ? `${matches.length - LISTED} more: type to search` : "or type another model"}
          </div>
        )}
      </Popover>
    </ComboBox>
  );
}

/** A reasoning effort of the model's levels; "" is the default. Nothing when it lists none. */
export function EffortSelect({ levels, value, onChange, ariaLabel = "Reasoning effort", unset = "Default" }: { levels: string[]; value: string; onChange: (effort: string) => void; ariaLabel?: string; unset?: string }) {
  if (levels.length === 0) return null;
  return <PixelSelect ariaLabel={ariaLabel} value={value} onChange={onChange} options={[{ value: "", label: unset }, ...levels.map((l) => ({ value: l, label: l }))]} />;
}

import { useEffect, useState } from "react";
import {
  Button,
  ComboBox,
  Header,
  ListBox,
  ListBoxItem,
  ListBoxSection,
  Popover,
} from "react-aria-components";
import { api } from "../lib/api";
import { ComboInput } from "./ComboInput";
import { SkeletonText } from "./Loading";
import { PixelCheck as Check, PixelChevronDown as ChevronDown } from "./PixelIcons";

interface Refs {
  default: string;
  branches: string[];
  tags: string[];
}

/**
 * A branch or tag of a GitHub repository, or any commit typed in. Empty is the
 * default branch, which shows as chosen. For another host, or when GitHub can't
 * be asked, it's a plain text box. Give it a key per repository.
 */
export function RefPicker({
  repo,
  account = "",
  value,
  onChange,
  ariaLabel,
}: {
  repo: string;
  account?: string | undefined;
  value: string;
  onChange: (ref: string) => void;
  ariaLabel: string;
}) {
  const onGitHub = /^github\.com\/[^/]+\/[^/]+$/.test(repo);
  // null while it loads.
  const [refs, setRefs] = useState<Refs | null>(null);
  const [failed, setFailed] = useState(false);
  // What's in the box while it's being edited; null shows the value.
  const [typed, setTyped] = useState<string | null>(null);

  useEffect(() => {
    if (!onGitHub) return;
    let stale = false;
    api.listBranches(repo, account).then(
      (r) => {
        if (!stale) setRefs({ ...r, tags: r.tags.filter((t) => !r.branches.includes(t)) });
      },
      () => {
        if (!stale) setFailed(true);
      },
    );
    return () => {
      stale = true;
    };
  }, [onGitHub, repo, account]);

  if (!onGitHub || failed) {
    return (
      <input
        type="text"
        aria-label={ariaLabel}
        value={value}
        onChange={(e) => onChange(e.target.value)}
        placeholder="branch, tag or commit"
        className="ui-input w-full"
      />
    );
  }

  const shown = typed ?? (value || (refs?.default ?? ""));
  const set = (ref: string) => {
    setTyped(ref);
    onChange(ref.trim() === refs?.default ? "" : ref);
  };
  const branches = refs?.branches ?? [];
  const tags = refs?.tags ?? [];
  // Keys say which list a name is from. A chosen name doesn't narrow the lists.
  const chosen = branches.includes(shown) ? `b:${shown}` : tags.includes(shown) ? `t:${shown}` : null;
  const q = chosen ? "" : shown.trim().toLowerCase();
  const sections = [
    { id: "b", title: "Branches", names: branches },
    { id: "t", title: "Tags", names: tags },
  ]
    .map((s) => ({ ...s, names: s.names.filter((n) => n.toLowerCase().includes(q)) }))
    .filter((s) => s.names.length > 0);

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
        if (key !== null) set(String(key).slice(2));
      }}
      onBlur={() => setTyped(null)}
      className="group relative w-full"
    >
      <ComboInput
        loaded={!!refs}
        placeholder={refs ? "branch, tag or commit" : "Loading…"}
        className="ui-input w-full pr-10"
      />
      <Button className="absolute top-0 right-0 flex h-11 w-10 cursor-pointer items-center justify-center text-ink-2 outline-none">
        <ChevronDown className="h-4 w-4 transition-transform duration-150 group-data-open:rotate-180" />
      </Button>
      <Popover
        placement="bottom start"
        offset={4}
        className="max-w-[360px] min-w-[max(var(--trigger-width),240px)] border border-line-2 bg-bg text-ink shadow-lg outline-none"
      >
        <ListBox
          className="max-h-[260px] overflow-y-auto py-1.5 outline-none"
          renderEmptyState={() => (
            <div className="px-3 py-2 text-ui-meta text-ink-2">
              {!refs ? (
                <SkeletonText lines={4} label="Loading branches and tags" className="py-1" />
              ) : (
                <>
                  Use <span className="font-mono break-all text-ink">{shown.trim()}</span> as a commit
                </>
              )}
            </div>
          )}
        >
          {sections.map((s) => (
            <ListBoxSection key={s.id} id={s.id}>
              <Header className="px-3 pt-1.5 pb-1 text-ui-caption text-ink-3">{s.title}</Header>
              {s.names.map((n) => (
                <ListBoxItem
                  key={n}
                  id={`${s.id}:${n}`}
                  textValue={n}
                  className="flex cursor-pointer items-center gap-2.5 px-3 py-2 font-mono text-ui-body text-ink-2 outline-none select-none data-focused:bg-surface-2 data-focused:text-ink data-hovered:bg-surface-2 data-hovered:text-ink data-selected:text-ink"
                >
                  {({ isSelected }) => (
                    <>
                      <span className="min-w-0 flex-1 truncate">{n}</span>
                      {s.id === "b" && n === refs?.default && <span className="text-ui-caption text-ink-3">default</span>}
                      {isSelected && <Check className="h-5 w-5 shrink-0 text-accent" />}
                    </>
                  )}
                </ListBoxItem>
              ))}
            </ListBoxSection>
          ))}
        </ListBox>
        {sections.length > 0 && (
          <div className="border-t border-line px-3 py-2 text-ui-meta text-ink-3">or type a commit SHA</div>
        )}
      </Popover>
    </ComboBox>
  );
}

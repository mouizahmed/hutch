import type { BoxNetwork } from "./api.ts";

export type NetworkDraft = Pick<BoxNetwork, "egress" | "domains" | "inbound">;

export interface NetworkForm {
  /** What the box has. */
  saved: BoxNetwork;
  /** What the card shows. */
  draft: NetworkDraft;
  /** It was changed elsewhere while there were unsaved edits. */
  changedElsewhere: boolean;
}

const equal = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

export const unsaved = ({ saved, draft }: NetworkForm) =>
  draft.egress !== saved.egress || draft.inbound !== saved.inbound || !equal(draft.domains, saved.domains);

/** The card after the box's policy is read again: what was edited stays, the rest follows the box. */
export function reloadNetwork(form: NetworkForm | null, saved: BoxNetwork): NetworkForm {
  const keep = <K extends keyof NetworkDraft>(key: K): NetworkDraft[K] =>
    form && !equal(form.draft[key], form.saved[key]) ? form.draft[key] : saved[key];
  const next = { saved, draft: { egress: keep("egress"), domains: keep("domains"), inbound: keep("inbound") }, changedElsewhere: false };
  const moved = !!form && (["egress", "domains", "inbound"] as const).some((key) => !equal(form.saved[key], saved[key]));
  next.changedElsewhere = unsaved(next) && (moved || !!form?.changedElsewhere);
  return next;
}

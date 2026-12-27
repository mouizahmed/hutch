import assert from "node:assert/strict";
import { test } from "node:test";
import type { BoxNetwork } from "./api.ts";
import { reloadNetwork, unsaved, type NetworkForm } from "./network.ts";

const box: BoxNetwork = { id: "b", egress: "open", domains: [], inbound: "proxy", applied: "live" };
const typed = (form: NetworkForm, draft: Partial<NetworkForm["draft"]>): NetworkForm => ({ ...form, draft: { ...form.draft, ...draft } });

test("edits stay when the box changes, and only its network changing elsewhere says so", () => {
  const edited = typed(reloadNetwork(null, box), { egress: "allowlist", domains: ["github.com"] });

  const same = reloadNetwork(edited, { ...box, domains: [] });
  assert.deepEqual(same.draft, edited.draft);
  assert.equal(same.changedElsewhere, false);

  const moved = reloadNetwork(edited, { ...box, inbound: "locked" });
  assert.deepEqual(moved.draft, { egress: "allowlist", domains: ["github.com"], inbound: "locked" });
  assert.equal(moved.changedElsewhere, true);
  assert.equal(reloadNetwork(moved, moved.saved).changedElsewhere, true, "still said at the next box change");

  const over = reloadNetwork(edited, { ...box, egress: "deny" });
  assert.equal(over.draft.egress, "allowlist", "what was typed isn't overwritten");
  assert.equal(over.changedElsewhere, true);
});

test("an unedited card follows the box, and edits it now has are saved ones", () => {
  const next = reloadNetwork(reloadNetwork(null, box), { ...box, egress: "deny" });
  assert.equal(next.draft.egress, "deny");
  assert.equal(next.changedElsewhere, false);

  const agreed = reloadNetwork(typed(reloadNetwork(null, box), { egress: "deny" }), { ...box, egress: "deny" });
  assert.equal(unsaved(agreed), false);
  assert.equal(agreed.changedElsewhere, false);
});

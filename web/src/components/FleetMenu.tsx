import { Button, Menu, MenuItem, MenuTrigger, Popover, Separator } from "react-aria-components";
import type { Worker } from "../lib/api";
import { isBehindLead } from "../lib/fleet";
import { SkeletonLine } from "./Loading";
import { PixelChevronDown as ChevronDown, PixelPlus as Plus, PixelServer as Server } from "./PixelIcons";

const itemClass =
  "flex w-full cursor-pointer items-center gap-2.5 px-4 text-left outline-none select-none transition-colors duration-100 data-focused:bg-surface-3 data-hovered:bg-surface-3";

/**
 * FleetMenu is the sidebar's fleet chip: the lead machine and how many machines
 * there are. It opens a menu listing each machine's health, with the way to
 * the Machines page and to adding a machine. It is not a switcher: every page
 * already spans the whole fleet.
 */
export function FleetMenu({
  workers,
  loaded,
  onManage,
  onAddMachine,
}: {
  workers: Worker[];
  /** The machine list has loaded; until then the chip says nothing about it. */
  loaded: boolean;
  onManage: () => void;
  onAddMachine: () => void;
}) {
  const lead = workers.find((w) => w.lead) ?? workers.at(0);
  const offline = workers.filter((w) => !w.online).length;
  const behind = workers.filter((w) => isBehindLead(w, lead)).length;
  const draining = workers.filter((w) => w.online && w.draining).length;
  const count = `${workers.length} ${workers.length === 1 ? "machine" : "machines"}`;
  const attention = [offline > 0 && `${offline} offline`, behind > 0 && `${behind} behind`].filter(Boolean).join(" · ");

  const summary = (
    <>
      <span className="flex w-6 shrink-0 justify-center">
        <span
          className={`h-2 w-2 rounded-full ${
            !lead ? "bg-ink-3" : offline > 0 ? "bg-err" : attention || draining > 0 ? "bg-warn-dot" : "bg-ok-dot"
          }`}
        />
      </span>
      {!lead && !loaded ? (
        <span className="min-w-0 flex-1">
          <span className="flex h-[1.45em] items-center text-ui-body">
            <SkeletonLine width="55%" />
          </span>
          <span className="flex h-[1.45em] items-center text-ui-meta">
            <SkeletonLine width="80%" className="opacity-60" />
          </span>
        </span>
      ) : (
        <span className="min-w-0 flex-1">
          <span className="block truncate text-ui-body font-medium text-ink">{lead ? lead.name : "No machines"}</span>
          <span className="block truncate text-ui-meta text-ink-3">
            {lead ? `lead · ${count}` : "add one to run boxes"}
            {attention && <span className="text-warn"> · {attention}</span>}
          </span>
        </span>
      )}
      <ChevronDown className="h-5 w-5 shrink-0 text-ink-2 transition-transform duration-200 ease-out group-aria-expanded:rotate-180" />
    </>
  );
  return (
    <MenuTrigger>
      <div className="mx-2 pt-1">
        <Button className="group inset-focus flex w-full cursor-pointer items-center gap-3 rounded-[2px] border border-line-2 bg-bg px-[7px] py-1.5 text-left transition-colors duration-100 data-hovered:border-line-strong data-hovered:bg-surface-2 aria-expanded:border-line-strong">
          {summary}
        </Button>
      </div>
      <Popover
        placement="bottom"
        offset={4}
        containerPadding={0}
        className="w-(--trigger-width) border border-line-2 bg-bg text-ink shadow-lg outline-none"
      >
        <Menu className="max-h-[360px] overflow-y-auto py-1.5 outline-none">
          {workers.length > 1 &&
            workers.map((w) => (
            <MenuItem key={w.id} id={w.id} textValue={w.name} onAction={onManage} className={`${itemClass} py-2`}>
              <span className={`h-2 w-2 shrink-0 rounded-full ${w.online ? "bg-ok-dot" : "bg-err"}`} />
              <span className="min-w-0 flex-1">
                <span className="flex items-center gap-1.5">
                  <span className="truncate font-mono text-ui-body text-ink">{w.name}</span>
                  {w.lead && (
                    <span className="rounded-[2px] border border-line-strong px-1 font-mono text-ui-caption text-ink-2">lead</span>
                  )}
                </span>
                <span className="block truncate font-mono text-ui-meta text-ink-3">
                  {!w.online ? (
                    <span className="text-err">offline</span>
                  ) : w.draining ? (
                    <span className="text-warn">draining</span>
                  ) : (
                    `${w.cpus} cpu · ${Math.round(w.mem_mib / 1024)} GiB`
                  )}
                  {isBehindLead(w, lead) && <span className="text-warn"> · {w.version} behind lead</span>}
                </span>
              </span>
            </MenuItem>
          ))}
          {workers.length > 1 && <Separator className="my-1.5 h-px bg-line-2" />}
          <MenuItem id="manage" textValue="Manage machines" onAction={onManage} className={`${itemClass} py-2.5 text-ui-body`}>
            <Server className="h-5 w-5 text-ink-2" />
            Manage machines
          </MenuItem>
          <MenuItem id="add" textValue="Add machine" onAction={onAddMachine} className={`${itemClass} py-2.5 text-ui-body`}>
            <Plus className="h-5 w-5 text-ink-2" />
            Add machine
          </MenuItem>
        </Menu>
      </Popover>
    </MenuTrigger>
  );
}

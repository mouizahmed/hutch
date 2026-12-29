import { useState, type ReactNode } from "react";
import type { Box } from "../lib/api";
import { LineSpinner } from "./Loading";
import { PixelPlay as Play } from "./PixelIcons";

/** Stands in for a page that is read from the running box while the box sleeps. */
export function WakeGate({ box, action, onWake, children }: { box: Box; action: string; onWake: () => Promise<void>; children: ReactNode }) {
  const [waking, setWaking] = useState(false);
  return (
    <div className="rounded-[2px] bg-surface p-8 text-center">
      <div className="text-ui-body font-medium text-ink">
        Box <span className="font-mono">{box.id}</span> is {box.state}
      </div>
      <p className="mx-auto mt-1 max-w-xl text-ui-body text-ink-2">{children}</p>
      <button
        type="button"
        disabled={waking}
        onClick={() => {
          setWaking(true);
          void onWake().finally(() => setWaking(false));
        }}
        className="mt-4 inline-flex ui-button-primary items-center gap-2 px-4 disabled:opacity-50"
      >
        {waking ? <LineSpinner /> : <Play className="h-4 w-4" />}
        {waking ? "Waking..." : action}
      </button>
    </div>
  );
}

import { useEffect, useState } from "react";
import { api, errText, type OperationInfo } from "../lib/api";
import { pastOperation } from "../lib/fleet";
import { elapsed } from "../lib/oplog";
import { DataTable } from "./DataTable";
import { FoldingCard } from "./Sections";

/** The environment's past setups, builds, snapshots and doctor runs, the newest first; each opens its log. */
export function HistoryCard({
  environmentId,
  refreshSeq,
  running,
  onOpen,
}: {
  environmentId: string;
  refreshSeq: number;
  /** The one running, which the page's header shows. */
  running: string | undefined;
  onOpen: (title: string, op: OperationInfo) => void;
}) {
  const [ops, setOps] = useState<OperationInfo[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => {
    let live = true;
    api.listEnvironmentOperations(environmentId).then(
      (list) => {
        if (!live) return;
        setOps(list);
        setError(null);
      },
      (e: unknown) => live && setError(errText(e)),
    );
    return () => {
      live = false;
    };
  }, [environmentId, refreshSeq, running]);
  const past = (ops ?? []).filter((op) => op.ended);

  return (
    <FoldingCard id="history" title="History">
      {error ? (
        <div className="px-5 py-4 text-ui-body text-err">{error}</div>
      ) : ops && past.length === 0 ? (
        <div className="px-5 py-4 text-ui-body text-ink-3">Nothing yet. Builds, snapshots and doctor runs show here with their logs.</div>
      ) : (
        <DataTable
          columns={[{ header: "Run" }, { header: "Result" }, { header: "Took" }, { header: "Started", right: true }]}
          bordered={false}
          loading={!ops}
        >
          {past.map((op) => {
            const { title, outcome, bad } = pastOperation(op);
            return (
              <tr key={op.id} onClick={() => onOpen(title, op)} className="cursor-pointer font-mono text-ui-meta whitespace-nowrap text-ink-2 hover:bg-surface-2">
                <td>
                  <button type="button" className="font-medium text-ink">
                    {title}
                  </button>
                </td>
                <td title={outcome} className={`max-w-[420px] truncate ${bad ? "text-err" : op.state === "done" ? "text-ok" : ""}`}>
                  {outcome}
                </td>
                <td>{elapsed(Date.parse(op.ended ?? "") - Date.parse(op.started))}</td>
                <td className="text-right">
                  {new Date(op.started).toLocaleString(undefined, { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" })}
                </td>
              </tr>
            );
          })}
        </DataTable>
      )}
    </FoldingCard>
  );
}

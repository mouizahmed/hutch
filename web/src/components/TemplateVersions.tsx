import { useState } from "react";
import { api, errText, type EnvironmentTemplate } from "../lib/api";
import { commitSummary, imageName } from "../lib/environments";
import { RemoveButton } from "./Buttons";
import { DataTable } from "./DataTable";
import { DeletedModal, ModalFrame } from "./Modals";
import { FoldingCard } from "./Sections";

/** The environment's template snapshots, the newest first. */
export function TemplateVersionsCard({
  environmentId,
  templates,
  onChanged,
  onNotify,
}: {
  environmentId: string;
  templates: EnvironmentTemplate[];
  onChanged: () => Promise<void>;
  onNotify: (msg: string) => void;
}) {
  const [removing, setRemoving] = useState<number | null>(null);
  return (
    <FoldingCard id="templates" title="Template versions" startOpen>
      {templates.length === 0 ? (
        <div className="px-5 py-4 text-ui-body text-ink-3">None yet. Snapshot makes v1.</div>
      ) : (
        <DataTable
          columns={[
            { header: "Version" },
            { header: "Recipe" },
            { header: "Commits" },
            { header: "Size" },
            { header: "Image" },
            { header: "Created", right: true },
            { header: "Actions", srOnly: true },
          ]}
          bordered={false}
        >
          {templates.map((t, i) => (
            <tr key={t.version} className="h-15 font-mono text-ui-meta whitespace-nowrap text-ink-2 hover:bg-surface-2">
              <td className="font-medium text-ink">
                v{t.version}
                {i === 0 && <span className="ml-2 font-normal text-ok">latest</span>}
              </td>
              <td>{t.recipe_revision ? `r${t.recipe_revision}` : "—"}</td>
              <td>{commitSummary(t)}</td>
              <td>
                {t.vcpus} vCPU, {(t.mem_mib / 1024).toFixed(0)} GB
              </td>
              <td title={t.image}>{imageName(t.image)}</td>
              <td className="text-right">
                {new Date(t.created).toLocaleString(undefined, { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" })}
              </td>
              <td className="py-2! text-right">
                {i > 0 && <RemoveButton label={`Remove template v${t.version}`} onClick={() => setRemoving(t.version)} />}
              </td>
            </tr>
          ))}
        </DataTable>
      )}
      {removing !== null && (
        <RemoveTemplateVersionModal
          environment={environmentId}
          version={removing}
          onClose={() => setRemoving(null)}
          onRemoved={() => {
            onNotify(`Removed template v${removing}`);
            void onChanged();
          }}
        />
      )}
    </FoldingCard>
  );
}

function RemoveTemplateVersionModal({
  environment,
  version,
  onClose,
  onRemoved,
}: {
  environment: string;
  version: number;
  onClose: () => void;
  onRemoved: () => void;
}) {
  const [force, setForce] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [pending, setPending] = useState("");
  const done = () => {
    onRemoved();
    onClose();
  };

  const remove = async (event: React.SubmitEvent) => {
    event.preventDefault();
    setSubmitting(true);
    setError(null);
    try {
      const { pending } = await api.removeTemplateVersion(environment, version, force);
      if (pending) {
        setPending(pending);
      } else {
        done();
      }
    } catch (err) {
      setError(errText(err, "Failed to remove template version"));
    } finally {
      setSubmitting(false);
    }
  };

  const close = () => {
    if (!submitting) onClose();
  };

  if (pending) return <DeletedModal title={`Template v${version} is removed`} pending={pending} onClose={done} />;
  return (
    <ModalFrame title={`Remove template v${version}?`} onClose={close}>
      <form className="space-y-4 text-ui-body text-ink-2" onSubmit={(event) => void remove(event)}>
        <p>This permanently removes the version and all its builds.</p>
        <label className="flex items-start gap-2">
          <input
            type="checkbox"
            className="mt-1"
            checked={force}
            disabled={submitting}
            onChange={(event) => setForce(event.target.checked)}
          />
          <span>
            Remove even if boxes were forked from this version. Moving or handing off those boxes later may fail.
          </span>
        </label>
        {error && <p role="alert" className="text-err">{error}</p>}
        <div className="flex justify-end gap-2">
          <button
            type="button"
            disabled={submitting}
            onClick={onClose}
            className="ui-button-secondary px-4"
          >
            Cancel
          </button>
          <button
            type="submit"
            disabled={submitting}
            className="ui-button border border-err-line bg-err-bg px-4 text-err hover:opacity-90 disabled:opacity-40"
          >
            {submitting ? "Removing..." : "Remove version"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}

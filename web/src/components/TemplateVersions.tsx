import { environmentURL } from "../lib/environments";
import { useState } from "react";
import { Cell } from "react-aria-components";
import { api, errText, type EnvironmentTemplate } from "../lib/api";
import { commitSummary, imageName } from "../lib/environments";
import { useDialog } from "../lib/dialogs";
import { RemoveButton } from "./Buttons";
import { DataRow, DataTable } from "./DataTable";
import { DeleteModal, ModalFrame } from "./Modals";

export function TemplateVersions({
  environmentId,
  templates,
  recipeDigest,
  onChanged,
  onNotify,
}: {
  environmentId: string;
  templates: EnvironmentTemplate[];
  recipeDigest: string | undefined;
  onChanged: () => Promise<void>;
  onNotify: (msg: string) => void;
}) {
  const { value: removing, key: removingKey, show: setRemoving, close: closeRemove } = useDialog<number>();
  const [using, setUsing] = useState<EnvironmentTemplate | null>(null);
  return (
    <>
      {templates.length === 0 ? (
        <div className="px-5 py-4 text-ui-body text-ink-3">None yet. Publish makes v1.</div>
      ) : (
        <DataTable
          label="Template versions"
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
          {templates.map((t) => (
            <DataRow key={t.version} className="h-15 font-mono text-ui-meta whitespace-nowrap text-ink-2">
              <Cell className="font-medium text-ink">
                v{t.version}
                {t.in_use && <span className="ml-2 font-normal text-ok">in use</span>}
              </Cell>
              <Cell>{t.recipe_revision ? `r${t.recipe_revision}` : "—"}</Cell>
              <Cell>{commitSummary(t)}</Cell>
              <Cell>
                {t.vcpus} vCPU, {(t.mem_mib / 1024).toFixed(0)} GB
              </Cell>
              <Cell>
                <span title={t.image}>{imageName(t.image)}</span>
              </Cell>
              <Cell className="text-right">
                {new Date(t.created).toLocaleString(undefined, { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" })}
              </Cell>
              <Cell className="py-2! text-right">
                {!t.in_use && (
                  <span className="inline-flex items-center gap-2">
                    <button type="button" className="ui-button-secondary px-3 font-sans" onClick={() => setUsing(t)}>
                      Use this version
                    </button>
                    <RemoveButton label={`Remove template v${t.version}`} onClick={() => setRemoving(t.version)} />
                  </span>
                )}
              </Cell>
            </DataRow>
          ))}
        </DataTable>
      )}
      {using && (
        <UseTemplateVersionModal
          environment={environmentId}
          template={using}
          recipeDiffers={(using.recipe_digest ?? "") !== (recipeDigest ?? "")}
          onClose={() => setUsing(null)}
          onUsed={(restored) => {
            onNotify(`New boxes start from v${using.version}${restored ? `; recipe r${using.recipe_revision} restored` : ""}`);
            void onChanged();
          }}
        />
      )}
      {removing !== null && (
        <RemoveTemplateVersionModal
          key={removingKey}
          environment={environmentId}
          version={removing}
          onClose={closeRemove}
          onRemoved={() => {
            onNotify(`Removed template v${removing}`);
            void onChanged();
          }}
        />
      )}
    </>
  );
}

function UseTemplateVersionModal({
  environment,
  template,
  recipeDiffers,
  onClose,
  onUsed,
}: {
  environment: string;
  template: EnvironmentTemplate;
  recipeDiffers: boolean;
  onClose: () => void;
  onUsed: (restored: boolean) => void;
}) {
  const [restore, setRestore] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const submit = async (event: React.SubmitEvent) => {
    event.preventDefault();
    setSubmitting(true);
    setError(null);
    try {
      await api.useTemplateVersion(environment, template.version, restore);
      onUsed(restore);
      onClose();
    } catch (err) {
      setError(errText(err, "Failed to use the template version"));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <ModalFrame title={`Use template v${template.version}?`} onClose={() => !submitting && onClose()}>
      <form className="space-y-4 text-ui-body text-ink-2" onSubmit={(event) => void submit(event)}>
        <p>New boxes start from it until the next publish. Boxes that exist don't change.</p>
        {recipeDiffers &&
          (template.recipe_revision ? (
            <label className="flex items-start gap-2">
              <input type="checkbox" className="mt-1" checked={restore} disabled={submitting} onChange={(event) => setRestore(event.target.checked)} />
              <span>It was built from another recipe. Also restore that recipe, r{template.recipe_revision}.</span>
            </label>
          ) : (
            <p>It was built from another recipe than the current one, and no revision of it is kept.</p>
          ))}
        {error && <p role="alert" className="text-err">{error}</p>}
        <div className="flex justify-end gap-2">
          <button type="button" disabled={submitting} onClick={onClose} className="ui-button-secondary px-4">
            Cancel
          </button>
          <button type="submit" disabled={submitting} className="ui-button-primary px-4 disabled:opacity-45">
            {submitting ? "Saving..." : "Use this version"}
          </button>
        </div>
      </form>
    </ModalFrame>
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
  return (
    <DeleteModal
      name={`v${version}`}
      path={environmentURL(environment, `/templates/${version}`)}
      onDeleted={onRemoved}
      onClose={onClose}
    />
  );
}

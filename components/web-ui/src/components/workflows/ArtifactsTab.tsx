import { AddButton, RowActions, TextInput, useReadOnly } from './fields';
import { emptyArtifact, renameRefs, uniqueName, type WorkflowForm } from './workflow-model';

interface Props {
  form: WorkflowForm;
  update: (fn: (f: WorkflowForm) => WorkflowForm) => void;
}

export function ArtifactsTab({ form, update }: Props) {
  const readOnly = useReadOnly();
  const setAt = (i: number, patch: Partial<WorkflowForm['artifacts'][number]>) =>
    update((f) => {
      const artifacts = f.artifacts.map((a, j) => (j === i ? { ...a, ...patch } : a));
      const next = { ...f, artifacts };
      return patch.key !== undefined ? renameRefs(next, 'artifact', f.artifacts[i].key, patch.key) : next;
    });
  return (
    <div className="space-y-3">
      <p className="text-xs text-muted-foreground">
        Named files the steps and conditions refer to (e.g. <code>fresh:plan</code>). Paths may use placeholders.
      </p>
      <table className="w-full text-sm">
        <thead>
          <tr className="text-left text-xs text-muted-foreground">
            <th className="py-1 pr-2 font-medium w-48">Name</th>
            <th className="py-1 pr-2 font-medium">Path</th>
            <th className="py-1 pr-2 font-medium">Label</th>
            {!readOnly && <th className="w-10" />}
          </tr>
        </thead>
        <tbody>
          {form.artifacts.map((a, i) => (
            <tr key={a.uid} className="align-top">
              <td className="py-1 pr-2"><TextInput className="font-mono" value={a.key} onChange={(key) => setAt(i, { key })} /></td>
              <td className="py-1 pr-2"><TextInput className="font-mono" value={a.path} onChange={(path) => setAt(i, { path })} /></td>
              <td className="py-1 pr-2"><TextInput value={a.label} onChange={(label) => setAt(i, { label })} /></td>
              {!readOnly && (
                <td className="py-1">
                  <RowActions index={i} count={form.artifacts.length} onDelete={() => update((f) => ({ ...f, artifacts: f.artifacts.filter((_, j) => j !== i) }))} />
                </td>
              )}
            </tr>
          ))}
          {form.artifacts.length === 0 && (
            <tr><td colSpan={4} className="py-3 text-xs italic text-muted-foreground">No artifacts.</td></tr>
          )}
        </tbody>
      </table>
      <AddButton
        onClick={() => update((f) => ({ ...f, artifacts: [...f.artifacts, emptyArtifact(uniqueName('artifact', f.artifacts.map((a) => a.key)))] }))}
      >
        Add artifact
      </AddButton>
    </div>
  );
}

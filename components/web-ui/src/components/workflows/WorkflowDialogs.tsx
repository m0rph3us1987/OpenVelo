import * as React from 'react';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import type { WorkflowKind, WorkflowSummary } from '@/lib/types';
import { WORKFLOW_KINDS, WORKFLOW_NAME_RE } from '@/lib/workflow-validate';
import { SimpleSelect } from './fields';

export interface AffectedProject { id: number; name: string; slot: string }

/** New workflow: a clone of the system workflow of the chosen kind. */
export function NewWorkflowDialog({ open, onOpenChange, onCreate, taken }: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreate: (kind: WorkflowKind, name: string) => Promise<string[] | null>;
  taken: string[];
}) {
  const [kind, setKind] = React.useState<WorkflowKind>('coder');
  const [name, setName] = React.useState('');
  const [errors, setErrors] = React.useState<string[]>([]);
  const [busy, setBusy] = React.useState(false);

  React.useEffect(() => {
    if (open) { setName(''); setErrors([]); }
  }, [open]);

  const local = name === '' ? null
    : !WORKFLOW_NAME_RE.test(name) ? `name must match ${WORKFLOW_NAME_RE.source}`
      : taken.includes(name) ? `a workflow named "${name}" already exists` : null;

  const submit = async () => {
    setBusy(true);
    const errs = await onCreate(kind, name);
    setBusy(false);
    if (errs) setErrors(errs);
  };

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-md">
        <DialogHeader>
          <DialogTitle>New workflow</DialogTitle>
          <DialogDescription>Starts as a copy of the system workflow of the chosen kind.</DialogDescription>
        </DialogHeader>
        <div className="space-y-3">
          <label className="block space-y-1 text-sm">
            <span className="font-medium">Kind</span>
            <SimpleSelect value={kind} onChange={(k) => setKind(k as WorkflowKind)} options={WORKFLOW_KINDS.map((k) => ({ value: k, label: k }))} />
          </label>
          <label className="block space-y-1 text-sm">
            <span className="font-medium">Name</span>
            <Input className="font-mono" placeholder="(generated when empty)" value={name} onChange={(e) => setName(e.target.value.trim())} />
          </label>
          {[...(local ? [local] : []), ...errors].map((e, i) => <p key={i} className="text-xs text-destructive">{e}</p>)}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)}>Cancel</Button>
          <Button onClick={submit} disabled={busy || local !== null}>{busy ? 'Creating…' : 'Create'}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** Delete confirmation; after deletion lists the projects that fell back to the system workflow. */
export function DeleteWorkflowDialog({ workflow, onOpenChange, onDelete }: {
  workflow: WorkflowSummary | null;
  onOpenChange: (open: boolean) => void;
  onDelete: (id: number) => Promise<AffectedProject[] | null>;
}) {
  const [busy, setBusy] = React.useState(false);
  const [affected, setAffected] = React.useState<AffectedProject[] | null>(null);
  const [name, setName] = React.useState('');

  React.useEffect(() => {
    if (workflow) { setAffected(null); setName(workflow.name); }
  }, [workflow]);

  const confirm = async () => {
    if (!workflow) return;
    setBusy(true);
    const res = await onDelete(workflow.id);
    setBusy(false);
    if (res) setAffected(res);
  };

  return (
    <Dialog open={workflow !== null} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-md">
        <DialogHeader>
          <DialogTitle>{affected ? 'Workflow deleted' : `Delete workflow "${name}"?`}</DialogTitle>
          <DialogDescription>
            {affected
              ? affected.length === 0
                ? 'No project used it.'
                : 'These projects now use the system workflow:'
              : workflow && workflow.used_by_projects > 0
                ? `${workflow.used_by_projects} project${workflow.used_by_projects === 1 ? ' uses' : 's use'} this workflow and will fall back to the system ${workflow.kind} workflow.`
                : 'Projects using this workflow fall back to the system workflow. This cannot be undone.'}
          </DialogDescription>
        </DialogHeader>
        {affected && affected.length > 0 && (
          <ul className="max-h-60 overflow-auto text-sm space-y-1">
            {affected.map((p) => (
              <li key={`${p.id}-${p.slot}`}>
                <a className="underline" href={`/projects/${p.id}`}>{p.name}</a>
                <span className="text-muted-foreground"> ({p.slot})</span>
              </li>
            ))}
          </ul>
        )}
        <DialogFooter>
          {affected ? (
            <Button onClick={() => onOpenChange(false)}>Close</Button>
          ) : (
            <>
              <Button variant="outline" onClick={() => onOpenChange(false)}>Cancel</Button>
              <Button variant="destructive" onClick={confirm} disabled={busy}>{busy ? 'Deleting…' : 'Delete'}</Button>
            </>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** Lists errors (e.g. a rejected import). */
export function ErrorsDialog({ title, errors, onOpenChange }: {
  title: string;
  errors: string[] | null;
  onOpenChange: (open: boolean) => void;
}) {
  return (
    <Dialog open={errors !== null} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-xl">
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
        </DialogHeader>
        <ul className="max-h-80 overflow-auto text-xs font-mono text-destructive space-y-1">
          {(errors ?? []).map((e, i) => <li key={i} className="break-words">{e}</li>)}
        </ul>
        <DialogFooter>
          <Button onClick={() => onOpenChange(false)}>Close</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

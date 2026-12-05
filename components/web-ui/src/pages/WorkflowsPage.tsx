import * as React from 'react';
import { useNavigate, useParams } from 'react-router-dom';
import { Copy, Plus, Upload } from 'lucide-react';
import { Header } from '@/components/layout/Header';
import { Button } from '@/components/ui/button';
import { useAuth } from '@/context/AuthContext';
import { useToast } from '@/context/ToastContext';
import { useWorkflows } from '@/hooks/useWorkflows';
import type { Workflow, WorkflowKind, WorkflowSummary } from '@/lib/types';
import { WorkflowList } from '@/components/workflows/WorkflowList';
import { WorkflowEditor, type EditorTab } from '@/components/workflows/WorkflowEditor';
import {
  DeleteWorkflowDialog, ErrorsDialog, NewWorkflowDialog, type AffectedProject,
} from '@/components/workflows/WorkflowDialogs';

const LEAVE_MESSAGE = 'You have unsaved workflow changes. Discard them?';

async function postJson(url: string, body: unknown): Promise<{ ok: boolean; status: number; data: Record<string, unknown> }> {
  const res = await fetch(url, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
  const data = (await res.json().catch(() => ({}))) as Record<string, unknown>;
  return { ok: res.ok, status: res.status, data };
}

function errorsOf(data: Record<string, unknown>, status: number): string[] {
  if (Array.isArray(data.errors) && data.errors.length > 0) return data.errors.map(String);
  return [typeof data.error === 'string' ? data.error : `HTTP ${status}`];
}

/** Lists, inspects and (for admins) edits the coder/tester workflows. */
export function WorkflowsPage() {
  const { id: idParam } = useParams();
  const navigate = useNavigate();
  const { isAdmin, isSecurityEnabled } = useAuth();
  const { showToast } = useToast();
  const canEdit = isAdmin || !isSecurityEnabled;
  const { workflows, loading, error, refresh } = useWorkflows();

  const selectedId = idParam && /^\d+$/.test(idParam) ? Number(idParam) : null;
  const [workflow, setWorkflow] = React.useState<Workflow | null>(null);
  const [loadError, setLoadError] = React.useState<string | null>(null);
  const [tab, setTab] = React.useState<EditorTab>('general');
  const [newOpen, setNewOpen] = React.useState(false);
  const [deleting, setDeleting] = React.useState<WorkflowSummary | null>(null);
  const [importErrors, setImportErrors] = React.useState<string[] | null>(null);
  const fileRef = React.useRef<HTMLInputElement>(null);
  const dirtyRef = React.useRef(false);
  const onDirtyChange = React.useCallback((d: boolean) => { dirtyRef.current = d; }, []);

  const confirmLeave = React.useCallback(() => !dirtyRef.current || window.confirm(LEAVE_MESSAGE), []);
  const go = React.useCallback((path: string) => {
    if (!confirmLeave()) return;
    dirtyRef.current = false;
    navigate(path);
  }, [confirmLeave, navigate]);

  // Unsaved-changes guard: reloads/tab closes and in-app links.
  React.useEffect(() => {
    const beforeUnload = (e: BeforeUnloadEvent) => {
      if (!dirtyRef.current) return;
      e.preventDefault();
      e.returnValue = '';
    };
    const onClick = (e: MouseEvent) => {
      const a = (e.target as Element | null)?.closest?.('a[href]');
      if (!a || a.hasAttribute('download') || !dirtyRef.current) return;
      if (window.confirm(LEAVE_MESSAGE)) dirtyRef.current = false;
      else { e.preventDefault(); e.stopPropagation(); }
    };
    window.addEventListener('beforeunload', beforeUnload);
    document.addEventListener('click', onClick, true);
    return () => {
      window.removeEventListener('beforeunload', beforeUnload);
      document.removeEventListener('click', onClick, true);
    };
  }, []);

  // Without an id, open the first workflow.
  React.useEffect(() => {
    if (selectedId === null && !loading && workflows.length > 0) {
      const first = workflows.find((w) => w.is_system && w.kind === 'coder') ?? workflows[0];
      navigate(`/workflows/${first.id}`, { replace: true });
    }
  }, [selectedId, loading, workflows, navigate]);

  React.useEffect(() => {
    if (selectedId === null) { setWorkflow(null); return; }
    let cancelled = false;
    setLoadError(null);
    fetch(`/api/workflows/${selectedId}`)
      .then(async (res) => {
        if (!res.ok) throw new Error(res.status === 404 ? 'Workflow not found' : `HTTP ${res.status}`);
        return (await res.json()) as Workflow;
      })
      .then((w) => { if (!cancelled) setWorkflow(w); })
      .catch((err: unknown) => {
        if (!cancelled) { setWorkflow(null); setLoadError(err instanceof Error ? err.message : String(err)); }
      });
    return () => { cancelled = true; };
  }, [selectedId]);

  const openCreated = (w: Workflow, verb: string) => {
    showToast(`${verb} workflow "${w.name}"`, 'success');
    dirtyRef.current = false;
    void refresh();
    navigate(`/workflows/${w.id}`);
  };

  const cloneWorkflow = async (id: number, name?: string): Promise<string[] | null> => {
    if (!confirmLeave()) return null;
    const r = await postJson(`/api/workflows/${id}/clone`, name ? { name } : {});
    if (!r.ok) return errorsOf(r.data, r.status);
    openCreated(r.data as unknown as Workflow, 'Created');
    return null;
  };

  const onClone = async () => {
    if (!workflow) return;
    const errs = await cloneWorkflow(workflow.id);
    if (errs) showToast(errs.join('; '), 'error');
  };

  const onCreate = async (kind: WorkflowKind, name: string): Promise<string[] | null> => {
    const system = workflows.find((w) => w.is_system && w.kind === kind);
    if (!system) return [`no system ${kind} workflow to start from`];
    const errs = await cloneWorkflow(system.id, name || undefined);
    if (!errs) setNewOpen(false);
    return errs;
  };

  const onImportFile = async (file: File) => {
    if (!confirmLeave()) return;
    const text = await file.text();
    const r = await postJson('/api/workflows/import', { yaml: text });
    if (r.ok) openCreated(r.data as unknown as Workflow, 'Imported');
    else setImportErrors(errorsOf(r.data, r.status));
  };

  const onDelete = async (id: number): Promise<AffectedProject[] | null> => {
    const res = await fetch(`/api/workflows/${id}`, { method: 'DELETE' });
    const data = (await res.json().catch(() => ({}))) as Record<string, unknown>;
    if (!res.ok) {
      showToast(errorsOf(data, res.status).join('; '), 'error');
      return null;
    }
    dirtyRef.current = false;
    void refresh();
    if (id === selectedId) navigate('/workflows');
    return Array.isArray(data.affected_projects) ? (data.affected_projects as AffectedProject[]) : [];
  };

  const otherNames = React.useMemo(
    () => workflows.filter((w) => w.id !== selectedId).map((w) => w.name),
    [workflows, selectedId],
  );
  const summary = workflows.find((w) => w.id === selectedId) ?? null;

  return (
    <div className="h-screen flex flex-col bg-background overflow-hidden">
      <Header />
      <main className="flex min-h-0 flex-1 overflow-hidden">
        <aside className="flex w-72 shrink-0 flex-col border-r border-border bg-card">
          <div className="flex items-center gap-2 border-b border-border px-3 py-3">
            <h1 className="text-base font-semibold">Workflows</h1>
            {canEdit && (
              <div className="ml-auto flex gap-1">
                <Button size="sm" variant="outline" onClick={() => setNewOpen(true)} title="New workflow (copy of a system workflow)">
                  <Plus />New
                </Button>
                <Button size="sm" variant="outline" onClick={() => fileRef.current?.click()} title="Import a workflow YAML file">
                  <Upload />Import
                </Button>
                <input
                  ref={fileRef}
                  type="file"
                  accept=".yaml,.yml,text/yaml,application/x-yaml"
                  className="hidden"
                  onChange={(e) => {
                    const f = e.target.files?.[0];
                    e.target.value = '';
                    if (f) void onImportFile(f);
                  }}
                />
              </div>
            )}
          </div>
          <div className="min-h-0 flex-1 overflow-auto p-2">
            {loading && <p className="px-2 text-sm text-muted-foreground">Loading…</p>}
            {error && <p className="px-2 text-sm text-destructive">{error}</p>}
            <WorkflowList workflows={workflows} selectedId={selectedId} onSelect={(id) => id !== selectedId && go(`/workflows/${id}`)} />
          </div>
          {!canEdit && (
            <p className="border-t border-border px-3 py-2 text-xs text-muted-foreground">Read-only: only administrators can manage workflows.</p>
          )}
        </aside>
        <section className="min-w-0 flex-1 overflow-hidden">
          {loadError ? (
            <p className="p-6 text-sm text-destructive">{loadError}</p>
          ) : workflow && workflow.id === selectedId ? (
            <WorkflowEditor
              key={`${workflow.id}:${workflow.updated_at}`}
              workflow={workflow}
              otherNames={otherNames}
              canEdit={canEdit}
              tab={tab}
              onTabChange={setTab}
              onDirtyChange={onDirtyChange}
              onSaved={(w) => {
                dirtyRef.current = false;
                setWorkflow(w);
                void refresh();
                showToast(`Saved workflow "${w.name}"`, 'success');
              }}
              onClone={onClone}
              onDelete={() => summary && setDeleting(summary)}
            />
          ) : (
            <div className="flex h-full items-center justify-center text-sm text-muted-foreground">
              {selectedId !== null ? 'Loading…' : (
                <span className="flex items-center gap-2"><Copy className="h-4 w-4" />Select a workflow</span>
              )}
            </div>
          )}
        </section>
      </main>
      {canEdit && (
        <>
          <NewWorkflowDialog open={newOpen} onOpenChange={setNewOpen} onCreate={onCreate} taken={workflows.map((w) => w.name)} />
          <DeleteWorkflowDialog workflow={deleting} onOpenChange={(o) => !o && setDeleting(null)} onDelete={onDelete} />
          <ErrorsDialog title="Import rejected" errors={importErrors} onOpenChange={(o) => !o && setImportErrors(null)} />
        </>
      )}
    </div>
  );
}

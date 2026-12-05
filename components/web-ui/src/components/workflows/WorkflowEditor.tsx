import * as React from 'react';
import { CircleAlert, CircleCheck, Copy, Download, Lock, Save, Trash2 } from 'lucide-react';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { Button } from '@/components/ui/button';
import { Badge } from '@/components/ui/badge';
import { validateWorkflowYaml } from '@/lib/workflow-validate';
import type { Workflow } from '@/lib/types';
import { ReadOnlyContext, monoTextarea } from './fields';
import { GeneralTab } from './GeneralTab';
import { RolesTab } from './RolesTab';
import { ArtifactsTab } from './ArtifactsTab';
import { StepsTab } from './StepsTab';
import { formToYaml, rebaseForm, yamlToForm, type WorkflowForm } from './workflow-model';

export type EditorTab = 'general' | 'roles' | 'artifacts' | 'steps' | 'yaml';

interface Props {
  workflow: Workflow;
  /** Names of the other workflows (uniqueness check). */
  otherNames: string[];
  /** The user may manage workflows (admin). */
  canEdit: boolean;
  tab: EditorTab;
  onTabChange: (tab: EditorTab) => void;
  onDirtyChange: (dirty: boolean) => void;
  onSaved: (workflow: Workflow) => void;
  onClone: () => void;
  onDelete: () => void;
}

export function WorkflowEditor({ workflow, otherNames, canEdit, tab, onTabChange, onDirtyChange, onSaved, onClone, onDelete }: Props) {
  const readOnly = !canEdit || !!workflow.is_system;
  const [yaml, setYaml] = React.useState(workflow.yaml);
  const [form, setForm] = React.useState<WorkflowForm | null>(() => yamlToForm(workflow.yaml).form ?? null);
  const [yamlError, setYamlError] = React.useState<string | null>(null);
  const [errors, setErrors] = React.useState<string[]>([]);
  const [serverErrors, setServerErrors] = React.useState<string[]>([]);
  const [saving, setSaving] = React.useState(false);
  const [showErrors, setShowErrors] = React.useState(true);
  const yamlRef = React.useRef(yaml);
  const formRef = React.useRef(form);

  const dirty = yaml !== workflow.yaml;
  React.useEffect(() => onDirtyChange(dirty), [dirty, onDirtyChange]);

  // Live validation (the same validator the API runs), debounced.
  React.useEffect(() => {
    const t = setTimeout(() => {
      const taken = new Set(otherNames);
      setErrors(validateWorkflowYaml(yaml, { isNameTaken: (n) => taken.has(n) }).errors);
    }, 300);
    return () => clearTimeout(t);
  }, [yaml, otherNames]);

  const update = React.useCallback((fn: (f: WorkflowForm) => WorkflowForm) => {
    const cur = formRef.current;
    if (!cur) return;
    const next = fn(cur);
    const text = formToYaml(next, yamlRef.current);
    yamlRef.current = text;
    formRef.current = rebaseForm(next);
    setYaml(text);
    setForm(formRef.current);
    setServerErrors([]);
  }, []);

  const onYamlChange = (text: string) => {
    yamlRef.current = text;
    setYaml(text);
    setServerErrors([]);
    const r = yamlToForm(text);
    if (r.form) {
      formRef.current = r.form;
      setForm(r.form);
      setYamlError(null);
    } else {
      setYamlError(r.error ?? 'invalid YAML');
    }
  };

  const save = async () => {
    setSaving(true);
    try {
      const res = await fetch(`/api/workflows/${workflow.id}`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ yaml }),
      });
      const body = await res.json().catch(() => ({}));
      if (res.ok) {
        onSaved(body as Workflow);
      } else {
        setServerErrors(Array.isArray(body.errors) && body.errors.length > 0 ? body.errors : [body.error ?? `HTTP ${res.status}`]);
        setShowErrors(true);
      }
    } catch (err) {
      setServerErrors([err instanceof Error ? err.message : String(err)]);
    } finally {
      setSaving(false);
    }
  };

  const allErrors = [...serverErrors, ...errors.filter((e) => !serverErrors.includes(e))];
  const formDisabled = !form || (yamlError !== null);

  return (
    <ReadOnlyContext.Provider value={readOnly}>
      <div className="flex h-full min-h-0 flex-col">
        <div className="flex flex-wrap items-center gap-2 border-b border-border px-4 py-3">
          <h2 className="font-mono text-base font-semibold truncate">{workflow.name}</h2>
          <Badge variant="outline">{workflow.kind}</Badge>
          {!!workflow.is_system && <Badge variant="secondary"><Lock className="mr-1 h-3 w-3" />system</Badge>}
          {dirty && <span className="text-xs text-amber-600 dark:text-amber-400">unsaved changes</span>}
          <div className="ml-auto flex flex-wrap items-center gap-2">
            {allErrors.length === 0 ? (
              <span className="flex items-center gap-1 text-xs text-green-600 dark:text-green-400"><CircleCheck className="h-4 w-4" />valid</span>
            ) : (
              <button type="button" onClick={() => setShowErrors((v) => !v)} className="flex items-center gap-1 text-xs text-destructive">
                <CircleAlert className="h-4 w-4" />{allErrors.length} problem{allErrors.length === 1 ? '' : 's'}
              </button>
            )}
            <Button variant="outline" size="sm" asChild>
              <a href={`/api/workflows/${workflow.id}/export`} download={`${workflow.name}.yaml`} title="Download the saved YAML">
                <Download />Export
              </a>
            </Button>
            {canEdit && (
              <Button variant="outline" size="sm" onClick={onClone}>
                <Copy />{workflow.is_system ? 'Clone to edit' : 'Clone'}
              </Button>
            )}
            {canEdit && !workflow.is_system && (
              <>
                <Button variant="outline" size="sm" className="text-destructive" onClick={onDelete}>
                  <Trash2 />Delete
                </Button>
                <Button size="sm" onClick={save} disabled={!dirty || saving || errors.length > 0}>
                  <Save />{saving ? 'Saving…' : 'Save'}
                </Button>
              </>
            )}
          </div>
        </div>

        {readOnly && (
          <div className="border-b border-border bg-muted/50 px-4 py-2 text-xs text-muted-foreground">
            {workflow.is_system
              ? 'System workflows are read-only.' + (canEdit ? ' Clone it to make an editable copy.' : '')
              : 'Read-only: only administrators can edit workflows.'}
          </div>
        )}

        {showErrors && allErrors.length > 0 && (
          <ul className="max-h-40 overflow-auto border-b border-border bg-destructive/5 px-4 py-2 text-xs text-destructive space-y-0.5" aria-label="Validation problems">
            {allErrors.map((e, i) => <li key={i} className="font-mono break-words">{e}</li>)}
          </ul>
        )}

        <Tabs value={tab} onValueChange={(v) => onTabChange(v as EditorTab)} className="flex min-h-0 flex-1 flex-col">
          <div className="px-4 pt-3">
            <TabsList>
              <TabsTrigger value="general" disabled={formDisabled}>General</TabsTrigger>
              <TabsTrigger value="roles" disabled={formDisabled}>Roles{form ? ` (${form.roles.length})` : ''}</TabsTrigger>
              <TabsTrigger value="artifacts" disabled={formDisabled}>Artifacts{form ? ` (${form.artifacts.length})` : ''}</TabsTrigger>
              <TabsTrigger value="steps" disabled={formDisabled}>Steps{form ? ` (${form.steps.length})` : ''}</TabsTrigger>
              <TabsTrigger value="yaml">YAML</TabsTrigger>
            </TabsList>
          </div>
          <div className="min-h-0 flex-1 overflow-auto px-4 py-3">
            {form && !formDisabled && (
              <>
                <TabsContent value="general" className="mt-0"><GeneralTab form={form} update={update} /></TabsContent>
                <TabsContent value="roles" className="mt-0"><RolesTab form={form} update={update} /></TabsContent>
                <TabsContent value="artifacts" className="mt-0"><ArtifactsTab form={form} update={update} /></TabsContent>
                <TabsContent value="steps" className="mt-0"><StepsTab form={form} update={update} /></TabsContent>
              </>
            )}
            <TabsContent value="yaml" className="mt-0 h-full">
              {yamlError && <p className="mb-2 text-xs text-destructive">The form is out of sync until the YAML parses: {yamlError}</p>}
              <textarea
                aria-label="Workflow YAML"
                className={`${monoTextarea} h-full min-h-[60vh] resize-none`}
                value={yaml}
                readOnly={readOnly}
                spellCheck={false}
                onChange={(e) => onYamlChange(e.target.value)}
              />
            </TabsContent>
          </div>
        </Tabs>
      </div>
    </ReadOnlyContext.Provider>
  );
}

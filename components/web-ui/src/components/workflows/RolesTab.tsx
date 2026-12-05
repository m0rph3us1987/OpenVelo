import * as React from 'react';
import { Badge } from '@/components/ui/badge';
import { WORKFLOW_SCHEMA } from '@/lib/workflow-validate';
import {
  AddButton, Checkbox, Field, LinesInput, MasterList, MultiToggle, NumberInput, RowActions, Section, SimpleSelect,
  TextArea, TextInput, useReadOnly,
} from './fields';
import { PlaceholderHint } from './GeneralTab';
import { emptyRole, renameRefs, uniqueName, type RoleForm, type WorkflowForm } from './workflow-model';

interface Props {
  form: WorkflowForm;
  update: (fn: (f: WorkflowForm) => WorkflowForm) => void;
}

/** Roles the builtins of the workflow need (with a prompt_text). */
function builtinRoles(form: WorkflowForm): Map<string, string> {
  const out = new Map<string, string>();
  for (const s of form.steps) {
    if (s.type !== 'builtin') continue;
    for (const r of WORKFLOW_SCHEMA.builtins.find((b) => b.name === s.builtin)?.roles ?? []) out.set(r, s.builtin);
  }
  return out;
}

export function RolesTab({ form, update }: Props) {
  const readOnly = useReadOnly();
  const [selected, setSelected] = React.useState(0);
  const sel = Math.min(selected, form.roles.length - 1);
  const role = sel >= 0 ? form.roles[sel] : undefined;
  const needed = builtinRoles(form);
  const stageIds = form.steps.filter((s) => s.type === 'coordinator').map((s) => s.id);
  const placeholderExtra = role && needed.has(role.key) ? WORKFLOW_SCHEMA.builtin_placeholders[needed.get(role.key)!] ?? [] : [];

  const setRole = (patch: Partial<RoleForm>) =>
    update((f) => {
      const roles = f.roles.map((r, j) => (j === sel ? { ...r, ...patch } : r));
      const next = { ...f, roles };
      return patch.key !== undefined ? renameRefs(next, 'role', f.roles[sel].key, patch.key) : next;
    });

  return (
    <div className="grid gap-4 md:grid-cols-[200px_1fr]">
      <div className="space-y-2">
        <MasterList
          items={form.roles}
          selected={sel}
          onSelect={setSelected}
          keyOf={(r) => r.uid}
          render={(r) => (
            <span className="flex items-center justify-between gap-2">
              <span className="font-mono truncate">{r.key || '(unnamed)'}</span>
              <span className="text-[10px] text-muted-foreground">{r.phase || WORKFLOW_SCHEMA.default_phase}</span>
            </span>
          )}
        />
        {form.roles.length === 0 && <p className="text-xs italic text-muted-foreground">No roles.</p>}
        <AddButton
          onClick={() => {
            update((f) => ({ ...f, roles: [...f.roles, emptyRole(uniqueName('role', f.roles.map((r) => r.key)))] }));
            setSelected(form.roles.length);
          }}
        >
          Add role
        </AddButton>
      </div>

      {role ? (
        <div className="space-y-4 min-w-0">
          <div className="flex items-end gap-3">
            <Field label="Role name" className="flex-1">
              <TextInput className="font-mono" value={role.key} onChange={(key) => setRole({ key })} />
            </Field>
            {needed.has(role.key) && <Badge variant="secondary" className="mb-2">used by builtin {needed.get(role.key)}</Badge>}
            {!readOnly && (
              <div className="mb-1">
                <RowActions index={sel} count={form.roles.length} onDelete={() => update((f) => ({ ...f, roles: f.roles.filter((_, j) => j !== sel) }))} />
              </div>
            )}
          </div>
          <div className="grid gap-4 sm:grid-cols-3">
            <Field label="Phase" hint="LLM endpoint, model and context window.">
              <SimpleSelect
                value={role.phase}
                onChange={(phase) => setRole({ phase })}
                options={[
                  { value: '', label: `${WORKFLOW_SCHEMA.default_phase} (default)` },
                  ...WORKFLOW_SCHEMA.phases.map((p) => ({ value: p, label: p })),
                ]}
              />
            </Field>
            <Field label="Tools">
              <SimpleSelect
                value={role.tools}
                onChange={(tools) => setRole({ tools })}
                options={[
                  { value: '', label: `${WORKFLOW_SCHEMA.default_tools} (default)` },
                  ...WORKFLOW_SCHEMA.tools.map((t) => ({ value: t, label: t })),
                ]}
              />
            </Field>
            <Field label="Max steps" hint="0 = the job's default.">
              <NumberInput value={role.max_steps} onChange={(max_steps) => setRole({ max_steps })} />
            </Field>
          </div>
          <Checkbox checked={role.serial_tools} onChange={(serial_tools) => setRole({ serial_tools })} label="Serial tools (run tool calls one at a time)" />
          <Field label="Prompt" hint={<PlaceholderHint extra={placeholderExtra} />}>
            <TextArea mono rows={18} value={role.prompt_text} onChange={(prompt_text) => setRole({ prompt_text })} />
          </Field>
          <div className="grid gap-4 lg:grid-cols-2">
            <Field label="Note" hint="Appended to a subagent's prompt.">
              <TextArea rows={4} value={role.note} onChange={(note) => setRole({ note })} />
            </Field>
            <Field label="Intro" hint="Put unrendered in front of a task agent's prompt.">
              <TextArea rows={4} value={role.intro} onChange={(intro) => setRole({ intro })} />
            </Field>
          </div>
          <Section
            title="Write rules"
            actions={<AddButton onClick={() => setRole({ write: [...role.write, { mode: 'file', path: '', stages: [] }] })}>Add rule</AddButton>}
          >
            {role.write.length === 0 && (
              <p className="text-xs italic text-muted-foreground">
                None: a full role writes the repository, /tmp and the data volume; a read-only role writes nothing.
              </p>
            )}
            {role.write.map((w, i) => {
              const setW = (patch: Partial<typeof w>) => setRole({ write: role.write.map((x, j) => (j === i ? { ...x, ...patch } : x)) });
              return (
                <div key={i} className="flex flex-wrap items-start gap-2 border-t border-border pt-2 first:border-0 first:pt-0">
                  <SimpleSelect
                    className="w-28"
                    value={w.mode}
                    onChange={(mode) => setW({ mode: mode as 'file' | 'under' })}
                    options={[{ value: 'file', label: 'file' }, { value: 'under', label: 'under' }]}
                  />
                  <TextInput className="flex-1 min-w-[12rem] font-mono" value={w.path} placeholder="path" onChange={(path) => setW({ path })} />
                  <div className="basis-full sm:basis-auto">
                    <span className="mr-2 text-xs text-muted-foreground">Stages:</span>
                    <MultiToggle value={w.stages} options={stageIds} onChange={(stages) => setW({ stages })} empty="no coordinator steps" />
                  </div>
                  <RowActions index={i} count={role.write.length} onDelete={() => setRole({ write: role.write.filter((_, j) => j !== i) })} />
                </div>
              );
            })}
          </Section>
          <Field label="MCP deny" hint="Regular expressions of MCP tool names the role does not get, one per line.">
            <LinesInput value={role.mcp_deny} onChange={(mcp_deny) => setRole({ mcp_deny })} />
          </Field>
        </div>
      ) : (
        <p className="text-sm text-muted-foreground">Select or add a role.</p>
      )}
    </div>
  );
}

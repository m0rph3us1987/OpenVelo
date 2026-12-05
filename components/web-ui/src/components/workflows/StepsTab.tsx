import * as React from 'react';
import { Badge } from '@/components/ui/badge';
import { WORKFLOW_SCHEMA } from '@/lib/workflow-validate';
import {
  AddButton, Checkbox, ConditionInput, Field, MasterList, MultiToggle, NumberInput, RowActions, Section, SimpleSelect,
  TextArea, TextInput, useReadOnly, type SelectOption,
} from './fields';
import {
  STEP_TYPES, builtinsForKind, emptyStep, moveItem, renameRefs, uniqueName,
  type RouteForm, type RuleForm, type StepForm, type StepType, type WorkflowForm,
} from './workflow-model';

interface Props {
  form: WorkflowForm;
  update: (fn: (f: WorkflowForm) => WorkflowForm) => void;
}

const END = WORKFLOW_SCHEMA.end;

function stepSummary(s: StepForm): string {
  switch (s.type) {
    case 'builtin': return s.builtin;
    case 'coordinator': return s.coordinator.roles.join(', ');
    case 'agent': return s.agent.role;
    default: return s.run.split('\n')[0];
  }
}

function RulesEditor({ rules, artifacts, onChange }: { rules: RuleForm[]; artifacts: string[]; onChange: (r: RuleForm[]) => void }) {
  return (
    <Section title="Require" actions={<AddButton onClick={() => onChange([...rules, { if: 'failed', error: '' }])}>Add rule</AddButton>}>
      {rules.length === 0 && <p className="text-xs italic text-muted-foreground">No rules. The first rule whose condition holds rejects the step.</p>}
      {rules.map((r, i) => (
        <div key={i} className="flex flex-wrap items-start gap-2 border-t border-border pt-2 first:border-0 first:pt-0">
          <ConditionInput value={r.if} artifacts={artifacts} onChange={(v) => onChange(rules.map((x, j) => (j === i ? { ...x, if: v } : x)))} />
          <TextInput
            className="flex-1 min-w-[14rem]"
            placeholder="error ({{ARTIFACT}}, {{DETAIL}})"
            value={r.error}
            onChange={(error) => onChange(rules.map((x, j) => (j === i ? { ...x, error } : x)))}
          />
          <RowActions index={i} count={rules.length} onDelete={() => onChange(rules.filter((_, j) => j !== i))} />
        </div>
      ))}
    </Section>
  );
}

function RoutesEditor({ routes, artifacts, nextOptions, onChange }: {
  routes: RouteForm[]; artifacts: string[]; nextOptions: SelectOption[]; onChange: (r: RouteForm[]) => void;
}) {
  const set = (i: number, patch: Partial<RouteForm>) => onChange(routes.map((x, j) => (j === i ? { ...x, ...patch } : x)));
  return (
    <Section
      title="Routes"
      actions={<AddButton onClick={() => onChange([...routes, { if: 'failed', failure: '', log: '', next: END }])}>Add route</AddButton>}
    >
      {routes.length === 0 && <p className="text-xs italic text-muted-foreground">No routes: the step continues with its next step.</p>}
      {routes.map((r, i) => (
        <div key={i} className="space-y-2 border-t border-border pt-2 first:border-0 first:pt-0">
          <div className="flex flex-wrap items-center gap-2">
            <span className="text-xs font-medium text-muted-foreground w-6">if</span>
            <ConditionInput value={r.if} artifacts={artifacts} onChange={(v) => set(i, { if: v })} />
            <span className="text-xs font-medium text-muted-foreground">→</span>
            <SimpleSelect className="w-44" ariaLabel="route next" value={r.next} options={nextOptions} placeholder="next step" onChange={(next) => set(i, { next })} />
            <div className="ml-auto">
              <RowActions index={i} count={routes.length} onMove={(to) => onChange(moveItem(routes, i, to))} onDelete={() => onChange(routes.filter((_, j) => j !== i))} />
            </div>
          </div>
          <div className="grid gap-2 sm:grid-cols-2 pl-8">
            <TextInput placeholder="failure ({{SUMMARY}}, {{DETAIL}}, …)" value={r.failure} onChange={(failure) => set(i, { failure })} />
            <TextInput placeholder="log line" value={r.log} onChange={(log) => set(i, { log })} />
          </div>
        </div>
      ))}
    </Section>
  );
}

function StepDetail({ form, index, update, select }: {
  form: WorkflowForm; index: number; update: Props['update']; select: (i: number) => void;
}) {
  const readOnly = useReadOnly();
  const step = form.steps[index];
  const artifacts = form.artifacts.map((a) => a.key);
  const roleNames = form.roles.map((r) => r.key);
  const builtins = builtinsForKind(form.kind);
  const stepIds = form.steps.map((s) => s.id).filter((id) => id !== '');
  const routeNext: SelectOption[] = [...stepIds.map((id) => ({ value: id, label: id })), { value: END, label: `${END} (finish)` }];

  const set = (patch: Partial<StepForm>) =>
    update((f) => {
      const steps = f.steps.map((s, j) => (j === index ? { ...s, ...patch } : s));
      const next = { ...f, steps };
      return patch.id !== undefined ? renameRefs(next, 'step', f.steps[index].id, patch.id) : next;
    });
  const setCoord = (patch: Partial<StepForm['coordinator']>) => set({ coordinator: { ...step.coordinator, ...patch } });
  const setAgent = (patch: Partial<StepForm['agent']>) => set({ agent: { ...step.agent, ...patch } });

  const removes = step.before.filter((b) => b.startsWith('remove:')).map((b) => b.slice('remove:'.length));
  const otherBefore = step.before.filter((b) => !b.startsWith('remove:'));

  return (
    <div className="space-y-4 min-w-0">
      <div className="flex flex-wrap items-end gap-3">
        <Field label="Step id" className="w-56">
          <TextInput className="font-mono" value={step.id} onChange={(id) => set({ id })} />
        </Field>
        <Field label="Type" className="w-44">
          <SimpleSelect
            value={step.type}
            options={STEP_TYPES.map((t) => ({ value: t, label: t }))}
            onChange={(t) => {
              const type = t as StepType;
              set(type === 'builtin' && step.builtin === '' ? { type, builtin: builtins[0]?.name ?? '' } : { type });
            }}
          />
        </Field>
        {!readOnly && (
          <div className="mb-1 ml-auto">
            <RowActions
              index={index}
              count={form.steps.length}
              onMove={(to) => {
                update((f) => ({ ...f, steps: moveItem(f.steps, index, to) }));
                select(to);
              }}
              onDelete={() => update((f) => ({ ...f, steps: f.steps.filter((_, j) => j !== index) }))}
            />
          </div>
        )}
      </div>

      {step.type === 'builtin' && (
        <Field label="Builtin" hint={WORKFLOW_SCHEMA.builtins.find((b) => b.name === step.builtin)?.description}>
          <SimpleSelect
            value={step.builtin}
            onChange={(builtin) => set({ builtin })}
            options={builtins.map((b) => ({
              value: b.name,
              label: b.roles.length > 0 ? `${b.name} (role: ${b.roles.join(', ')})` : b.name,
              title: b.description,
            }))}
          />
        </Field>
      )}

      {step.type === 'coordinator' && (
        <div className="space-y-4">
          <Field label="Subagent roles" hint="Roles the coordinator may spawn in this stage (the workflow also needs a 'coordinator' role).">
            <MultiToggle value={step.coordinator.roles} options={roleNames.filter((r) => r !== 'coordinator')} onChange={(roles) => setCoord({ roles })} />
          </Field>
          <Field label="Goal">
            <TextArea rows={5} value={step.coordinator.goal} onChange={(goal) => setCoord({ goal })} />
          </Field>
          <Field label="Artifacts" hint="Listed in the stage turn.">
            <MultiToggle value={step.coordinator.artifacts} options={artifacts} onChange={(a) => setCoord({ artifacts: a })} />
          </Field>
          <Checkbox
            checked={step.coordinator.pass_failure}
            onChange={(pass_failure) => setCoord({ pass_failure })}
            label="Pass the previous round's failure into the stage turn"
          />
          <RulesEditor rules={step.coordinator.require} artifacts={artifacts} onChange={(require) => setCoord({ require })} />
        </div>
      )}

      {step.type === 'agent' && (
        <div className="space-y-4">
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label="Role" hint="Runs one fresh task agent of this role (needs a prompt).">
              <SimpleSelect value={step.agent.role} placeholder="role" options={roleNames.map((r) => ({ value: r, label: r }))} onChange={(role) => setAgent({ role })} />
            </Field>
            <Field label="Retries" hint="Reruns while a require rule fails.">
              <NumberInput value={step.agent.retries} onChange={(retries) => setAgent({ retries })} />
            </Field>
          </div>
          <Field label="Task">
            <TextArea mono rows={8} value={step.agent.task} onChange={(task) => setAgent({ task })} />
          </Field>
          <RulesEditor rules={step.agent.require} artifacts={artifacts} onChange={(require) => setAgent({ require })} />
        </div>
      )}

      {step.type === 'run' && (
        <Field label="Command" hint="bash in the repository; a non-zero exit is 'failed'.">
          <TextArea mono rows={4} value={step.run} onChange={(run) => set({ run })} />
        </Field>
      )}

      <Section title="Options">
        <div className="grid gap-4 sm:grid-cols-3">
          <Field label="Progress">
            <SimpleSelect
              value={step.progress}
              onChange={(progress) => set({ progress })}
              options={WORKFLOW_SCHEMA.progress.map((p) => ({ value: p, label: p === '' ? 'attempt (default)' : p }))}
            />
          </Field>
          <Field label="Local runs">
            <SimpleSelect
              value={step.local}
              onChange={(local) => set({ local })}
              options={WORKFLOW_SCHEMA.local.map((l) => ({ value: l, label: l === '' ? 'run (default)' : l }))}
            />
          </Field>
          <div className="flex items-end pb-2">
            <Checkbox checked={step.attempt} onChange={(attempt) => set({ attempt })} label="Starts a new attempt" />
          </div>
        </div>
        <Field label="Before: remove artifacts">
          <MultiToggle
            value={removes}
            options={artifacts}
            onChange={(r) => set({ before: [...r.map((a) => `remove:${a}`), ...otherBefore] })}
          />
        </Field>
        {otherBefore.length > 0 && <p className="text-xs text-destructive">Unknown before actions: {otherBefore.join(', ')}</p>}
      </Section>

      <RoutesEditor routes={step.routes} artifacts={artifacts} nextOptions={routeNext} onChange={(routes) => set({ routes })} />

      <Field label="Next" hint="After the routes; default: the following step.">
        <SimpleSelect
          className="w-56"
          value={step.next}
          onChange={(next) => set({ next })}
          options={[{ value: '', label: '(following step)' }, ...routeNext]}
        />
      </Field>
    </div>
  );
}

export function StepsTab({ form, update }: Props) {
  const [selected, setSelected] = React.useState(0);
  const [newType, setNewType] = React.useState<StepType>('run');
  const readOnly = useReadOnly();
  const sel = Math.min(selected, form.steps.length - 1);

  return (
    <div className="grid gap-4 md:grid-cols-[240px_1fr]">
      <div className="space-y-2">
        <MasterList
          items={form.steps}
          selected={sel}
          onSelect={setSelected}
          keyOf={(s) => s.uid}
          render={(s, i) => (
            <span className="flex items-center gap-2 min-w-0">
              <span className="w-5 text-right text-[10px] text-muted-foreground">{i + 1}</span>
              <span className="min-w-0 flex-1">
                <span className="block font-mono truncate">{s.id || '(no id)'}</span>
                <span className="block text-[10px] text-muted-foreground truncate">{stepSummary(s)}</span>
              </span>
              <Badge variant="outline" className="px-1.5 text-[10px] font-normal">{s.type}</Badge>
            </span>
          )}
        />
        {form.steps.length === 0 && <p className="text-xs italic text-muted-foreground">No steps.</p>}
        {!readOnly && (
          <div className="flex items-center gap-2">
            <SimpleSelect
              className="w-32 h-8"
              value={newType}
              onChange={(t) => setNewType(t as StepType)}
              options={STEP_TYPES.map((t) => ({ value: t, label: t }))}
            />
            <AddButton
              onClick={() => {
                const at = sel + 1;
                update((f) => {
                  const step = emptyStep(uniqueName(newType === 'builtin' ? 'builtin' : newType, f.steps.map((s) => s.id)), newType);
                  if (newType === 'builtin') step.builtin = builtinsForKind(f.kind)[0]?.name ?? '';
                  const steps = f.steps.slice();
                  steps.splice(at, 0, step);
                  return { ...f, steps };
                });
                setSelected(at);
              }}
            >
              Add step
            </AddButton>
          </div>
        )}
      </div>
      {sel >= 0 ? <StepDetail form={form} index={sel} update={update} select={setSelected} /> : <p className="text-sm text-muted-foreground">Add a step.</p>}
    </div>
  );
}

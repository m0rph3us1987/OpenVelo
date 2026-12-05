import { WORKFLOW_SCHEMA } from '@/lib/workflow-validate';
import { Field, SimpleSelect, TextArea, TextInput } from './fields';
import { outcomesForKind, type WorkflowForm } from './workflow-model';

interface Props {
  form: WorkflowForm;
  update: (fn: (f: WorkflowForm) => WorkflowForm) => void;
}

export function PlaceholderHint({ extra = [] }: { extra?: string[] }) {
  return (
    <span>
      Placeholders:{' '}
      {[...WORKFLOW_SCHEMA.placeholders, ...extra].map((p) => (
        <code key={p} className="mr-1 rounded bg-muted px-1 font-mono text-[10px]">{`{{${p}}}`}</code>
      ))}
    </span>
  );
}

export function GeneralTab({ form, update }: Props) {
  const kindSpec = WORKFLOW_SCHEMA.kinds.find((k) => k.name === form.kind);
  const outcomes = outcomesForKind(form.kind);
  return (
    <div className="grid gap-4 max-w-3xl">
      <div className="grid gap-4 sm:grid-cols-2">
        <Field label="Name" hint="Lowercase letters, digits, - and _ (unique).">
          <TextInput value={form.name} onChange={(name) => update((f) => ({ ...f, name }))} />
        </Field>
        <Field label="Kind" hint={kindSpec?.description}>
          <TextInput value={form.kind} onChange={() => undefined} disabled />
        </Field>
      </div>
      <Field label="Description">
        <TextArea rows={3} value={form.description} onChange={(description) => update((f) => ({ ...f, description }))} />
      </Field>
      <Field
        label="Outcome"
        hint={kindSpec?.outcome ? `A ${form.kind} workflow must report the ${kindSpec.outcome} outcome.` : 'Reporter of the finish fields.'}
      >
        <SimpleSelect
          value={form.outcome}
          onChange={(outcome) => update((f) => ({ ...f, outcome }))}
          options={[
            { value: '', label: kindSpec?.outcome ? `${kindSpec.outcome} (kind default)` : 'none (kind default)' },
            ...outcomes.map((o) => ({ value: o.name, label: o.name, title: o.description })),
          ]}
        />
      </Field>
      <Field
        label="Exhausted message"
        hint={<>Error when an attempt step runs more often than the job's retry limit. Also <code>{'{{MAX}}'}</code>, <code>{'{{FAILURE}}'}</code>.</>}
      >
        <TextArea rows={3} mono value={form.exhausted} onChange={(exhausted) => update((f) => ({ ...f, exhausted }))} />
      </Field>
      <p className="text-[11px] text-muted-foreground"><PlaceholderHint /></p>
    </div>
  );
}

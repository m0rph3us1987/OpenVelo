import * as React from 'react';
import { ArrowDown, ArrowUp, Plus, Trash2 } from 'lucide-react';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Button } from '@/components/ui/button';
import { cn } from '@/lib/utils';
import { WORKFLOW_SCHEMA, conditionSyntax } from '@/lib/workflow-validate';
import { conditionSpec, joinCondition, splitCondition } from './workflow-model';

/** True when the editor shows a workflow that cannot be edited. */
export const ReadOnlyContext = React.createContext(false);
export const useReadOnly = () => React.useContext(ReadOnlyContext);

export const monoTextarea =
  'flex w-full rounded-md border border-input bg-background px-3 py-2 font-mono text-xs leading-relaxed ring-offset-background placeholder:text-muted-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-70';

export function Field({ label, hint, children, className }: {
  label: string; hint?: React.ReactNode; children: React.ReactNode; className?: string;
}) {
  return (
    <div className={cn('space-y-1.5', className)}>
      <Label className="text-xs font-medium text-muted-foreground">{label}</Label>
      {children}
      {hint && <p className="text-[11px] text-muted-foreground">{hint}</p>}
    </div>
  );
}

const EMPTY = '__empty__';

export interface SelectOption { value: string; label: string; title?: string }

/** Select that accepts '' as a value and shows unknown values instead of hiding them. */
export function SimpleSelect({ value, options, onChange, placeholder, className, ariaLabel }: {
  value: string; options: SelectOption[]; onChange: (v: string) => void; placeholder?: string; className?: string; ariaLabel?: string;
}) {
  const readOnly = useReadOnly();
  const all = options.some((o) => o.value === value) ? options : [...options, { value, label: `${value} (unknown)` }];
  return (
    <Select value={value === '' ? EMPTY : value} onValueChange={(v) => onChange(v === EMPTY ? '' : v)} disabled={readOnly}>
      <SelectTrigger className={cn('h-9 text-sm', className)} aria-label={ariaLabel}>
        <SelectValue placeholder={placeholder} />
      </SelectTrigger>
      <SelectContent>
        {all.map((o) => (
          <SelectItem key={o.value || EMPTY} value={o.value === '' ? EMPTY : o.value} title={o.title}>
            {o.label}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

/** Toggle chips for picking several names. */
export function MultiToggle({ value, options, onChange, empty = 'none available' }: {
  value: string[]; options: string[]; onChange: (v: string[]) => void; empty?: string;
}) {
  const readOnly = useReadOnly();
  const all = [...options, ...value.filter((v) => !options.includes(v))];
  if (all.length === 0) return <p className="text-xs text-muted-foreground italic">{empty}</p>;
  return (
    <div className="flex flex-wrap gap-1.5">
      {all.map((o) => {
        const on = value.includes(o);
        const unknown = !options.includes(o);
        return (
          <button
            key={o}
            type="button"
            disabled={readOnly}
            aria-pressed={on}
            onClick={() => onChange(on ? value.filter((v) => v !== o) : [...value, o])}
            className={cn(
              'rounded-full border px-2.5 py-0.5 text-xs font-mono transition-colors disabled:cursor-default',
              on ? 'border-primary bg-primary text-primary-foreground' : 'border-border bg-background text-muted-foreground hover:bg-accent',
              unknown && 'border-destructive text-destructive',
            )}
          >
            {o}
          </button>
        );
      })}
    </div>
  );
}

/** A textarea editing a list of strings, one per line. */
export function LinesInput({ value, onChange, placeholder, rows = 3 }: {
  value: string[]; onChange: (v: string[]) => void; placeholder?: string; rows?: number;
}) {
  const readOnly = useReadOnly();
  const parse = (t: string) => t.split('\n').map((s) => s.trim()).filter(Boolean);
  const [text, setText] = React.useState(value.join('\n'));
  React.useEffect(() => {
    setText((cur) => (JSON.stringify(parse(cur)) === JSON.stringify(value) ? cur : value.join('\n')));
  }, [value]);
  return (
    <textarea
      className={monoTextarea}
      rows={rows}
      value={text}
      placeholder={placeholder}
      disabled={readOnly}
      onChange={(e) => {
        setText(e.target.value);
        onChange(parse(e.target.value));
      }}
    />
  );
}

export function TextInput(props: Omit<React.ComponentProps<typeof Input>, 'onChange' | 'value'> & {
  value: string; onChange: (v: string) => void;
}) {
  const readOnly = useReadOnly();
  const { value, onChange, className, ...rest } = props;
  return (
    <Input {...rest} className={cn('h-9', className)} value={value} disabled={readOnly || rest.disabled} onChange={(e) => onChange(e.target.value)} />
  );
}

export function NumberInput({ value, onChange, min = 0 }: { value: number; onChange: (v: number) => void; min?: number }) {
  const readOnly = useReadOnly();
  return (
    <Input
      type="number"
      className="h-9"
      min={min}
      value={value === 0 ? '' : String(value)}
      placeholder="0"
      disabled={readOnly}
      onChange={(e) => {
        const n = parseInt(e.target.value, 10);
        onChange(Number.isFinite(n) ? n : 0);
      }}
    />
  );
}

export function TextArea({ value, onChange, rows = 4, mono = false, placeholder }: {
  value: string; onChange: (v: string) => void; rows?: number; mono?: boolean; placeholder?: string;
}) {
  const readOnly = useReadOnly();
  return (
    <textarea
      className={cn(monoTextarea, !mono && 'font-sans text-sm')}
      rows={rows}
      value={value}
      placeholder={placeholder}
      readOnly={readOnly}
      spellCheck={!mono}
      onChange={(e) => onChange(e.target.value)}
    />
  );
}

export function Checkbox({ checked, onChange, label }: { checked: boolean; onChange: (v: boolean) => void; label: string }) {
  const readOnly = useReadOnly();
  return (
    <label className="inline-flex items-center gap-2 text-sm cursor-pointer select-none">
      <input type="checkbox" className="h-4 w-4 accent-primary" checked={checked} disabled={readOnly} onChange={(e) => onChange(e.target.checked)} />
      {label}
    </label>
  );
}

/** Condition builder: [!] name [artifact] [text]. */
export function ConditionInput({ value, artifacts, onChange }: {
  value: string; artifacts: string[]; onChange: (v: string) => void;
}) {
  const c = splitCondition(value);
  const spec = conditionSpec(c.name);
  const set = (patch: Partial<typeof c>) => onChange(joinCondition({ ...c, ...patch }));
  return (
    <div className="flex flex-wrap items-center gap-2">
      <Checkbox checked={c.neg} onChange={(neg) => set({ neg })} label="not" />
      <SimpleSelect
        className="w-40"
        ariaLabel="condition"
        value={c.name}
        placeholder="condition"
        options={WORKFLOW_SCHEMA.conditions.map((x) => ({ value: x.name, label: x.name, title: `${conditionSyntax(x)}: ${x.description}` }))}
        onChange={(name) => set({ name })}
      />
      {(spec?.artifact || (!spec && c.artifact !== '')) && (
        <SimpleSelect
          className="w-40"
          ariaLabel="artifact"
          value={c.artifact}
          placeholder="artifact"
          options={artifacts.map((a) => ({ value: a, label: a }))}
          onChange={(artifact) => set({ artifact })}
        />
      )}
      {(spec?.arg || (!spec && c.arg !== '')) && (
        <TextInput className="w-48" placeholder="text" value={c.arg} onChange={(arg) => set({ arg })} />
      )}
    </div>
  );
}

/** Up / down / delete buttons of a list row. */
export function RowActions({ index, count, onMove, onDelete }: {
  index: number; count: number; onMove?: (to: number) => void; onDelete: () => void;
}) {
  const readOnly = useReadOnly();
  if (readOnly) return null;
  return (
    <div className="flex items-center gap-0.5 shrink-0">
      {onMove && (
        <>
          <Button type="button" variant="ghost" size="icon" className="h-7 w-7" disabled={index === 0} title="Move up" onClick={() => onMove(index - 1)}>
            <ArrowUp />
          </Button>
          <Button type="button" variant="ghost" size="icon" className="h-7 w-7" disabled={index === count - 1} title="Move down" onClick={() => onMove(index + 1)}>
            <ArrowDown />
          </Button>
        </>
      )}
      <Button type="button" variant="ghost" size="icon" className="h-7 w-7 text-destructive" title="Delete" onClick={onDelete}>
        <Trash2 />
      </Button>
    </div>
  );
}

export function AddButton({ onClick, children }: { onClick: () => void; children: React.ReactNode }) {
  const readOnly = useReadOnly();
  if (readOnly) return null;
  return (
    <Button type="button" variant="outline" size="sm" className="h-8" onClick={onClick}>
      <Plus /> {children}
    </Button>
  );
}

export function Section({ title, actions, children }: { title: string; actions?: React.ReactNode; children: React.ReactNode }) {
  return (
    <div className="space-y-2 rounded-md border border-border p-3">
      <div className="flex items-center justify-between gap-2">
        <h4 className="text-xs font-semibold uppercase tracking-wide text-muted-foreground">{title}</h4>
        {actions}
      </div>
      {children}
    </div>
  );
}

/** Two-column master/detail list used by the roles and steps tabs. */
export function MasterList<T>({ items, selected, onSelect, render, keyOf }: {
  items: T[]; selected: number; onSelect: (i: number) => void; render: (item: T, i: number) => React.ReactNode; keyOf: (item: T) => string;
}) {
  return (
    <ul className="space-y-1">
      {items.map((item, i) => (
        <li key={keyOf(item)}>
          <button
            type="button"
            onClick={() => onSelect(i)}
            className={cn(
              'w-full rounded-md px-2 py-1.5 text-left text-sm transition-colors',
              i === selected ? 'bg-accent text-accent-foreground' : 'hover:bg-accent/50',
            )}
          >
            {render(item, i)}
          </button>
        </li>
      ))}
    </ul>
  );
}

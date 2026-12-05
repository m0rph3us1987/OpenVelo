import { Label } from '@/components/ui/label';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select';
import type { WorkflowKind, WorkflowSummary } from '@/lib/types';

const SYSTEM_DEFAULT = 'system-default';

interface WorkflowSelectProps {
  id: string;
  label: string;
  kind: WorkflowKind;
  workflows: WorkflowSummary[];
  value: number | null;
  onChange: (value: number | null) => void;
}

export function WorkflowSelect({ id, label, kind, workflows, value, onChange }: WorkflowSelectProps) {
  const options = workflows.filter((w) => w.kind === kind);
  const known = value !== null && options.some((w) => w.id === value);
  return (
    <div className="space-y-1.5">
      <Label htmlFor={id}>{label}</Label>
      <Select
        value={known ? String(value) : SYSTEM_DEFAULT}
        onValueChange={(v) => onChange(v === SYSTEM_DEFAULT ? null : Number(v))}
      >
        <SelectTrigger id={id}><SelectValue /></SelectTrigger>
        <SelectContent>
          <SelectItem value={SYSTEM_DEFAULT}>System default</SelectItem>
          {options.map((w) => (
            <SelectItem key={w.id} value={String(w.id)}>
              {w.name}{w.is_system ? ' (system)' : ''}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
    </div>
  );
}

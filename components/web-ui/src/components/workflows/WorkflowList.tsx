import { Lock } from 'lucide-react';
import { Badge } from '@/components/ui/badge';
import { cn } from '@/lib/utils';
import type { WorkflowSummary } from '@/lib/types';
import { WORKFLOW_KINDS } from '@/lib/workflow-validate';

interface Props {
  workflows: WorkflowSummary[];
  selectedId: number | null;
  onSelect: (id: number) => void;
}

/** Workflows grouped by kind; system workflows first. */
export function WorkflowList({ workflows, selectedId, onSelect }: Props) {
  return (
    <nav className="space-y-4" aria-label="Workflows">
      {WORKFLOW_KINDS.map((kind) => {
        const items = workflows
          .filter((w) => w.kind === kind)
          .sort((a, b) => b.is_system - a.is_system || a.name.localeCompare(b.name));
        return (
          <div key={kind}>
            <p className="px-2 pb-1 text-xs font-semibold uppercase tracking-wider text-muted-foreground">{kind}</p>
            {items.length === 0 && <p className="px-2 text-xs italic text-muted-foreground">none</p>}
            <ul className="space-y-0.5">
              {items.map((w) => (
                <li key={w.id}>
                  <button
                    type="button"
                    onClick={() => onSelect(w.id)}
                    title={w.description ?? undefined}
                    className={cn(
                      'flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left text-sm transition-colors hover:bg-accent',
                      w.id === selectedId && 'bg-accent font-medium',
                    )}
                  >
                    <span className="min-w-0 flex-1 truncate font-mono">{w.name}</span>
                    {!!w.is_system && (
                      <Badge variant="secondary" className="px-1.5 text-[10px] font-normal"><Lock className="mr-0.5 h-2.5 w-2.5" />system</Badge>
                    )}
                    <span
                      className="text-[10px] text-muted-foreground tabular-nums"
                      title={`${w.used_by_projects} project${w.used_by_projects === 1 ? '' : 's'} use this workflow`}
                    >
                      {w.used_by_projects} proj
                    </span>
                  </button>
                </li>
              ))}
            </ul>
          </div>
        );
      })}
    </nav>
  );
}

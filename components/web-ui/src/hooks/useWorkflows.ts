import { useState, useEffect, useCallback } from 'react';
import type { WorkflowKind, WorkflowSummary } from '@/lib/types';

export interface UseWorkflowsResult {
  workflows: WorkflowSummary[];
  loading: boolean;
  error: string | null;
  refresh: () => Promise<void>;
}

/** Lists workflows from GET /api/workflows, optionally filtered by kind. */
export function useWorkflows(kind?: WorkflowKind): UseWorkflowsResult {
  const [all, setAll] = useState<WorkflowSummary[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  const refresh = useCallback(async () => {
    try {
      const res = await fetch('/api/workflows');
      if (res.ok) {
        const data = (await res.json()) as WorkflowSummary[];
        setAll(Array.isArray(data) ? data : []);
        setError(null);
      } else {
        setError(`Failed to load workflows (HTTP ${res.status})`);
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    refresh();
  }, [refresh]);

  const workflows = kind ? all.filter((w) => w.kind === kind) : all;
  return { workflows, loading, error, refresh };
}

import * as React from 'react';
import { Search, Info } from 'lucide-react';
import { Input } from '@/components/ui/input';
import { ScrollArea } from '@/components/ui/scroll-area';
import type { ModelRef } from '@/lib/llm-endpoints';

/** 1048576 → "1M", 131072 → "128k", 128000 → "128k", 1050000 → "1.1M"; '—' when unknown. */
export function formatContextTokens(tokens?: number | null): string {
  if (!tokens || tokens <= 0) return '—';
  const trim = (n: number) => String(Number(n.toFixed(1)));
  for (const [unit, binary, decimal] of [['M', 1024 * 1024, 1_000_000], ['k', 1024, 1000]] as const) {
    if (tokens % decimal === 0) return `${tokens / decimal}${unit}`;
    if (tokens % binary === 0) return `${tokens / binary}${unit}`;
    if (tokens >= decimal) return `${trim(tokens / decimal)}${unit}`;
  }
  return String(tokens);
}

/** Read-only overview of configured models; they are managed in Settings → LLM Endpoints. */
export function ModelsTab() {
  const [models, setModels] = React.useState<ModelRef[]>([]);
  const [searchQuery, setSearchQuery] = React.useState('');

  React.useEffect(() => {
    fetch('/api/models')
      .then((res) => (res.ok ? res.json() as Promise<ModelRef[]> : []))
      .then((data) => setModels(Array.isArray(data) ? data : []))
      .catch(() => { /* ignore */ });
  }, []);

  const query = searchQuery.toLowerCase();
  const groups = new Map<string, ModelRef[]>();
  models
    .filter((m) => m.value.toLowerCase().includes(query) || m.display_name.toLowerCase().includes(query))
    .sort((a, b) => a.endpoint.localeCompare(b.endpoint) || a.model_id.localeCompare(b.model_id))
    .forEach((m) => groups.set(m.endpoint, [...(groups.get(m.endpoint) ?? []), m]));

  return (
    <div className="flex flex-col h-full">
      <div className="flex items-center gap-2 pb-3 shrink-0">
        <div className="relative flex-1 max-w-xs">
          <Search className="absolute left-2.5 top-1/2 -translate-y-1/2 h-3.5 w-3.5 text-muted-foreground" />
          <Input
            className="pl-8 h-8 text-xs"
            placeholder="Search models..."
            value={searchQuery}
            onChange={(e) => setSearchQuery(e.target.value)}
          />
        </div>
      </div>
      <p className="flex items-center gap-1.5 text-xs text-muted-foreground pb-3 shrink-0">
        <Info className="h-3.5 w-3.5 shrink-0" />
        Models are managed in Settings → LLM Endpoints. Only enabled models of enabled endpoints are listed.
      </p>

      <ScrollArea className="flex-1">
        {groups.size === 0 ? (
          <div className="flex flex-col items-center justify-center h-32 text-muted-foreground">
            <p className="text-sm">No models configured.</p>
            <p className="text-xs">Add models to an endpoint in Settings → LLM Endpoints.</p>
          </div>
        ) : (
          <div className="space-y-4">
            {[...groups.entries()].map(([endpoint, list]) => (
              <section key={endpoint}>
                <h4 className="text-xs font-semibold text-muted-foreground uppercase tracking-wider px-1 pb-1 border-b border-border">{endpoint}</h4>
                <div className="space-y-1 pt-1">
                  {list.map((model) => (
                    <div key={model.value} className="grid grid-cols-[3fr_2fr_1fr_1fr] gap-4 px-1 py-1.5 items-center hover:bg-muted/50 rounded-md">
                      <span className="text-sm font-mono break-all">{model.model_id}</span>
                      <span className="text-sm text-muted-foreground truncate">{model.display_name}</span>
                      <span className="text-xs text-muted-foreground" title={`${model.context_tokens.toLocaleString()} tokens`}>
                        {formatContextTokens(model.context_tokens)}
                      </span>
                      <span className="text-xs text-muted-foreground">
                        {model.supports_reasoning ? `reasoning${model.reasoning_effort ? ` (${model.reasoning_effort})` : ''}` : ''}
                      </span>
                    </div>
                  ))}
                </div>
              </section>
            ))}
          </div>
        )}
      </ScrollArea>
    </div>
  );
}

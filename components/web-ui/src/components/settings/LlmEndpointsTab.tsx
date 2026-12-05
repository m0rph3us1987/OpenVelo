import * as React from 'react';
import {
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
  DialogFooter,
  DialogDescription,
} from '@/components/ui/dialog';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Button } from '@/components/ui/button';
import { Badge } from '@/components/ui/badge';
import { Switch } from '@/components/ui/switch';
import { useToast } from '@/context/ToastContext';
import { PasswordInput } from '@/components/settings/UsersTab';
import { Plus, Pencil, Trash2, Check, X, Sparkles, Loader2, Search } from 'lucide-react';
import type { DiscoveredModel } from '@/lib/model-discovery';
import {
  AUTH_LABELS,
  DEFAULT_BASE_URLS,
  DIALECT_LABELS,
  ENDPOINT_KINDS,
  KIND_AUTHS,
  KIND_DIALECTS,
  KIND_LABELS,
  REASONING_EFFORTS,
  kindUsesApiVersion,
  type EndpointAuth,
  type EndpointDialect,
  type EndpointKind,
  type ReasoningEffort,
} from '@/lib/llm-endpoints';

export interface LlmModelRow {
  id: number;
  endpoint_id: number;
  model_id: string;
  display_name: string;
  dialect: EndpointDialect | '';
  context_tokens: number;
  max_output_tokens: number | null;
  supports_reasoning: boolean;
  reasoning_effort: ReasoningEffort;
  enabled: boolean;
}

export interface LlmEndpointRow {
  id: number;
  name: string;
  kind: EndpointKind;
  dialect: EndpointDialect;
  base_url: string;
  api_version: string;
  auth: EndpointAuth;
  api_key_name: string;
  entra_tenant_id: string;
  entra_client_id: string;
  entra_scope: string;
  enabled: boolean;
  has_api_key: boolean;
  has_entra_client_secret: boolean;
  models: LlmModelRow[];
}

export interface EndpointFormData {
  name: string;
  kind: EndpointKind;
  dialect: EndpointDialect;
  base_url: string;
  api_version: string;
  auth: EndpointAuth;
  api_key: string;
  api_key_name: string;
  entra_tenant_id: string;
  entra_client_id: string;
  entra_client_secret: string;
  entra_scope: string;
  enabled: boolean;
}

const NAME_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/;
const MIN_CONTEXT_TOKENS = 2048;
const UNSET_EFFORT = '__unset__';

const BASE_URL_PLACEHOLDERS: Record<EndpointKind, string> = {
  openai_compat: 'https://api.openai.com/v1',
  anthropic: DEFAULT_BASE_URLS.anthropic,
  azure_openai: 'https://<resource>.openai.azure.com',
  azure_foundry: 'https://<resource>.services.ai.azure.com/models',
  anthropic_foundry: 'https://<resource>.services.ai.azure.com/anthropic',
  github_copilot: DEFAULT_BASE_URLS.github_copilot,
};

function defaultScope(kind: EndpointKind): string {
  return kind === 'anthropic_foundry' ? 'https://ai.azure.com/.default' : 'https://cognitiveservices.azure.com/.default';
}

function emptyForm(kind: EndpointKind = 'openai_compat'): EndpointFormData {
  return {
    name: '', kind, dialect: KIND_DIALECTS[kind][0], base_url: DEFAULT_BASE_URLS[kind], api_version: '',
    auth: KIND_AUTHS[kind][0], api_key: '', api_key_name: '',
    entra_tenant_id: '', entra_client_id: '', entra_client_secret: '', entra_scope: '', enabled: true,
  };
}

function formFromEndpoint(endpoint: LlmEndpointRow): EndpointFormData {
  return {
    name: endpoint.name, kind: endpoint.kind, dialect: endpoint.dialect, base_url: endpoint.base_url,
    api_version: endpoint.api_version, auth: endpoint.auth, api_key: '', api_key_name: endpoint.api_key_name,
    entra_tenant_id: endpoint.entra_tenant_id, entra_client_id: endpoint.entra_client_id,
    entra_client_secret: '', entra_scope: endpoint.entra_scope, enabled: endpoint.enabled,
  };
}

/** Switch kind: keep values valid for the new kind; a fresh form takes all defaults. */
export function applyKind(form: EndpointFormData, kind: EndpointKind, resetAll: boolean): EndpointFormData {
  const dialects = KIND_DIALECTS[kind];
  const auths = KIND_AUTHS[kind];
  const keepBaseUrl = !resetAll && form.base_url !== DEFAULT_BASE_URLS[form.kind]
    && form.kind !== 'github_copilot' && kind !== 'github_copilot';
  return {
    ...form,
    kind,
    dialect: !resetAll && dialects.includes(form.dialect) ? form.dialect : dialects[0],
    auth: !resetAll && auths.includes(form.auth) ? form.auth : auths[0],
    base_url: keepBaseUrl ? form.base_url : DEFAULT_BASE_URLS[kind],
    api_version: kindUsesApiVersion(kind) ? form.api_version : '',
    api_key_name: kind === 'openai_compat' ? form.api_key_name : '',
  };
}

function credentialStatus(endpoint: LlmEndpointRow): { label: string; ok: boolean } {
  if (endpoint.auth === 'none') return { label: 'No auth', ok: true };
  if (endpoint.auth === 'entra') return { label: endpoint.has_entra_client_secret ? 'Entra ID' : 'Entra secret missing', ok: endpoint.has_entra_client_secret };
  if (endpoint.kind === 'github_copilot') return { label: endpoint.has_api_key ? 'PAT saved' : 'PAT missing', ok: endpoint.has_api_key };
  return { label: endpoint.has_api_key ? 'Key saved' : 'Key missing', ok: endpoint.has_api_key };
}

async function errorMessage(res: Response, fallback: string): Promise<string> {
  const err = await res.json().catch(() => ({}));
  return (err as { error?: string }).error || fallback;
}

// ─── Model editor ─────────────────────────────────────────────────────────────

interface ModelFormData {
  model_id: string;
  display_name: string;
  dialect: EndpointDialect | '';
  context_tokens: string;
  max_output_tokens: string;
  supports_reasoning: boolean;
  reasoning_effort: ReasoningEffort;
  enabled: boolean;
}

function modelForm(model?: LlmModelRow): ModelFormData {
  return {
    model_id: model?.model_id ?? '',
    display_name: model?.display_name ?? '',
    dialect: model?.dialect ?? '',
    context_tokens: model ? String(model.context_tokens) : '',
    max_output_tokens: model?.max_output_tokens ? String(model.max_output_tokens) : '',
    supports_reasoning: model?.supports_reasoning ?? false,
    reasoning_effort: model?.reasoning_effort ?? '',
    enabled: model?.enabled ?? true,
  };
}

function ModelEditor({ model, endpointKind, onSave, onCancel, saving }: {
  model?: LlmModelRow;
  endpointKind?: EndpointKind;
  onSave: (data: ModelFormData) => void;
  onCancel: () => void;
  saving: boolean;
}) {
  const [form, setForm] = React.useState<ModelFormData>(() => modelForm(model));
  const set = <K extends keyof ModelFormData>(key: K) => (value: ModelFormData[K]) => setForm((f) => ({ ...f, [key]: value }));
  const prefix = model ? `model-${model.id}` : 'model-new';

  const idValid = !!form.model_id.trim() && !/\s/.test(form.model_id.trim());
  const ctx = form.context_tokens.trim();
  const ctxValid = /^\d+$/.test(ctx) && Number(ctx) >= MIN_CONTEXT_TOKENS;
  const maxOut = form.max_output_tokens.trim();
  const maxOutValid = !maxOut || (/^\d+$/.test(maxOut) && Number(maxOut) > 0);
  const canSave = idValid && ctxValid && maxOutValid && !saving;

  return (
    <div className="rounded-md border border-primary/40 bg-muted/30 p-3 space-y-3">
      <div className="grid grid-cols-2 gap-3">
        <div className="space-y-1">
          <Label htmlFor={`${prefix}-id`} className="text-xs">Model ID *</Label>
          <Input id={`${prefix}-id`} value={form.model_id} onChange={(e) => set('model_id')(e.target.value)} placeholder="e.g. gpt-5" />
        </div>
        <div className="space-y-1">
          <Label htmlFor={`${prefix}-display`} className="text-xs">Display name</Label>
          <Input id={`${prefix}-display`} value={form.display_name} onChange={(e) => set('display_name')(e.target.value)} placeholder="optional" />
        </div>
        <div className="space-y-1">
          <Label htmlFor={`${prefix}-ctx`} className="text-xs">Context tokens *</Label>
          <Input id={`${prefix}-ctx`} inputMode="numeric" value={form.context_tokens} onChange={(e) => set('context_tokens')(e.target.value)} placeholder="e.g. 128000" />
          {ctx && !ctxValid && <p className="text-xs text-destructive">Whole number ≥ {MIN_CONTEXT_TOKENS}.</p>}
        </div>
        <div className="space-y-1">
          <Label htmlFor={`${prefix}-max`} className="text-xs">Max output tokens</Label>
          <Input id={`${prefix}-max`} inputMode="numeric" value={form.max_output_tokens} onChange={(e) => set('max_output_tokens')(e.target.value)} placeholder="optional" />
          {!maxOutValid && <p className="text-xs text-destructive">Positive whole number.</p>}
        </div>
        {(!endpointKind || (endpointKind !== 'anthropic' && endpointKind !== 'anthropic_foundry')) && (
          <div className="space-y-1 col-span-2">
            <Label htmlFor={`${prefix}-dialect`} className="text-xs">API dialect</Label>
            <Select value={form.dialect || '__inherit__'} onValueChange={(v) => set('dialect')(v === '__inherit__' ? '' : v as EndpointDialect)}>
              <SelectTrigger id={`${prefix}-dialect`} aria-label="API dialect"><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value="__inherit__">Inherit from endpoint</SelectItem>
                <SelectItem value="openai_chat">Chat Completions (/chat/completions)</SelectItem>
                <SelectItem value="openai_responses">Responses (/responses)</SelectItem>
              </SelectContent>
            </Select>
          </div>
        )}
        <div className="flex items-center gap-2 pt-1">
          <Switch id={`${prefix}-reasoning`} checked={form.supports_reasoning} onCheckedChange={set('supports_reasoning')} />
          <Label htmlFor={`${prefix}-reasoning`} className="text-xs">Supports reasoning</Label>
        </div>
        <div className="flex items-center gap-2 pt-1">
          <Switch id={`${prefix}-enabled`} checked={form.enabled} onCheckedChange={set('enabled')} />
          <Label htmlFor={`${prefix}-enabled`} className="text-xs">Enabled</Label>
        </div>
        {form.supports_reasoning && (
          <div className="space-y-1 col-span-2">
            <Label htmlFor={`${prefix}-effort`} className="text-xs">Default reasoning effort</Label>
            <Select value={form.reasoning_effort || UNSET_EFFORT} onValueChange={(v) => set('reasoning_effort')(v === UNSET_EFFORT ? '' : v as ReasoningEffort)}>
              <SelectTrigger id={`${prefix}-effort`}><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value={UNSET_EFFORT}>Model default (not sent)</SelectItem>
                {REASONING_EFFORTS.filter(Boolean).map((effort) => (
                  <SelectItem key={effort} value={effort}>{effort}</SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        )}
      </div>
      <div className="flex justify-end gap-2">
        <Button type="button" size="sm" variant="outline" onClick={onCancel}>
          <X className="h-4 w-4 mr-1" />Cancel
        </Button>
        <Button type="button" size="sm" disabled={!canSave} onClick={() => onSave(form)}>
          <Check className="h-4 w-4 mr-1" />{model ? 'Save model' : 'Add model'}
        </Button>
      </div>
    </div>
  );
}

function modelBody(form: ModelFormData) {
  return {
    model_id: form.model_id.trim(),
    display_name: form.display_name.trim(),
    dialect: form.dialect,
    context_tokens: Number(form.context_tokens.trim()),
    max_output_tokens: form.max_output_tokens.trim() ? Number(form.max_output_tokens.trim()) : null,
    supports_reasoning: form.supports_reasoning,
    reasoning_effort: form.supports_reasoning ? form.reasoning_effort : '',
    enabled: form.enabled,
  };
}

interface ModelDiscoveryDialogProps {
  endpointName: string;
  discovered: DiscoveredModel[];
  onImport: (models: DiscoveredModel[]) => void;
  onClose: () => void;
  importing: boolean;
}

function ModelDiscoveryDialog({
  endpointName,
  discovered,
  onImport,
  onClose,
  importing,
}: ModelDiscoveryDialogProps) {
  const [search, setSearch] = React.useState('');
  const [selectedIds, setSelectedIds] = React.useState<Set<string>>(() => {
    return new Set(discovered.filter((m) => !m.already_added).map((m) => m.model_id));
  });

  const filtered = React.useMemo(() => {
    const q = search.trim().toLowerCase();
    if (!q) return discovered;
    return discovered.filter(
      (m) => m.model_id.toLowerCase().includes(q) || m.display_name.toLowerCase().includes(q),
    );
  }, [discovered, search]);

  const newFiltered = filtered.filter((m) => !m.already_added);
  const allNewSelected = newFiltered.length > 0 && newFiltered.every((m) => selectedIds.has(m.model_id));

  function toggleAll() {
    setSelectedIds((prev) => {
      const next = new Set(prev);
      if (allNewSelected) {
        for (const m of newFiltered) next.delete(m.model_id);
      } else {
        for (const m of newFiltered) next.add(m.model_id);
      }
      return next;
    });
  }

  function toggleOne(modelId: string) {
    setSelectedIds((prev) => {
      const next = new Set(prev);
      if (next.has(modelId)) next.delete(modelId);
      else next.add(modelId);
      return next;
    });
  }

  const selectedCount = selectedIds.size;
  const modelsToImport = discovered.filter((m) => selectedIds.has(m.model_id));

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-w-2xl max-h-[85vh] flex flex-col">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <Sparkles className="h-5 w-5 text-primary" />
            Discover Models — {endpointName}
          </DialogTitle>
          <DialogDescription>
            Found {discovered.length} model{discovered.length === 1 ? '' : 's'}. Select which models to import into this endpoint.
          </DialogDescription>
        </DialogHeader>

        <div className="flex items-center gap-2 py-1">
          <div className="relative flex-1">
            <Search className="absolute left-2.5 top-2.5 h-4 w-4 text-muted-foreground" />
            <Input
              value={search}
              onChange={(e) => setSearch(e.target.value)}
              placeholder="Filter models by id or name..."
              className="pl-9 h-9 text-sm"
              aria-label="Filter models"
            />
          </div>
          {newFiltered.length > 0 && (
            <Button type="button" variant="outline" size="sm" onClick={toggleAll}>
              {allNewSelected ? 'Deselect all' : 'Select all new'}
            </Button>
          )}
        </div>

        <div className="flex-1 min-h-0 overflow-y-auto border rounded-md p-2 space-y-1">
          {filtered.length === 0 ? (
            <p className="text-sm text-muted-foreground text-center py-6">No matching models found.</p>
          ) : (
            filtered.map((m) => {
              const isChecked = selectedIds.has(m.model_id);
              const isAdded = !!m.already_added;
              return (
                <label
                  key={m.model_id}
                  className={`flex items-center gap-3 p-2 rounded-md border text-sm transition-colors ${
                    isAdded
                      ? 'opacity-60 bg-muted/20 border-border/50 cursor-not-allowed'
                      : isChecked
                      ? 'bg-primary/5 border-primary/40 cursor-pointer'
                      : 'hover:bg-muted/50 border-border cursor-pointer'
                  }`}
                >
                  <input
                    type="checkbox"
                    className="h-4 w-4 rounded border-input accent-primary disabled:opacity-50"
                    checked={isChecked}
                    disabled={isAdded}
                    aria-label={`Select ${m.model_id}`}
                    onChange={() => !isAdded && toggleOne(m.model_id)}
                  />
                  <div className="flex-1 min-w-0">
                    <div className="flex items-center gap-2">
                      <span className="font-mono font-medium truncate">{m.model_id}</span>
                      {m.display_name && (
                        <span className="text-xs text-muted-foreground truncate">({m.display_name})</span>
                      )}
                    </div>
                    <div className="flex items-center gap-2 mt-0.5 text-xs text-muted-foreground">
                      <span>{m.context_tokens.toLocaleString()} ctx</span>
                      {m.max_output_tokens ? <span>· {m.max_output_tokens.toLocaleString()} out</span> : null}
                      {m.supports_reasoning && (
                        <Badge variant="outline" className="text-[10px] py-0 px-1.5 h-4">
                          reasoning
                        </Badge>
                      )}
                      {m.dialect && (
                        <Badge variant="outline" className="text-[10px] py-0 px-1.5 h-4 font-mono">
                          {m.dialect === 'openai_responses' ? 'responses' : m.dialect === 'openai_chat' ? 'chat' : m.dialect}
                        </Badge>
                      )}
                    </div>
                  </div>
                  {isAdded && (
                    <Badge variant="secondary" className="text-xs">
                      Already added
                    </Badge>
                  )}
                </label>
              );
            })
          )}
        </div>

        <DialogFooter className="flex items-center justify-between sm:justify-between pt-2">
          <span className="text-xs text-muted-foreground">
            {selectedCount} selected for import
          </span>
          <div className="flex gap-2">
            <Button variant="outline" size="sm" onClick={onClose} disabled={importing}>
              Cancel
            </Button>
            <Button
              size="sm"
              disabled={selectedCount === 0 || importing}
              onClick={() => onImport(modelsToImport)}
            >
              {importing ? (
                <>
                  <Loader2 className="h-4 w-4 mr-1 animate-spin" />
                  Importing...
                </>
              ) : (
                <>
                  <Check className="h-4 w-4 mr-1" />
                  Import Selected ({selectedCount})
                </>
              )}
            </Button>
          </div>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function ModelsPanel({
  endpoint,
  formData,
  onChanged,
}: {
  endpoint?: LlmEndpointRow;
  formData?: EndpointFormData;
  onChanged: () => void;
}) {
  const { showToast } = useToast();
  const [models, setModels] = React.useState<LlmModelRow[]>(endpoint?.models ?? []);
  const [editing, setEditing] = React.useState<number | 'new' | null>(null);
  const [saving, setSaving] = React.useState(false);
  const [discovering, setDiscovering] = React.useState(false);
  const [discoveredModels, setDiscoveredModels] = React.useState<DiscoveredModel[]>([]);
  const [discoveryOpen, setDiscoveryOpen] = React.useState(false);
  const [importing, setImporting] = React.useState(false);
  const endpointId = endpoint?.id;

  React.useEffect(() => {
    setModels(endpoint?.models ?? []);
    setEditing(null);
    setDiscoveryOpen(false);
    // Only reset when switching endpoints; local edits keep `models` current.
  }, [endpointId]);

  async function handleDiscover() {
    if (!endpointId) return;
    setDiscovering(true);
    try {
      const res = await fetch(`/api/llm-endpoints/${endpointId}/discover`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(formData ? { ...formData, name: formData.name.trim(), base_url: formData.base_url.trim() } : {}),
      });
      if (!res.ok) {
        showToast(await errorMessage(res, 'Failed to discover models from endpoint.'), 'error');
        return;
      }
      const data = (await res.json()) as DiscoveredModel[];
      if (data.length === 0) {
        showToast('No models discovered from endpoint.', 'error');
        return;
      }
      setDiscoveredModels(data);
      setDiscoveryOpen(true);
    } catch {
      showToast('Failed to discover models from endpoint.', 'error');
    } finally {
      setDiscovering(false);
    }
  }

  async function handleImportSelected(selected: DiscoveredModel[]) {
    if (!endpointId || selected.length === 0) return;
    setImporting(true);
    try {
      const payload = {
        models: selected.map((m) => ({
          model_id: m.model_id,
          display_name: m.display_name,
          dialect: m.dialect || '',
          context_tokens: m.context_tokens,
          max_output_tokens: m.max_output_tokens,
          supports_reasoning: m.supports_reasoning,
          reasoning_effort: m.reasoning_effort,
          enabled: true,
        })),
      };
      const res = await fetch(`/api/llm-endpoints/${endpointId}/models/bulk`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      });
      if (!res.ok) {
        showToast(await errorMessage(res, 'Failed to import models.'), 'error');
        return;
      }
      const saved = (await res.json()) as LlmModelRow[];
      setModels(saved.sort((a, b) => a.model_id.localeCompare(b.model_id)));
      setDiscoveryOpen(false);
      showToast(`Imported ${selected.length} model${selected.length === 1 ? '' : 's'}.`, 'success');
      onChanged();
    } catch {
      showToast('Failed to import models.', 'error');
    } finally {
      setImporting(false);
    }
  }

  async function save(form: ModelFormData, model?: LlmModelRow) {
    if (!endpointId) return;
    setSaving(true);
    try {
      const res = await fetch(
        model ? `/api/llm-endpoints/${endpointId}/models/${model.id}` : `/api/llm-endpoints/${endpointId}/models`,
        { method: model ? 'PUT' : 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(modelBody(form)) },
      );
      if (!res.ok) { showToast(await errorMessage(res, 'Failed to save model.'), 'error'); return; }
      const saved = await res.json() as LlmModelRow;
      setModels((list) => (model ? list.map((m) => (m.id === saved.id ? saved : m)) : [...list, saved])
        .sort((a, b) => a.model_id.localeCompare(b.model_id)));
      setEditing(null);
      onChanged();
    } catch {
      showToast('Failed to save model.', 'error');
    } finally {
      setSaving(false);
    }
  }

  async function remove(model: LlmModelRow) {
    if (!endpointId) return;
    try {
      const res = await fetch(`/api/llm-endpoints/${endpointId}/models/${model.id}`, { method: 'DELETE' });
      if (!res.ok) { showToast(await errorMessage(res, 'Failed to delete model.'), 'error'); return; }
      setModels((list) => list.filter((m) => m.id !== model.id));
      if (editing === model.id) setEditing(null);
      onChanged();
    } catch {
      showToast('Failed to delete model.', 'error');
    }
  }

  return (
    <div className="flex flex-col min-h-0 space-y-3" data-testid="models-panel">
      <div className="flex items-center justify-between">
        <h4 className="text-sm font-semibold">Models</h4>
        <div className="flex items-center gap-2">
          <Button
            type="button"
            size="sm"
            variant="outline"
            disabled={!endpointId || editing !== null || discovering}
            onClick={handleDiscover}
          >
            {discovering ? <Loader2 className="h-4 w-4 mr-1 animate-spin" /> : <Sparkles className="h-4 w-4 mr-1" />}
            {discovering ? 'Discovering...' : 'Discover models'}
          </Button>
          <Button type="button" size="sm" variant="outline" disabled={!endpointId || editing !== null} onClick={() => setEditing('new')}>
            <Plus className="h-4 w-4 mr-1" />Add model
          </Button>
        </div>
      </div>
      {!endpointId ? (
        <p className="text-sm text-muted-foreground rounded-md border border-dashed p-4 text-center">
          Save the endpoint to add models
        </p>
      ) : (
        <div className="space-y-2 overflow-y-auto md:max-h-[60vh] pr-1">
          {editing === 'new' && (
            <ModelEditor endpointKind={endpoint?.kind} onSave={(form) => save(form)} onCancel={() => setEditing(null)} saving={saving} />
          )}
          {models.length === 0 && editing !== 'new' && (
            <p className="text-sm text-muted-foreground">No models yet. Projects can only select models added here.</p>
          )}
          {models.map((model) => (
            editing === model.id ? (
              <ModelEditor key={model.id} model={model} endpointKind={endpoint?.kind} onSave={(form) => save(form, model)} onCancel={() => setEditing(null)} saving={saving} />
            ) : (
              <div key={model.id} className="flex items-center gap-2 rounded-md border px-3 py-2 text-sm">
                <div className="flex-1 min-w-0">
                  <div className="flex items-center gap-2">
                    <span className={model.enabled ? 'font-mono truncate' : 'font-mono truncate text-muted-foreground line-through'}>{model.model_id}</span>
                    {model.display_name && <span className="text-muted-foreground truncate">{model.display_name}</span>}
                  </div>
                  <div className="text-xs text-muted-foreground">
                    {model.context_tokens.toLocaleString()} ctx
                    {model.max_output_tokens ? ` · ${model.max_output_tokens.toLocaleString()} out` : ''}
                    {model.supports_reasoning ? ` · reasoning${model.reasoning_effort ? ` (${model.reasoning_effort})` : ''}` : ''}
                    {model.dialect ? ` · ${model.dialect === 'openai_responses' ? 'responses' : model.dialect === 'openai_chat' ? 'chat' : model.dialect}` : ''}
                    {!model.enabled ? ' · disabled' : ''}
                  </div>
                </div>
                <Button type="button" variant="ghost" size="icon" disabled={editing !== null} onClick={() => setEditing(model.id)} title="Edit model" aria-label={`Edit model ${model.model_id}`}>
                  <Pencil className="h-4 w-4" />
                </Button>
                <Button type="button" variant="ghost" size="icon" onClick={() => remove(model)} title="Delete model" aria-label={`Delete model ${model.model_id}`}>
                  <Trash2 className="h-4 w-4" />
                </Button>
              </div>
            )
          ))}
        </div>
      )}
      {discoveryOpen && endpoint && (
        <ModelDiscoveryDialog
          endpointName={endpoint.name}
          discovered={discoveredModels}
          onImport={handleImportSelected}
          onClose={() => setDiscoveryOpen(false)}
          importing={importing}
        />
      )}
    </div>
  );
}

// ─── Endpoint dialog ──────────────────────────────────────────────────────────

interface EndpointDialogProps {
  /** Undefined = create mode; after creating, the parent passes the new endpoint. */
  endpoint?: LlmEndpointRow;
  onSaved: (endpoint: LlmEndpointRow, created: boolean) => void;
  onModelsChanged: () => void;
  onClose: () => void;
}

function EndpointDialog({ endpoint, onSaved, onModelsChanged, onClose }: EndpointDialogProps) {
  const { showToast } = useToast();
  const [form, setForm] = React.useState<EndpointFormData>(() => (endpoint ? formFromEndpoint(endpoint) : emptyForm()));
  const [saving, setSaving] = React.useState(false);
  const isEdit = !!endpoint;
  const set = <K extends keyof EndpointFormData>(key: K) => (value: EndpointFormData[K]) => setForm((f) => ({ ...f, [key]: value }));

  const isCopilot = form.kind === 'github_copilot';
  const needsBaseUrl = !DEFAULT_BASE_URLS[form.kind];
  const nameValid = NAME_RE.test(form.name.trim());
  const entraValid = form.auth !== 'entra' || (!!form.entra_tenant_id.trim() && !!form.entra_client_id.trim()
    && (!!form.entra_client_secret.trim() || !!endpoint?.has_entra_client_secret));
  const canSave = nameValid && (!needsBaseUrl || !!form.base_url.trim()) && entraValid && !saving;

  async function handleSave() {
    setSaving(true);
    try {
      const body: Partial<EndpointFormData> = { ...form, name: form.name.trim(), base_url: form.base_url.trim() };
      if (!body.api_key) delete body.api_key;
      if (!body.entra_client_secret) delete body.entra_client_secret;
      const res = await fetch(isEdit ? `/api/llm-endpoints/${endpoint!.id}` : '/api/llm-endpoints', {
        method: isEdit ? 'PUT' : 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });
      if (!res.ok) {
        showToast(await errorMessage(res, `Failed to ${isEdit ? 'update' : 'create'} endpoint.`), 'error');
        return;
      }
      const saved = await res.json() as LlmEndpointRow;
      setForm(formFromEndpoint(saved));
      showToast(isEdit ? 'Endpoint updated.' : 'Endpoint created — you can add models now.', 'success');
      onSaved(saved, !isEdit);
    } catch {
      showToast('Failed to save endpoint.', 'error');
    } finally {
      setSaving(false);
    }
  }

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-w-5xl max-h-[85vh] flex flex-col">
        <DialogHeader>
          <DialogTitle>{isEdit ? 'Edit LLM Endpoint' : 'Add LLM Endpoint'}</DialogTitle>
          <DialogDescription>
            {isEdit ? <>Editing &quot;{endpoint!.name}&quot;. Models are selected in projects as &quot;{endpoint!.name}/model&quot;.</>
              : 'Configure the endpoint, then add its models.'}
          </DialogDescription>
        </DialogHeader>
        <div className="flex-1 min-h-0 overflow-y-auto grid md:grid-cols-2 gap-6 pr-1">
          <div className="grid grid-cols-2 gap-3 content-start" data-testid="endpoint-settings">
            <div className="space-y-1.5">
              <Label htmlFor="endpoint-name">Name *</Label>
              <Input id="endpoint-name" value={form.name} onChange={(e) => set('name')(e.target.value)} placeholder="e.g. openai" />
              {form.name && !nameValid && <p className="text-xs text-destructive">Letters, digits, &quot;.&quot;, &quot;_&quot;, &quot;-&quot;.</p>}
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="endpoint-kind">Kind</Label>
              <Select value={form.kind} onValueChange={(v) => setForm((f) => applyKind(f, v as EndpointKind, !isEdit))}>
                <SelectTrigger id="endpoint-kind"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {ENDPOINT_KINDS.map((kind) => <SelectItem key={kind} value={kind}>{KIND_LABELS[kind]}</SelectItem>)}
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="endpoint-dialect">API dialect</Label>
              <Select value={form.dialect} onValueChange={(v) => set('dialect')(v as EndpointDialect)}>
                <SelectTrigger id="endpoint-dialect"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {KIND_DIALECTS[form.kind].map((d) => <SelectItem key={d} value={d}>{DIALECT_LABELS[d]}</SelectItem>)}
                </SelectContent>
              </Select>
            </div>
            {!isCopilot ? (
              <div className="space-y-1.5">
                <Label htmlFor="endpoint-auth">Authentication</Label>
                <Select value={form.auth} onValueChange={(v) => set('auth')(v as EndpointAuth)}>
                  <SelectTrigger id="endpoint-auth"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    {KIND_AUTHS[form.kind].map((a) => <SelectItem key={a} value={a}>{AUTH_LABELS[a]}</SelectItem>)}
                  </SelectContent>
                </Select>
              </div>
            ) : <div />}
            <div className={kindUsesApiVersion(form.kind) ? 'space-y-1.5' : 'space-y-1.5 col-span-2'}>
              <Label htmlFor="endpoint-base-url">Base URL{needsBaseUrl && ' *'}</Label>
              <Input
                id="endpoint-base-url"
                value={form.base_url}
                onChange={(e) => set('base_url')(e.target.value)}
                placeholder={BASE_URL_PLACEHOLDERS[form.kind]}
                readOnly={isCopilot}
                className={isCopilot ? 'bg-muted text-muted-foreground' : undefined}
              />
            </div>
            {kindUsesApiVersion(form.kind) && (
              <div className="space-y-1.5">
                <Label htmlFor="endpoint-api-version">API version</Label>
                <Input id="endpoint-api-version" value={form.api_version} onChange={(e) => set('api_version')(e.target.value)} placeholder="optional, e.g. 2024-10-21" />
              </div>
            )}
            {form.auth === 'api_key' && (
              <div className="space-y-1.5 col-span-2">
                <Label htmlFor="endpoint-api-key">{isCopilot ? 'GitHub fine-grained PAT' : 'API key'}</Label>
                <PasswordInput
                  id="endpoint-api-key"
                  value={form.api_key}
                  onChange={set('api_key')}
                  placeholder={endpoint?.has_api_key ? 'Saved — leave empty to keep' : isCopilot ? 'github_pat_…' : 'API key'}
                />
                {isCopilot && (
                  <p className="text-xs text-muted-foreground">The token needs the &quot;Copilot Requests&quot; permission.</p>
                )}
              </div>
            )}
            {form.kind === 'openai_compat' && form.auth === 'api_key' && (
              <div className="space-y-1.5 col-span-2">
                <Label htmlFor="endpoint-api-key-name">Custom auth header name</Label>
                <Input id="endpoint-api-key-name" value={form.api_key_name} onChange={(e) => set('api_key_name')(e.target.value)} placeholder="Authorization (Bearer)" />
                <p className="text-xs text-muted-foreground">Leave empty to send <code className="bg-muted px-1 rounded">Authorization: Bearer &lt;key&gt;</code>.</p>
              </div>
            )}
            {form.auth === 'entra' && (
              <>
                <div className="space-y-1.5">
                  <Label htmlFor="endpoint-entra-tenant">Tenant ID *</Label>
                  <Input id="endpoint-entra-tenant" value={form.entra_tenant_id} onChange={(e) => set('entra_tenant_id')(e.target.value)} />
                </div>
                <div className="space-y-1.5">
                  <Label htmlFor="endpoint-entra-client">Client ID *</Label>
                  <Input id="endpoint-entra-client" value={form.entra_client_id} onChange={(e) => set('entra_client_id')(e.target.value)} />
                </div>
                <div className="space-y-1.5 col-span-2">
                  <Label htmlFor="endpoint-entra-secret">Client secret *</Label>
                  <PasswordInput
                    id="endpoint-entra-secret"
                    value={form.entra_client_secret}
                    onChange={set('entra_client_secret')}
                    placeholder={endpoint?.has_entra_client_secret ? 'Saved — leave empty to keep' : 'Client secret'}
                  />
                </div>
                <div className="space-y-1.5 col-span-2">
                  <Label htmlFor="endpoint-entra-scope">Scope</Label>
                  <Input id="endpoint-entra-scope" value={form.entra_scope} onChange={(e) => set('entra_scope')(e.target.value)} placeholder={defaultScope(form.kind)} />
                </div>
              </>
            )}
            <div className="flex items-center gap-2 col-span-2 pt-1">
              <Switch id="endpoint-enabled" checked={form.enabled} onCheckedChange={set('enabled')} />
              <Label htmlFor="endpoint-enabled">Enabled</Label>
            </div>
          </div>
          <ModelsPanel endpoint={endpoint} formData={form} onChanged={onModelsChanged} />
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>{isEdit ? 'Close' : 'Cancel'}</Button>
          <Button onClick={handleSave} disabled={!canSave}>
            {saving ? (isEdit ? 'Saving...' : 'Creating...') : (isEdit ? 'Save' : 'Create')}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

// ─── Tab ──────────────────────────────────────────────────────────────────────

export function LlmEndpointsTab() {
  const { showToast } = useToast();
  const [endpoints, setEndpoints] = React.useState<LlmEndpointRow[]>([]);
  const [loading, setLoading] = React.useState(false);

  const [dialogOpen, setDialogOpen] = React.useState(false);
  const [editing, setEditing] = React.useState<LlmEndpointRow | undefined>(undefined);

  const [deleting, setDeleting] = React.useState<LlmEndpointRow | null>(null);
  const [deleteLoading, setDeleteLoading] = React.useState(false);

  const fetchEndpoints = React.useCallback(async () => {
    setLoading(true);
    try {
      const res = await fetch('/api/llm-endpoints');
      if (res.ok) setEndpoints(await res.json() as LlmEndpointRow[]);
    } catch {
      // ignore
    } finally {
      setLoading(false);
    }
  }, []);

  React.useEffect(() => { fetchEndpoints(); }, [fetchEndpoints]);

  function openDialog(endpoint?: LlmEndpointRow) {
    setEditing(endpoint);
    setDialogOpen(true);
  }

  function closeDialog() {
    setDialogOpen(false);
    setEditing(undefined);
  }

  function handleSaved(endpoint: LlmEndpointRow, created: boolean) {
    fetchEndpoints();
    // After creating, stay open in edit mode so models can be added right away.
    if (created) setEditing(endpoint);
    else closeDialog();
  }

  async function handleDelete() {
    if (!deleting) return;
    setDeleteLoading(true);
    try {
      const res = await fetch(`/api/llm-endpoints/${deleting.id}`, { method: 'DELETE' });
      if (res.ok) {
        setDeleting(null);
        showToast('Endpoint deleted.', 'success');
        fetchEndpoints();
      } else {
        showToast(await errorMessage(res, 'Failed to delete endpoint.'), 'error');
      }
    } catch {
      showToast('Failed to delete endpoint.', 'error');
    } finally {
      setDeleteLoading(false);
    }
  }

  return (
    <div className="py-4 space-y-4">
      <div className="flex items-center justify-between">
        <h3 className="text-sm font-semibold">LLM Endpoints</h3>
        <Button size="sm" onClick={() => openDialog()}>
          <Plus className="h-4 w-4 mr-1" />
          Add Endpoint
        </Button>
      </div>

      {loading && endpoints.length === 0 ? (
        <p className="text-sm text-muted-foreground">Loading...</p>
      ) : endpoints.length === 0 ? (
        <p className="text-sm text-muted-foreground">No LLM endpoints configured.</p>
      ) : (
        <div className="border rounded-md overflow-x-auto">
          <table className="w-full text-sm">
            <thead>
              <tr className="border-b bg-muted/50">
                <th className="text-left px-3 py-2 font-medium">Name</th>
                <th className="text-left px-3 py-2 font-medium">Kind</th>
                <th className="text-left px-3 py-2 font-medium">Dialect</th>
                <th className="text-left px-3 py-2 font-medium">Models</th>
                <th className="text-left px-3 py-2 font-medium">Credentials</th>
                <th className="text-right px-3 py-2 font-medium">Actions</th>
              </tr>
            </thead>
            <tbody>
              {endpoints.map((endpoint) => {
                const status = credentialStatus(endpoint);
                return (
                  <tr key={endpoint.id} className="border-b last:border-0">
                    <td className="px-3 py-2 font-medium truncate max-w-[180px]" title={endpoint.name}>
                      {endpoint.name}
                      {!endpoint.enabled && <Badge variant="outline" className="ml-2">Disabled</Badge>}
                    </td>
                    <td className="px-3 py-2 text-muted-foreground whitespace-nowrap">{KIND_LABELS[endpoint.kind] ?? endpoint.kind}</td>
                    <td className="px-3 py-2 text-muted-foreground whitespace-nowrap">{DIALECT_LABELS[endpoint.dialect] ?? endpoint.dialect}</td>
                    <td className="px-3 py-2">{endpoint.models.length}</td>
                    <td className="px-3 py-2">
                      <Badge variant={status.ok ? 'secondary' : 'destructive'}>{status.label}</Badge>
                    </td>
                    <td className="px-3 py-2 text-right whitespace-nowrap">
                      <div className="flex items-center justify-end gap-1 shrink-0">
                        <Button variant="ghost" size="icon" onClick={() => openDialog(endpoint)} title="Edit" aria-label={`Edit ${endpoint.name}`}>
                          <Pencil className="h-4 w-4" />
                        </Button>
                        <Button variant="ghost" size="icon" onClick={() => setDeleting(endpoint)} title="Delete" aria-label={`Delete ${endpoint.name}`}>
                          <Trash2 className="h-4 w-4" />
                        </Button>
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}

      {dialogOpen && (
        <EndpointDialog
          key={editing?.id ?? 'new'}
          endpoint={editing}
          onSaved={handleSaved}
          onModelsChanged={fetchEndpoints}
          onClose={closeDialog}
        />
      )}

      <Dialog open={!!deleting} onOpenChange={(open) => !open && setDeleting(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Delete Endpoint</DialogTitle>
            <DialogDescription>
              Are you sure you want to delete &quot;{deleting?.name}&quot;? Its models will be removed and projects using them
              lose their model selection. This action cannot be undone.
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setDeleting(null)}>Cancel</Button>
            <Button variant="destructive" onClick={handleDelete} disabled={deleteLoading}>
              {deleteLoading ? 'Deleting...' : 'Delete'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}

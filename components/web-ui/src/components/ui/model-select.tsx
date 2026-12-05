import * as React from 'react';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select';
import { Label } from '@/components/ui/label';
import { REASONING_EFFORTS, type ModelRef, type ReasoningEffort } from '@/lib/llm-endpoints';

interface ModelSelectProps {
  label: string;
  id: string;
  value: string;
  onChange: (value: string) => void;
  models: ModelRef[];
  required?: boolean;
  includeDefaultOption?: boolean;
  /** Model actually used (value, or the inherited default); drives the reasoning control. */
  effectiveModel?: string;
  /** Project reasoning effort override for this phase ('' = model default). */
  reasoningEffort?: ReasoningEffort;
  /** When set, a reasoning effort override select is shown for reasoning models. */
  onReasoningEffortChange?: (value: ReasoningEffort) => void;
}

const USE_DEFAULT_VALUE = '__use_default__';
const MODEL_DEFAULT_EFFORT = '__model_default__';

export function ModelSelect({
  label, id, value, onChange, models = [], required, includeDefaultOption = false,
  effectiveModel, reasoningEffort = '', onReasoningEffortChange,
}: ModelSelectProps) {
  const options = models.map((m) => m.value);
  const selectValue = includeDefaultOption && value === '' ? USE_DEFAULT_VALUE : value;
  const isValid = includeDefaultOption || value === '' || options.includes(value);
  const resolved = models.find((m) => m.value === (effectiveModel ?? value));
  const showEffort = !!onReasoningEffortChange && !!resolved?.supports_reasoning;

  return (
    <div className="space-y-1.5">
      <Label htmlFor={id}>{label}{required && <span className="text-red-400 ml-1">*</span>}</Label>
      <div className="flex gap-2">
        <div className="flex-1 min-w-0">
          <Select value={isValid ? selectValue : undefined} onValueChange={(v) => onChange(v === USE_DEFAULT_VALUE ? '' : v)}>
            <SelectTrigger id={id}>
              <SelectValue placeholder={required ? "Select a model *" : "Select a model"} />
            </SelectTrigger>
            <SelectContent>
              {includeDefaultOption && (
                <SelectItem value={USE_DEFAULT_VALUE}>Use default model</SelectItem>
              )}
              {options.length === 0 && (
                <SelectItem value="__no_models__" disabled>No models configured — add them in Settings → LLM Endpoints</SelectItem>
              )}
              {models.map((m) => (
                <SelectItem key={m.value} value={m.value}>
                  {m.value}{m.display_name ? ` (${m.display_name})` : ''}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        {showEffort && (
          <div className="w-40 shrink-0">
            <Select
              value={reasoningEffort || MODEL_DEFAULT_EFFORT}
              onValueChange={(v) => onReasoningEffortChange!(v === MODEL_DEFAULT_EFFORT ? '' : v as ReasoningEffort)}
            >
              <SelectTrigger id={`${id}_reasoning_effort`} aria-label={`${label} reasoning effort`} title="Reasoning effort">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value={MODEL_DEFAULT_EFFORT}>
                  Model default{resolved?.reasoning_effort ? ` (${resolved.reasoning_effort})` : ''}
                </SelectItem>
                {REASONING_EFFORTS.filter(Boolean).map((effort) => (
                  <SelectItem key={effort} value={effort}>{effort}</SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        )}
      </div>
    </div>
  );
}

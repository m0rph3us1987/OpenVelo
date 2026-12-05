import { ModelSelect } from '@/components/ui/model-select';
import type { ProjectFormData } from '@/lib/types';
import type { ModelRef, ReasoningEffort, ReasoningPhase } from '@/lib/llm-endpoints';

type PhaseModelKey = `${Exclude<ReasoningPhase, 'default'>}_model`;

const AGENT_PHASES: { phase: Exclude<ReasoningPhase, 'default'>; label: string }[] = [
  { phase: 'blueprint', label: 'Blueprint Model' },
  { phase: 'execution', label: 'Coding Model' },
  { phase: 'review', label: 'Review Model' },
  { phase: 'documentation', label: 'Documentation Model' },
];

const WEB_UI_PHASES: { phase: Exclude<ReasoningPhase, 'default'>; label: string }[] = [
  { phase: 'analyzer', label: 'Analyzer Model' },
  { phase: 'chat', label: 'Chat Model' },
  { phase: 'requirement', label: 'Requirement Model' },
  { phase: 'planning', label: 'Planning Model' },
];

interface ProjectModelFieldsProps {
  value: ProjectFormData;
  onChange: (patch: Partial<ProjectFormData>) => void;
  models: ModelRef[];
}

/** Default + per-phase model selects with per-phase reasoning effort overrides. */
export function ProjectModelFields({ value, onChange, models }: ProjectModelFieldsProps) {
  const overrides = value.reasoning_overrides ?? {};

  const setEffort = (phase: ReasoningPhase) => (effort: ReasoningEffort) => {
    const next = { ...overrides };
    if (effort) next[phase] = effort;
    else delete next[phase];
    onChange({ reasoning_overrides: next });
  };

  const phaseSelect = ({ phase, label }: { phase: Exclude<ReasoningPhase, 'default'>; label: string }) => {
    const key = `${phase}_model` as PhaseModelKey;
    return (
      <ModelSelect
        key={key}
        label={label}
        id={key}
        value={value[key]}
        onChange={(v) => onChange({ [key]: v })}
        models={models}
        includeDefaultOption
        effectiveModel={value[key] || value.default_model}
        reasoningEffort={overrides[phase] ?? ''}
        onReasoningEffortChange={setEffort(phase)}
      />
    );
  };

  return (
    <div className="space-y-4">
      <ModelSelect
        label="Default Model *"
        id="default_model"
        value={value.default_model}
        onChange={(v) => onChange({ default_model: v })}
        models={models}
        required
        reasoningEffort={overrides.default ?? ''}
        onReasoningEffortChange={setEffort('default')}
      />
      <p className="text-xs text-muted-foreground">
        Models are managed in Settings → LLM Endpoints. The effort select appears for reasoning models.
      </p>
      <h3 className="text-sm font-semibold">Agent Models</h3>
      {AGENT_PHASES.map(phaseSelect)}
      <h3 className="text-sm font-semibold">Web-UI Models</h3>
      {WEB_UI_PHASES.map(phaseSelect)}
    </div>
  );
}


import * as React from 'react';
import {
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog';
import { Button } from '@/components/ui/button';
import { MobileProjectForm, mobileToFormData } from './MobileProjectForm';
import { cn } from '@/lib/utils';
import { Loader2, CheckCircle2, XCircle, AlertCircle } from 'lucide-react';
import type { Project, ProjectFormData } from '@/lib/types';
import type { ModelRef } from '@/lib/llm-endpoints';
import { EDIT_VALIDATION_STEPS, runUpdateValidation } from '@/lib/project-validation';

interface MobileEditProjectDialogProps {
  project: Project;
  projectId: number;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onUpdated: () => void;
}

interface ValidationStep {
  id: string;
  label: string;
  status?: 'pending' | 'running' | 'success' | 'error' | 'skipped';
  message?: string;
  tab?: string;
  fieldId?: string;
  relevantFields?: (keyof ProjectFormData)[];
}

const VALIDATION_STEPS: ValidationStep[] = EDIT_VALIDATION_STEPS;

const SECTION_TABS = [
  { id: 'general', title: 'General' },
  { id: 'models', title: 'Models' },
  { id: 'repo', title: 'Repository' },
  { id: 'execution', title: 'Build & Exec' },
] as const;


function buildInitialData(project: Project): ProjectFormData {
  return {
    password: '',
    name: project.name,
    port: project.port,
    repo_host: project.repo_host || 'github',
    repo_url: project.repo_url,
    repo_pat: '',
    docker_image: project.docker_image,
    coder_workflow_id: project.coder_workflow_id ?? null,
    tester_workflow_id: project.tester_workflow_id ?? null,
    reasoning_overrides: { ...(project.reasoning_overrides ?? {}) },
    default_model: project.default_model ?? '',
    execution_model: project.execution_model ?? '',
    analyzer_model: project.analyzer_model ?? '',
    chat_model: project.chat_model ?? '',
    requirement_model: project.requirement_model ?? '',
    planning_model: project.planning_model ?? '',
    blueprint_model: project.blueprint_model ?? '',
    review_model: project.review_model ?? '',
    documentation_model: project.documentation_model ?? '',
    build_cmd: project.build_cmd ?? '',
    test_cmd: project.test_cmd ?? '',
    staging_branch: project.staging_branch,
    poll_interval: project.poll_interval,
    agent_max_timeout: project.agent_max_timeout,
    agent_cmd_timeout: project.agent_cmd_timeout ?? 1800,
    max_parallel_jobs: project.max_parallel_jobs,
    max_retries: project.max_retries ?? 3,
    agent_max_retries: project.agent_max_retries ?? 3,
    remove_deleted_containers: (project.remove_deleted_containers ?? 1) === 1,
    allow_docker: (project.allow_docker ?? 0) === 1,
  };
}

export function MobileEditProjectDialog({ project, projectId, open, onOpenChange, onUpdated }: MobileEditProjectDialogProps) {
  const [isSubmitting, setIsSubmitting] = React.useState(false);
  const [validationOpen, setValidationOpen] = React.useState(false);
  const [validationSteps, setValidationSteps] = React.useState<ValidationStep[]>(VALIDATION_STEPS);
  const [activeSection, setActiveSection] = React.useState<string>('general');
  const [focusFieldOverride, setFocusFieldOverride] = React.useState<string | null>(null);
  const [models, setModels] = React.useState<ModelRef[]>([]);
  const [freshProject, setFreshProject] = React.useState<Project | null>(null);
  const [form, setForm] = React.useState<ProjectFormData>(buildInitialData(project));

  React.useEffect(() => {
    if (!open) {
      setFreshProject(null);
      setActiveSection('general');
      setFocusFieldOverride(null);
      setValidationSteps(VALIDATION_STEPS);
      setForm(buildInitialData(project));
      return;
    }
    setForm(buildInitialData(project));
    fetch(`/api/projects/${projectId}`)
      .then((r) => r.json())
      .then((data: Project) => setFreshProject(data))
      .catch(() => {});
    fetch('/api/models')
      .then((r) => r.json())
      .then((data: ModelRef[]) => setModels(data))
      .catch(() => {});
  }, [open, projectId, project]);

  React.useEffect(() => {
    if (freshProject) {
      setForm(mobileToFormData(freshProject));
    }
  }, [freshProject]);

  async function handleSubmit() {
    setIsSubmitting(true);
    setValidationOpen(true);

    setValidationSteps(VALIDATION_STEPS.map(step => ({ ...step, status: 'skipped' })));
    try {
      await runUpdateValidation(freshProject ?? project, form, {
        onStepStatus: (index, status, message) => {
          setValidationSteps(prev => prev.map((step, i) => i === index ? { ...step, status, message } : step));
        },
        onValidationFailed: (step) => {
          setFocusFieldOverride(step.fieldId || null);
          if (step.tab) setActiveSection(step.tab);
        },
        onNoChanges: () => setValidationOpen(false),
        onComplete: () => {
          setValidationOpen(false);
          onOpenChange(false);
          onUpdated();
        },
        onError: (message) => {
          setValidationOpen(true);
          setValidationSteps(prev => prev.map((step, i) => i === 0 ? { ...step, status: 'error', message } : step));
        },
      });
    } finally {
      setIsSubmitting(false);
    }
  }

  return (
    <>
      <Dialog open={open} onOpenChange={onOpenChange}>
        <DialogContent
          className={cn(
            'inset-x-0 top-12 bottom-0 max-w-none translate-x-0 translate-y-0 rounded-t-2xl rounded-b-none h-auto pb-safe-bottom p-4',
            'flex flex-col'
          )}
        >
          <DialogHeader>
            <DialogTitle>Edit Project</DialogTitle>
          </DialogHeader>
          <nav
            aria-label="Project sections"
            className="border-b border-border -mx-4 px-2 shrink-0"
          >
            <ul className="flex items-center gap-1 overflow-x-auto min-h-[48px]">
              {SECTION_TABS.map((tab) => {
                const active = tab.id === activeSection;
                return (
                  <li key={tab.id}>
                    <button
                      type="button"
                      role="tab"
                      aria-selected={active}
                      onClick={() => setActiveSection(tab.id)}
                      className={cn(
                        'tap-target inline-flex items-center justify-center whitespace-nowrap px-4 text-mobile-body rounded-md active:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring',
                        active
                          ? 'bg-primary/10 text-primary font-semibold'
                          : 'text-foreground'
                      )}
                    >
                      {tab.title}
                    </button>
                  </li>
                );
              })}
            </ul>
          </nav>
          <div className="flex-1 overflow-y-auto pt-4">
            <MobileProjectForm
              value={form}
              onChange={setForm}
              activeSection={activeSection}
              focusFieldOverride={focusFieldOverride}
              models={models}
              hasInitial
              hasRepoPat={(freshProject ?? project).has_repo_pat}
            />
          </div>
          <div className="flex flex-col gap-2 pt-4 border-t border-border shrink-0">
            <Button
              type="button"
              className="tap-target w-full"
              disabled={isSubmitting}
              onClick={handleSubmit}
            >
              {isSubmitting ? 'Saving…' : 'Save Changes'}
            </Button>
            <Button
              type="button"
              variant="outline"
              className="tap-target w-full"
              disabled={isSubmitting}
              onClick={() => onOpenChange(false)}
            >
              Cancel
            </Button>
          </div>
        </DialogContent>
      </Dialog>

      <Dialog open={validationOpen} onOpenChange={(v) => !isSubmitting && setValidationOpen(v)}>
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle className="flex items-center gap-2">
              {isSubmitting ? (
                <Loader2 className="h-5 w-5 animate-spin text-primary" />
              ) : (
                <AlertCircle className="h-5 w-5 text-destructive" />
              )}
              Project Validation
            </DialogTitle>
          </DialogHeader>
          <div className="space-y-4 py-4">
            {validationSteps.map((step) => (
              <div key={step.id} className="flex items-start gap-3">
                <div className="mt-0.5">
                  {step.status === 'running' && <Loader2 className="h-4 w-4 animate-spin text-primary" />}
                  {step.status === 'success' && <CheckCircle2 className="h-4 w-4 text-green-500" />}
                  {step.status === 'error' && <XCircle className="h-4 w-4 text-destructive" />}
                  {step.status === 'skipped' && <div className="h-4 w-4 rounded-full border-2 border-muted opacity-50" />}
                  {step.status === 'pending' && <div className="h-4 w-4 rounded-full border-2 border-muted" />}
                </div>
                <div className="flex-1 space-y-1">
                  <p className={cn(
                    "text-sm font-medium leading-none",
                    step.status === "error" ? "text-destructive" : step.status === "skipped" ? "text-muted-foreground" : "text-foreground"
                  )}>
                    {step.label}
                    {step.status === 'skipped' && <span className="ml-2 text-xs">(unchanged)</span>}
                  </p>
                  {step.message && (
                    <p className="text-xs text-muted-foreground">
                      {step.message}
                    </p>
                  )}
                </div>
              </div>
            ))}
          </div>
        </DialogContent>
      </Dialog>
    </>
  );
}

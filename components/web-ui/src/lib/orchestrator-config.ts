import { getProject, getProjectModels, resolveProjectLlm } from './db';
import { isOrchestratorConnected, sendToOrchestrator } from './orch-registry';

/**
 * Build the `configure` payload sent to a project's orchestrator, both on
 * its `hello` and whenever the configuration changes. Contains LLM endpoint
 * keys in `llm_phases`; never log or return it to a browser.
 */
export function buildOrchestratorConfig(projectId: number): Record<string, unknown> | null {
  const project = getProject(projectId);
  if (!project) return null;
  const models = getProjectModels(projectId);
  return {
    ...project,
    execution_model: models.execution_model,
    blueprint_model: models.blueprint_model,
    review_model: models.review_model,
    documentation_model: models.documentation_model,
    llm_phases: resolveProjectLlm(projectId),
  };
}

/**
 * Push the current `configure` payload to the running orchestrator for
 * `projectId` if one is connected. Returns true when the message was sent,
 * false when there was no live orchestrator to update.
 */
export function pushConfigToOrchestrator(projectId: number): boolean {
  if (!isOrchestratorConnected(projectId)) return false;
  const config = buildOrchestratorConfig(projectId);
  if (!config) return false;
  const sent = sendToOrchestrator(projectId, { type: 'configure', config });
  if (sent) {
    console.log(`[projects] Pushed updated configure to running orchestrator for project ${projectId}`);
  }
  return sent;
}

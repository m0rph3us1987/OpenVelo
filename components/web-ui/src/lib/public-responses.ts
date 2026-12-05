import type { InternalProject, Project, PublicUser, User } from './types';
import type { LlmEndpoint, LlmModel } from './db';
import { normalizeReasoningOverrides } from './llm-endpoints';
import { createCredentialRedactor, credentialsFromUrl, redactDiagnosticValue } from './credential-redaction';

export function sanitizeProject(project: InternalProject): Project {
  const { repo_pat, password_hash, ...publicFields } = project;
  let repoUrl = project.repo_url;
  try {
    const url = new URL(repoUrl);
    if (url.username || url.password) {
      url.username = '';
      url.password = '';
      repoUrl = url.toString();
    }
  } catch { /* Preserve ordinary non-URL Git remotes. */ }
  const redact = createCredentialRedactor([repo_pat, password_hash, ...credentialsFromUrl(project.repo_url)]);
  return {
    ...redactDiagnosticValue(publicFields, redact),
    repo_url: redact(repoUrl),
    reasoning_overrides: normalizeReasoningOverrides(project.reasoning_overrides),
    has_repo_pat: !!repo_pat,
    has_password: !!password_hash,
  };
}

export function sanitizeUser(user: User): PublicUser {
  const { password_hash, ...publicFields } = user;
  return redactDiagnosticValue(publicFields, createCredentialRedactor([password_hash]));
}

export type PublicLlmEndpoint = Omit<LlmEndpoint, 'api_key' | 'entra_client_secret'> & {
  has_api_key: boolean;
  has_entra_client_secret: boolean;
  models: LlmModel[];
};

/** Browser view of an endpoint: write-only secrets become `has_*` flags. */
export function sanitizeLlmEndpoint(endpoint: LlmEndpoint, models: LlmModel[] = []): PublicLlmEndpoint {
  const { api_key, entra_client_secret, ...publicFields } = endpoint;
  const redact = createCredentialRedactor([api_key, entra_client_secret]);
  return {
    ...redactDiagnosticValue(publicFields, redact),
    has_api_key: !!api_key,
    has_entra_client_secret: !!entra_client_secret,
    models: redactDiagnosticValue(models, redact),
  };
}

import { getAllProjects, listLlmEndpointSecrets } from './db';
import { createCredentialRedactor, credentialsFromUrl, redactDiagnosticValue } from './credential-redaction';

// Launch owners register service tokens until their output has drained.
const scopedSecrets = new Map<string, readonly (string | null | undefined)[]>();
export function setDiagnosticSecrets(scope: string, secrets: readonly (string | null | undefined)[]): void {
  if (secrets.length) scopedSecrets.set(scope, secrets);
  else scopedSecrets.delete(scope);
}

export function diagnosticRedactor(extra: readonly (string | null | undefined)[] = []) {
  let repositorySecrets: string[] = [];
  try {
    repositorySecrets = getAllProjects().flatMap((p) => [p.repo_pat || '', p.password_hash || '', ...credentialsFromUrl(p.repo_url)]);
  } catch { /* DB may not be initialized during startup/shutdown. */ }
  let endpointSecrets: string[] = [];
  try {
    endpointSecrets = listLlmEndpointSecrets();
  } catch { /* llm_endpoints table may not exist yet. */ }
  return createCredentialRedactor([
    ...repositorySecrets, ...endpointSecrets, ...[...scopedSecrets.values()].flat(),
    process.env.OPENVELO_WORKER_TOKEN, ...extra,
  ]);
}

export function redactDiagnostic(text: string): string {
  return diagnosticRedactor()(text);
}

export function redactDiagnostics<T>(value: T): T {
  return redactDiagnosticValue(value, diagnosticRedactor());
}

const REDACTED = '[REDACTED]';

export function credentialsFromUrl(value: string): string[] {
  try {
    const url = new URL(value);
    return [url.username, url.password].filter(Boolean).flatMap((part) => {
      try { return [part, decodeURIComponent(part)]; } catch { return [part]; }
    });
  } catch { return []; }
}

export function createCredentialRedactor(secrets: readonly (string | null | undefined)[] = []) {
  const variants = new Set<string>();
  for (const secret of secrets) {
    if (!secret) continue;
    variants.add(secret);
    const encoded = encodeURIComponent(secret);
    variants.add(encoded);
    variants.add(encoded.replace(/%[\dA-F]{2}/g, (v) => v.toLowerCase()));
    variants.add(new URLSearchParams({ token: secret }).toString().slice(6));
    variants.add(JSON.stringify(secret).slice(1, -1));
    variants.add(encodeURIComponent(encoded));
    const url = new URL('https://redaction.invalid');
    url.password = secret;
    variants.add(url.password);
  }
  const ordered = [...variants].sort((a, b) => b.length - a.length);
  return (text: string): string => {
    // Usernames can themselves be bearer tokens; remove all URL userinfo.
    let safe = text.replace(/([a-z][a-z\d+.-]*:\/\/)[^\s/<>"']*@/gi, `$1${REDACTED}@`);
    for (const secret of ordered) safe = safe.split(secret).join(REDACTED);
    return safe;
  };
}

export function redactCredentials(text: string, secrets: readonly (string | null | undefined)[] = []): string {
  return createCredentialRedactor(secrets)(text);
}

export function redactDiagnosticValue<T>(value: T, redact: (text: string) => string): T {
  if (typeof value === 'string') return redact(value) as T;
  if (Array.isArray(value)) return value.map((entry) => redactDiagnosticValue(entry, redact)) as T;
  if (value && typeof value === 'object') {
    return Object.fromEntries(Object.entries(value).map(([key, entry]) => [key, redactDiagnosticValue(entry, redact)])) as T;
  }
  return value;
}

/** Buffer incomplete lines to cover split credentials. Discard oversized lines
 * in full rather than emitting a potentially secret-bearing partial line.
 */
export function createRedactedStream(
  redact: (text: string) => string,
  emit: (text: string) => void,
  maxLineLength = 64 * 1024,
) {
  let carry = '';
  let dropping = false;
  const write = (chunk: string) => {
    let offset = 0;
    while (offset < chunk.length) {
      const end = chunk.indexOf('\n', offset);
      const part = chunk.slice(offset, end === -1 ? chunk.length : end + 1);
      if (!dropping && carry.length + part.length <= maxLineLength) carry += part;
      else { carry = ''; dropping = true; }
      if (end === -1) break;
      emit(dropping ? '[REDACTED oversized diagnostic line]\n' : redact(carry));
      carry = '';
      dropping = false;
      offset = end + 1;
    }
  };
  const flush = () => {
    if (dropping) emit('[REDACTED oversized diagnostic line]');
    else if (carry) emit(redact(carry));
    carry = '';
    dropping = false;
  };
  return { write, flush };
}

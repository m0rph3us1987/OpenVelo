import { it } from 'node:test';
import assert from 'node:assert/strict';
import { createCredentialRedactor, createRedactedStream, credentialsFromUrl } from '@/lib/credential-redaction';

it('redacts URL userinfo and raw/encoded known credentials without hiding host/path', () => {
  const token = 'synthetic+token /?@';
  const redact = createCredentialRedactor([token]);
  const encoded = encodeURIComponent(token);
  const input = `fetch https://old-user:old-pass@example.test/repo.git ${token} ${encoded} ${encodeURIComponent(encoded)}`;
  const output = redact(input);
  assert.equal(output, 'fetch https://[REDACTED]@example.test/repo.git [REDACTED] [REDACTED] [REDACTED]');
  assert.deepEqual(credentialsFromUrl(`https://user:${encoded}@example.test`), ['user', 'user', encoded, token]);
  const url = new URL('https://example.test');
  url.password = token;
  assert.equal(redact(url.password), '[REDACTED]');
});

it('redacts every possible split in credentials and URL userinfo, including final flush', () => {
  const token = 'synthetic-secret/+@';
  const input = `git https://old:unknown-password@example.test/repo ${token} ${encodeURIComponent(token)}`;
  const redact = createCredentialRedactor([token]);
  for (let split = 0; split <= input.length; split++) {
    let output = '';
    const stream = createRedactedStream(redact, (line) => { output += line; });
    stream.write(input.slice(0, split));
    stream.write(input.slice(split));
    assert.equal(output, '', 'incomplete lines must not escape');
    stream.flush();
    stream.flush();
    assert.equal(output, redact(input));
  }
});

it('discards bounded oversized lines and resumes on the next line', () => {
  let output = '';
  const stream = createRedactedStream(createCredentialRedactor(['secret']), (line) => { output += line; }, 16);
  stream.write('x'.repeat(15));
  stream.write('secret');
  stream.write('\nnext secret\n');
  stream.write('x'.repeat(20));
  stream.flush();
  assert.equal(output, '[REDACTED oversized diagnostic line]\nnext [REDACTED]\n[REDACTED oversized diagnostic line]');
});

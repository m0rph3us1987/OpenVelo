import { parseDocument, isMap } from 'yaml';
import schemaJson from './workflow-schema.json';

/*
 * Workflow validation, mirroring agent2's internal/workflow (workflow.go
 * Parse/validate). The names a workflow may use (kinds, builtins,
 * conditions, …) come from workflow-schema.json, a vendored copy of
 * components/agent2/internal/workflow/schema.json (a test keeps both equal).
 */

export interface WorkflowSchema {
  version: number;
  name_pattern: string;
  id_pattern: string;
  end: string;
  extension_prefix: string;
  kinds: { name: string; description: string; outcome: string; required_builtins: string[] }[];
  step_types: string[];
  phases: string[];
  default_phase: string;
  tools: string[];
  default_tools: string;
  progress: string[];
  local: string[];
  actions: string[];
  builtins: { name: string; kinds: string[]; roles: string[]; description: string }[];
  conditions: { name: string; artifact: boolean; arg: boolean; description: string }[];
  negation: string;
  outcomes: { name: string; kinds: string[]; description: string }[];
  placeholders: string[];
  builtin_placeholders: Record<string, string[]>;
  route_placeholders: string[];
  require_placeholders: string[];
  fields: Record<string, string[]>;
}

export const WORKFLOW_SCHEMA = schemaJson as WorkflowSchema;

export type WorkflowKind = 'coder' | 'tester';
export const WORKFLOW_KINDS: readonly WorkflowKind[] = ['coder', 'tester'];
export const WORKFLOW_NAME_RE = new RegExp(WORKFLOW_SCHEMA.name_pattern);
export const WORKFLOW_ID_RE = new RegExp(WORKFLOW_SCHEMA.id_pattern);
export const WORKFLOW_END = WORKFLOW_SCHEMA.end;

export interface ParsedWorkflow {
  name: string;
  kind: WorkflowKind;
  description: string | null;
  doc: Record<string, unknown>;
}

export interface WorkflowValidationResult {
  ok: boolean;
  errors: string[];
  workflow?: ParsedWorkflow;
}

export interface WorkflowValidateOptions {
  /** Returns true when another workflow already uses this name. */
  isNameTaken?: (name: string) => boolean;
  /** Schema to validate against (default: the vendored agent2 schema). */
  schema?: WorkflowSchema;
}

export function isWorkflowKind(value: unknown): value is WorkflowKind {
  return typeof value === 'string' && (WORKFLOW_KINDS as readonly string[]).includes(value);
}

/** Parses YAML text into a top-level mapping. */
export function parseWorkflowYaml(text: unknown): { doc?: Record<string, unknown>; errors: string[] } {
  if (typeof text !== 'string' || text.trim() === '') {
    return { errors: ['yaml is required'] };
  }
  let parsed;
  try {
    parsed = parseDocument(text, { prettyErrors: true });
  } catch (err) {
    return { errors: [`YAML parse error: ${(err as Error).message}`] };
  }
  if (parsed.errors.length > 0) {
    return { errors: parsed.errors.map((e) => `YAML parse error: ${e.message}`) };
  }
  const doc = parsed.toJS() as unknown;
  if (doc === null || doc === undefined) {
    return { errors: ['the workflow is empty'] };
  }
  if (typeof doc !== 'object' || Array.isArray(doc)) {
    return { errors: ['workflow YAML must be a mapping at the top level'] };
  }
  return { doc: doc as Record<string, unknown>, errors: [] };
}

/** A parsed route/require condition: "[!]name[:artifact[:arg]]". */
export interface WorkflowCondition {
  neg: boolean;
  name: string;
  artifact: string;
  arg: string;
}

export function parseCondition(s: string): WorkflowCondition {
  let rest = s.trim();
  let neg = false;
  if (rest.startsWith(WORKFLOW_SCHEMA.negation)) {
    neg = true;
    rest = rest.slice(WORKFLOW_SCHEMA.negation.length).trim();
  }
  const first = rest.indexOf(':');
  if (first < 0) return { neg, name: rest, artifact: '', arg: '' };
  const name = rest.slice(0, first);
  const tail = rest.slice(first + 1);
  const second = tail.indexOf(':');
  if (second < 0) return { neg, name, artifact: tail, arg: '' };
  return { neg, name, artifact: tail.slice(0, second), arg: tail.slice(second + 1) };
}

export function formatCondition(c: WorkflowCondition): string {
  let s = (c.neg ? WORKFLOW_SCHEMA.negation : '') + c.name;
  if (c.artifact !== '' || c.arg !== '') s += `:${c.artifact}`;
  if (c.arg !== '') s += `:${c.arg}`;
  return s;
}

export function conditionSyntax(spec: { name: string; artifact: boolean; arg: boolean }): string {
  return spec.name + (spec.artifact ? ':<artifact>' : '') + (spec.arg ? ':<text>' : '');
}

// ---------------------------------------------------------------------------
// Decoding (yaml.v3 with KnownFields: unknown keys other than x-* and type
// mismatches are errors, reported before any semantic check).

interface WriteRule { file: string; under: string; stages: string[] }
interface Role {
  phase: string; prompt_text: string; note: string; intro: string; tools: string;
  write: WriteRule[]; mcp_deny: string[]; serial_tools: boolean; max_steps: number;
}
interface Artifact { path: string; label: string }
interface Rule { if: string; error: string }
interface Route { if: string; failure: string; log: string; next: string }
interface CoordinatorStep { roles: string[]; goal: string; artifacts: string[]; pass_failure: boolean; require: Rule[] }
interface AgentStep { role: string; task: string; require: Rule[]; retries: number }
interface Step {
  id: string; builtin: string; coordinator: CoordinatorStep | null; agent: AgentStep | null; run: string;
  attempt: boolean; progress: string; local: string; before: string[]; routes: Route[]; next: string;
}
interface Workflow {
  name: string; kind: string; description: string; outcome: string;
  roles: Map<string, Role>; artifacts: Map<string, Artifact>; exhausted: string; steps: Step[];
}

class Decoder {
  errors: string[] = [];
  constructor(private schema: WorkflowSchema) {}

  private typeName(v: unknown): string {
    if (Array.isArray(v)) return 'a list';
    if (v !== null && typeof v === 'object') return 'a mapping';
    return `${typeof v} ${JSON.stringify(v)}`;
  }

  private fail(at: string, v: unknown, want: string): void {
    this.errors.push(`${at}: cannot decode ${this.typeName(v)} into ${want}`);
  }

  str(at: string, v: unknown): string {
    if (v === undefined || v === null) return '';
    if (typeof v === 'string') return v;
    if (typeof v === 'number' || typeof v === 'boolean' || typeof v === 'bigint') return String(v);
    this.fail(at, v, 'a string');
    return '';
  }

  bool(at: string, v: unknown): boolean {
    if (v === undefined || v === null) return false;
    if (typeof v === 'boolean') return v;
    this.fail(at, v, 'a boolean');
    return false;
  }

  int(at: string, v: unknown): number {
    if (v === undefined || v === null) return 0;
    if (typeof v === 'number' && Number.isInteger(v)) return v;
    this.fail(at, v, 'an integer');
    return 0;
  }

  list<T>(at: string, v: unknown, item: (at: string, v: unknown) => T): T[] {
    if (v === undefined || v === null) return [];
    if (!Array.isArray(v)) {
      this.fail(at, v, 'a list');
      return [];
    }
    return v.map((x, i) => item(`${at}[${i}]`, x));
  }

  strList(at: string, v: unknown): string[] {
    return this.list(at, v, (a, x) => this.str(a, x));
  }

  /** Returns the mapping's known fields (null = not a mapping). */
  obj(at: string, v: unknown, type: string): Record<string, unknown> | null {
    if (v === undefined || v === null) return {};
    if (typeof v !== 'object' || Array.isArray(v)) {
      this.fail(at, v, `a ${type} mapping`);
      return null;
    }
    const fields = this.schema.fields[type] ?? [];
    for (const key of Object.keys(v)) {
      if (key.startsWith(this.schema.extension_prefix)) continue;
      if (!fields.includes(key)) {
        this.errors.push(`${at}: field ${key} not found in ${type} (one of ${fields.join(', ')})`);
      }
    }
    return v as Record<string, unknown>;
  }

  map<T>(at: string, v: unknown, item: (at: string, v: unknown) => T): Map<string, T> {
    const out = new Map<string, T>();
    if (v === undefined || v === null) return out;
    if (typeof v !== 'object' || Array.isArray(v)) {
      this.fail(at, v, 'a mapping');
      return out;
    }
    for (const [k, x] of Object.entries(v as Record<string, unknown>)) {
      out.set(k, item(`${at}.${k}`, x));
    }
    return out;
  }

  rule = (at: string, v: unknown): Rule => {
    const o = this.obj(at, v, 'rule') ?? {};
    return { if: this.str(`${at}.if`, o.if), error: this.str(`${at}.error`, o.error) };
  };

  route = (at: string, v: unknown): Route => {
    const o = this.obj(at, v, 'route') ?? {};
    return {
      if: this.str(`${at}.if`, o.if), failure: this.str(`${at}.failure`, o.failure),
      log: this.str(`${at}.log`, o.log), next: this.str(`${at}.next`, o.next),
    };
  };

  writeRule = (at: string, v: unknown): WriteRule => {
    const o = this.obj(at, v, 'write_rule') ?? {};
    return { file: this.str(`${at}.file`, o.file), under: this.str(`${at}.under`, o.under), stages: this.strList(`${at}.stages`, o.stages) };
  };

  role = (at: string, v: unknown): Role => {
    const o = this.obj(at, v, 'role') ?? {};
    return {
      phase: this.str(`${at}.phase`, o.phase),
      prompt_text: this.str(`${at}.prompt_text`, o.prompt_text),
      note: this.str(`${at}.note`, o.note),
      intro: this.str(`${at}.intro`, o.intro),
      tools: this.str(`${at}.tools`, o.tools),
      write: this.list(`${at}.write`, o.write, this.writeRule),
      mcp_deny: this.strList(`${at}.mcp_deny`, o.mcp_deny),
      serial_tools: this.bool(`${at}.serial_tools`, o.serial_tools),
      max_steps: this.int(`${at}.max_steps`, o.max_steps),
    };
  };

  artifact = (at: string, v: unknown): Artifact => {
    const o = this.obj(at, v, 'artifact') ?? {};
    return { path: this.str(`${at}.path`, o.path), label: this.str(`${at}.label`, o.label) };
  };

  step = (at: string, v: unknown): Step => {
    const o = this.obj(at, v, 'step') ?? {};
    let coordinator: CoordinatorStep | null = null;
    if (o.coordinator !== undefined && o.coordinator !== null) {
      const c = this.obj(`${at}.coordinator`, o.coordinator, 'coordinator') ?? {};
      coordinator = {
        roles: this.strList(`${at}.coordinator.roles`, c.roles),
        goal: this.str(`${at}.coordinator.goal`, c.goal),
        artifacts: this.strList(`${at}.coordinator.artifacts`, c.artifacts),
        pass_failure: this.bool(`${at}.coordinator.pass_failure`, c.pass_failure),
        require: this.list(`${at}.coordinator.require`, c.require, this.rule),
      };
    }
    let agent: AgentStep | null = null;
    if (o.agent !== undefined && o.agent !== null) {
      const a = this.obj(`${at}.agent`, o.agent, 'agent') ?? {};
      agent = {
        role: this.str(`${at}.agent.role`, a.role),
        task: this.str(`${at}.agent.task`, a.task),
        require: this.list(`${at}.agent.require`, a.require, this.rule),
        retries: this.int(`${at}.agent.retries`, a.retries),
      };
    }
    return {
      id: this.str(`${at}.id`, o.id),
      builtin: this.str(`${at}.builtin`, o.builtin),
      coordinator,
      agent,
      run: this.str(`${at}.run`, o.run),
      attempt: this.bool(`${at}.attempt`, o.attempt),
      progress: this.str(`${at}.progress`, o.progress),
      local: this.str(`${at}.local`, o.local),
      before: this.strList(`${at}.before`, o.before),
      routes: this.list(`${at}.routes`, o.routes, this.route),
      next: this.str(`${at}.next`, o.next),
    };
  };

  workflow(doc: Record<string, unknown>): Workflow {
    const o = this.obj('workflow', doc, 'workflow') ?? {};
    return {
      name: this.str('name', o.name),
      kind: this.str('kind', o.kind),
      description: this.str('description', o.description),
      outcome: this.str('outcome', o.outcome),
      roles: this.map('roles', o.roles, this.role),
      artifacts: this.map('artifacts', o.artifacts, this.artifact),
      exhausted: this.str('exhausted', o.exhausted),
      steps: this.list('steps', o.steps, this.step),
    };
  }
}

// ---------------------------------------------------------------------------
// Semantic validation (workflow.go validate).

const q = (s: string) => JSON.stringify(s);

class Validator {
  p: string[] = [];
  constructor(private s: WorkflowSchema, private wf: Workflow) {}

  private add(msg: string) { this.p.push(msg); }

  private kindSpec(name: string) { return this.s.kinds.find((k) => k.name === name); }

  private effectiveOutcome(): string {
    if (this.wf.outcome !== '') return this.wf.outcome;
    return this.kindSpec(this.wf.kind)?.outcome ?? '';
  }

  run(): string[] {
    const { s, wf } = this;
    const nameRe = new RegExp(s.name_pattern);
    const idRe = new RegExp(s.id_pattern);
    const kindNames = s.kinds.map((k) => k.name);

    if (wf.name === '') this.add('name: required');
    else if (!nameRe.test(wf.name)) this.add(`name: ${q(wf.name)} is not a valid name (${s.name_pattern})`);

    const kind = this.kindSpec(wf.kind);
    if (wf.kind === '') this.add(`kind: required (one of ${kindNames.join(', ')})`);
    else if (!kind) this.add(`kind: unknown kind ${q(wf.kind)} (one of ${kindNames.join(', ')})`);

    if (wf.outcome !== '') {
      const o = s.outcomes.find((x) => x.name === wf.outcome);
      if (!o) this.add(`outcome: unknown outcome ${q(wf.outcome)} (one of ${s.outcomes.map((x) => x.name).join(', ')})`);
      else if (kind && !o.kinds.includes(wf.kind)) {
        this.add(`outcome: ${q(wf.outcome)} is not available in a ${wf.kind} workflow (kinds: ${o.kinds.join(', ')})`);
      }
    }
    if (kind && kind.outcome !== '' && this.effectiveOutcome() !== kind.outcome) {
      this.add(`outcome: a ${wf.kind} workflow reports the ${kind.outcome} outcome`);
    }

    for (const name of [...wf.artifacts.keys()].sort()) {
      const a = wf.artifacts.get(name)!;
      if (!idRe.test(name)) this.add(`artifacts.${name}: invalid artifact name (${s.id_pattern})`);
      if (a.path.trim() === '') this.add(`artifacts.${name}: path is required`);
    }
    for (const name of [...wf.roles.keys()].sort()) this.validateRole(name, wf.roles.get(name)!, idRe);

    if (wf.steps.length === 0) this.add('steps: the workflow has no steps');
    const ids = new Set<string>([s.end]);
    wf.steps.forEach((st, i) => {
      const at = stepAt(i, st);
      if (st.id === '') this.add(`${at}: id is required`);
      else if (st.id === s.end) this.add(`${at}: the id ${q(s.end)} is reserved (it ends the workflow)`);
      else if (ids.has(st.id)) this.add(`${at}: duplicate step id ${q(st.id)}`);
      else if (!idRe.test(st.id)) this.add(`${at}: invalid step id (${s.id_pattern})`);
      ids.add(st.id);
    });
    wf.steps.forEach((st, i) => this.validateStep(stepAt(i, st), st, ids));
    if (kind) {
      for (const b of kind.required_builtins) {
        if (!wf.steps.some((st) => st.builtin === b)) this.add(`steps: a ${wf.kind} workflow needs a builtin ${b} step`);
      }
    }
    return this.p;
  }

  private validateStep(at: string, st: Step, ids: Set<string>) {
    const { s, wf } = this;
    const n = [st.builtin !== '', st.coordinator !== null, st.agent !== null, st.run.trim() !== ''].filter(Boolean).length;
    if (n !== 1) this.add(`${at}: needs exactly one step type (${s.step_types.join(', ')})`);
    if (!s.progress.includes(st.progress)) this.add(`${at}: unknown progress ${q(st.progress)} (one of ${s.progress.map(q).join(', ')})`);
    if (!s.local.includes(st.local)) this.add(`${at}: unknown local ${q(st.local)} (one of ${s.local.map(q).join(', ')})`);
    if (st.attempt && wf.exhausted.trim() === '') this.add(`${at}: an attempt step needs the workflow's exhausted message`);
    for (const a of st.before) {
      const idx = a.indexOf(':');
      const verb = idx < 0 ? a : a.slice(0, idx);
      const name = idx < 0 ? '' : a.slice(idx + 1);
      if (!s.actions.includes(verb)) this.add(`${at}: before: unknown action ${q(a)} (remove:<artifact>)`);
      else if (!wf.artifacts.has(name)) this.add(`${at}: before: ${q(a)}: unknown artifact ${q(name)}`);
    }
    if (st.next !== '' && !ids.has(st.next)) this.add(`${at}: next: unknown step ${q(st.next)}`);
    st.routes.forEach((r, i) => {
      const rat = `${at}: routes[${i}]`;
      if (r.if.trim() === '') this.add(`${rat}: if is required`);
      else this.validateCond(rat, r.if);
      if (r.next === '') this.add(`${rat}: next is required (a step id or ${q(s.end)})`);
      else if (!ids.has(r.next)) this.add(`${rat}: next: unknown step ${q(r.next)}`);
    });

    if (st.builtin !== '') {
      const b = s.builtins.find((x) => x.name === st.builtin);
      if (!b) {
        this.add(`${at}: unknown builtin ${q(st.builtin)} (one of ${s.builtins.map((x) => x.name).join(', ')})`);
      } else {
        if (wf.kind !== '' && !b.kinds.includes(wf.kind)) {
          this.add(`${at}: builtin ${st.builtin} is not available in a ${wf.kind} workflow (kinds: ${b.kinds.join(', ')})`);
        }
        for (const r of b.roles) this.needRole(`${at}: builtin ${st.builtin}`, r, true);
      }
    }
    const c = st.coordinator;
    if (c) {
      if (c.roles.length === 0) this.add(`${at}: coordinator.roles: a coordinator stage needs at least one subagent role`);
      this.needRole(`${at}: coordinator`, 'coordinator', false);
      for (const r of c.roles) {
        if (r === 'coordinator') {
          this.add(`${at}: coordinator.roles: the coordinator is not a subagent role`);
          continue;
        }
        this.needRole(`${at}: coordinator.roles`, r, false);
      }
      for (const a of c.artifacts) {
        if (!wf.artifacts.has(a)) this.add(`${at}: coordinator.artifacts: unknown artifact ${q(a)}`);
      }
      this.validateRules(`${at}: coordinator.require`, c.require);
    }
    const ag = st.agent;
    if (ag) {
      if (ag.role === '') this.add(`${at}: agent.role is required`);
      else this.needRole(`${at}: agent.role`, ag.role, true);
      if (ag.retries < 0) this.add(`${at}: agent.retries must not be negative`);
      this.validateRules(`${at}: agent.require`, ag.require);
    }
  }

  private validateRules(at: string, rules: Rule[]) {
    rules.forEach((r, i) => {
      const rat = `${at}[${i}]`;
      if (r.if.trim() === '') this.add(`${rat}: if is required`);
      else this.validateCond(rat, r.if);
      if (r.error.trim() === '') this.add(`${rat}: error is required`);
    });
  }

  private validateCond(at: string, text: string) {
    const c = parseCondition(text);
    const spec = this.s.conditions.find((x) => x.name === c.name);
    if (!spec) {
      this.add(`${at}: unknown condition ${q(c.name)} (one of ${this.s.conditions.map((x) => x.name).join(', ')})`);
      return;
    }
    const syn = conditionSyntax(spec);
    if (spec.artifact && c.artifact === '') this.add(`${at}: condition ${c.name} needs an artifact (${syn})`);
    else if (!spec.artifact && c.artifact !== '') this.add(`${at}: condition ${c.name} takes no argument (${syn})`);
    else if (spec.arg && c.arg === '') this.add(`${at}: condition ${c.name} needs a second argument (${syn})`);
    else if (!spec.arg && c.arg !== '') this.add(`${at}: condition ${c.name} takes no second argument (${syn})`);
    if (spec.artifact && c.artifact !== '' && !this.wf.artifacts.has(c.artifact)) {
      this.add(`${at}: condition ${c.name}: unknown artifact ${q(c.artifact)}`);
    }
  }

  private validateRole(name: string, r: Role, idRe: RegExp) {
    const { s, wf } = this;
    const at = `roles.${name}`;
    if (!idRe.test(name)) this.add(`${at}: invalid role name (${s.id_pattern})`);
    const phase = r.phase === '' ? s.default_phase : r.phase;
    if (!s.phases.includes(phase)) this.add(`${at}: unknown phase ${q(r.phase)} (one of ${s.phases.join(', ')})`);
    if (r.tools !== '' && !s.tools.includes(r.tools)) this.add(`${at}: unknown tools ${q(r.tools)} (one of ${s.tools.join(', ')})`);
    if (r.max_steps < 0) this.add(`${at}: max_steps must not be negative`);
    r.write.forEach((w, i) => {
      const wat = `${at}.write[${i}]`;
      if ((w.file === '') === (w.under === '')) this.add(`${wat}: needs exactly one of file and under`);
      for (const st of w.stages) {
        const step = wf.steps.find((x) => x.id === st);
        if (!step || !step.coordinator) this.add(`${wat}: stages: ${q(st)} is not a coordinator step`);
      }
    });
    for (const d of r.mcp_deny) {
      try {
        new RegExp(d);
      } catch (err) {
        this.add(`${at}: mcp_deny ${q(d)}: ${(err as Error).message}`);
      }
    }
  }

  private needRole(at: string, role: string, prompt: boolean) {
    const r = this.wf.roles.get(role);
    if (!r) this.add(`${at}: undeclared role ${q(role)}`);
    else if (prompt && r.prompt_text.trim() === '') this.add(`${at}: role ${q(role)} needs a prompt_text`);
  }
}

function stepAt(i: number, st: Step): string {
  return st.id === '' ? `steps[${i}]` : `steps[${i}] (${st.id})`;
}

/**
 * Validates a parsed workflow document against the agent2 workflow schema
 * (the same checks as agent2's `-validate`): decode errors (unknown fields,
 * wrong types) first, then names, kinds, step types, builtins, roles,
 * artifacts, conditions and step references.
 */
export function validateWorkflowStructure(doc: Record<string, unknown>, schema: WorkflowSchema = WORKFLOW_SCHEMA): string[] {
  const dec = new Decoder(schema);
  const wf = dec.workflow(doc);
  if (dec.errors.length > 0) return dec.errors;
  return new Validator(schema, wf).run();
}

export function validateWorkflowYaml(text: unknown, opts: WorkflowValidateOptions = {}): WorkflowValidationResult {
  const { doc, errors: parseErrors } = parseWorkflowYaml(text);
  if (!doc) return { ok: false, errors: parseErrors };

  const errors = validateWorkflowStructure(doc, opts.schema);
  const { name, kind, description } = doc;
  if (typeof name === 'string' && WORKFLOW_NAME_RE.test(name) && opts.isNameTaken?.(name)) {
    errors.push(`a workflow named "${name}" already exists`);
  }
  if (errors.length > 0) return { ok: false, errors };
  return {
    ok: true,
    errors: [],
    workflow: {
      name: name as string,
      kind: kind as WorkflowKind,
      description: typeof description === 'string' && description !== '' ? description : null,
      doc,
    },
  };
}

/** Rewrites the top-level `name:` of a workflow YAML, preserving comments and layout. */
export function rewriteWorkflowName(text: string, newName: string): string {
  const doc = parseDocument(text);
  if (!isMap(doc.contents)) throw new Error('workflow YAML must be a mapping at the top level');
  doc.set('name', newName);
  return doc.toString();
}

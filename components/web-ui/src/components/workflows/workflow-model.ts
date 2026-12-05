/*
 * Form model of the workflow editor: conversion between workflow YAML and an
 * editable form, kept free of React so it can be unit tested.
 *
 * yamlToForm reads any YAML mapping leniently (the validator reports the
 * problems). formToYaml applies a form onto the previous YAML with the yaml
 * Document API: unchanged nodes keep their comments and style, and keys the
 * form does not know (x-* editor data) are preserved.
 */
import { Document, Pair, Scalar, YAMLMap, YAMLSeq, isMap, isNode, isScalar, isSeq, parseDocument } from 'yaml';
import { WORKFLOW_SCHEMA, formatCondition, parseCondition, type WorkflowCondition } from '@/lib/workflow-validate';

export type StepType = 'builtin' | 'coordinator' | 'agent' | 'run';
export const STEP_TYPES: readonly StepType[] = ['builtin', 'coordinator', 'agent', 'run'];

export interface WriteRuleForm { mode: 'file' | 'under'; path: string; stages: string[] }
export interface RuleForm { if: string; error: string }
export interface RouteForm { if: string; failure: string; log: string; next: string }

export interface RoleForm {
  uid: string;
  key: string;
  /** Role name in the YAML the form was last synced with (null = new). */
  origKey: string | null;
  phase: string;
  tools: string;
  max_steps: number;
  prompt_text: string;
  note: string;
  intro: string;
  write: WriteRuleForm[];
  mcp_deny: string[];
  serial_tools: boolean;
}

export interface ArtifactForm { uid: string; key: string; origKey: string | null; path: string; label: string }

export interface StepForm {
  uid: string;
  id: string;
  /** Step id in the YAML the form was last synced with (null = new). */
  origId: string | null;
  type: StepType;
  builtin: string;
  coordinator: { roles: string[]; goal: string; artifacts: string[]; pass_failure: boolean; require: RuleForm[] };
  agent: { role: string; task: string; require: RuleForm[]; retries: number };
  run: string;
  attempt: boolean;
  progress: string;
  local: string;
  before: string[];
  routes: RouteForm[];
  next: string;
}

export interface WorkflowForm {
  name: string;
  kind: string;
  description: string;
  outcome: string;
  exhausted: string;
  roles: RoleForm[];
  artifacts: ArtifactForm[];
  steps: StepForm[];
}

let uidCounter = 0;
export function newUid(): string {
  uidCounter += 1;
  return `u${uidCounter}`;
}

// ---------------------------------------------------------------------------
// Lenient readers.

type Obj = Record<string, unknown>;
const asObj = (v: unknown): Obj => (v && typeof v === 'object' && !Array.isArray(v) ? (v as Obj) : {});
const asArr = (v: unknown): unknown[] => (Array.isArray(v) ? v : []);
const str = (v: unknown): string =>
  v === undefined || v === null ? '' : typeof v === 'object' ? '' : String(v);
const bool = (v: unknown): boolean => v === true;
const int = (v: unknown): number => (typeof v === 'number' && Number.isFinite(v) ? Math.trunc(v) : 0);
const strArr = (v: unknown): string[] => asArr(v).map(str);

const readRule = (v: unknown): RuleForm => {
  const o = asObj(v);
  return { if: str(o.if), error: str(o.error) };
};

export function emptyRole(key = ''): RoleForm {
  return {
    uid: newUid(), key, origKey: null, phase: '', tools: '', max_steps: 0, prompt_text: '', note: '', intro: '',
    write: [], mcp_deny: [], serial_tools: false,
  };
}

export function emptyArtifact(key = ''): ArtifactForm {
  return { uid: newUid(), key, origKey: null, path: '', label: '' };
}

export function emptyStep(id = '', type: StepType = 'run'): StepForm {
  return {
    uid: newUid(), id, origId: null, type, builtin: '',
    coordinator: { roles: [], goal: '', artifacts: [], pass_failure: false, require: [] },
    agent: { role: '', task: '', require: [], retries: 0 },
    run: '', attempt: false, progress: '', local: '', before: [], routes: [], next: '',
  };
}

function readRole(key: string, v: unknown): RoleForm {
  const o = asObj(v);
  return {
    ...emptyRole(key),
    origKey: key,
    phase: str(o.phase),
    tools: str(o.tools),
    max_steps: int(o.max_steps),
    prompt_text: str(o.prompt_text),
    note: str(o.note),
    intro: str(o.intro),
    write: asArr(o.write).map((w) => {
      const wo = asObj(w);
      const under = str(wo.under);
      return under !== '' && str(wo.file) === ''
        ? { mode: 'under' as const, path: under, stages: strArr(wo.stages) }
        : { mode: 'file' as const, path: str(wo.file), stages: strArr(wo.stages) };
    }),
    mcp_deny: strArr(o.mcp_deny),
    serial_tools: bool(o.serial_tools),
  };
}

function readStep(v: unknown): StepForm {
  const o = asObj(v);
  const c = asObj(o.coordinator);
  const a = asObj(o.agent);
  let type: StepType = 'run';
  if (str(o.builtin) !== '') type = 'builtin';
  else if (o.coordinator !== undefined && o.coordinator !== null) type = 'coordinator';
  else if (o.agent !== undefined && o.agent !== null) type = 'agent';
  const id = str(o.id);
  return {
    ...emptyStep(id, type),
    origId: id,
    builtin: str(o.builtin),
    coordinator: {
      roles: strArr(c.roles), goal: str(c.goal), artifacts: strArr(c.artifacts),
      pass_failure: bool(c.pass_failure), require: asArr(c.require).map(readRule),
    },
    agent: { role: str(a.role), task: str(a.task), require: asArr(a.require).map(readRule), retries: int(a.retries) },
    run: str(o.run),
    attempt: bool(o.attempt),
    progress: str(o.progress),
    local: str(o.local),
    before: strArr(o.before),
    routes: asArr(o.routes).map((r) => {
      const ro = asObj(r);
      return { if: str(ro.if), failure: str(ro.failure), log: str(ro.log), next: str(ro.next) };
    }),
    next: str(o.next),
  };
}

/** Reads workflow YAML into a form (error = the YAML is not a mapping). */
export function yamlToForm(text: string): { form?: WorkflowForm; error?: string } {
  const doc = parseDocument(text);
  if (doc.errors.length > 0) return { error: doc.errors[0].message };
  const js = doc.toJS() as unknown;
  if (!js || typeof js !== 'object' || Array.isArray(js)) return { error: 'workflow YAML must be a mapping at the top level' };
  const o = js as Obj;
  return {
    form: {
      name: str(o.name),
      kind: str(o.kind),
      description: str(o.description),
      outcome: str(o.outcome),
      exhausted: str(o.exhausted),
      roles: Object.entries(asObj(o.roles)).map(([k, v]) => readRole(k, v)),
      artifacts: Object.entries(asObj(o.artifacts)).map(([k, v]) => {
        const ao = asObj(v);
        return { ...emptyArtifact(k), origKey: k, path: str(ao.path), label: str(ao.label) };
      }),
      steps: asArr(o.steps).map(readStep),
    },
  };
}

/** Marks the form as synced with the YAML just generated from it. */
export function rebaseForm(form: WorkflowForm): WorkflowForm {
  return {
    ...form,
    roles: form.roles.map((r) => (r.origKey === r.key ? r : { ...r, origKey: r.key })),
    artifacts: form.artifacts.map((a) => (a.origKey === a.key ? a : { ...a, origKey: a.key })),
    steps: form.steps.map((s) => (s.origId === s.id ? s : { ...s, origId: s.id })),
  };
}

// ---------------------------------------------------------------------------
// Writing onto a yaml Document.

/** A field value: plain data, undefined (remove the key) or a node builder. */
type Builder = (old: unknown) => unknown;
type Entries = [string, unknown][];

const FIELDS = WORKFLOW_SCHEMA.fields;

const optStr = (s: string) => (s === '' ? undefined : s);
const optBool = (b: boolean) => (b ? true : undefined);
const optNum = (n: number) => (n === 0 ? undefined : n);
const optArr = (a: string[]) => (a.length === 0 ? undefined : a);

function isEmptyish(v: unknown): boolean {
  if (v === undefined || v === null || v === '' || v === false || v === 0) return true;
  if (Array.isArray(v)) return v.length === 0;
  if (typeof v === 'object') return Object.keys(v as Obj).length === 0;
  return false;
}

function nodeJS(doc: Document, node: unknown): unknown {
  return isNode(node) ? node.toJS(doc) : node;
}

function keyOf(pair: Pair): string {
  return isScalar(pair.key) ? String(pair.key.value) : String(pair.key);
}

function hasMultiline(v: unknown): boolean {
  if (typeof v === 'string') return v.includes('\n');
  if (Array.isArray(v)) return v.some(hasMultiline);
  if (v && typeof v === 'object') return Object.values(v as Obj).some(hasMultiline);
  return false;
}

function setOrdered(doc: Document, map: YAMLMap, key: string, node: unknown, order: string[]) {
  if (map.has(key)) {
    map.set(key, node);
    return;
  }
  const rank = order.indexOf(key);
  let idx = rank < 0 ? map.items.length : 0;
  if (rank >= 0) {
    map.items.forEach((p, i) => {
      const r = order.indexOf(keyOf(p as Pair));
      if (r >= 0 && r < rank) idx = i + 1;
    });
  }
  map.items.splice(idx, 0, doc.createPair(key, node) as Pair<unknown, unknown>);
}

function applyFields(doc: Document, map: YAMLMap, entries: Entries, order: string[]) {
  for (const [key, val] of entries) {
    const old = map.get(key, true);
    if (typeof val === 'function') {
      const node = (val as Builder)(old);
      if (node === undefined) map.delete(key);
      else if (node !== old) setOrdered(doc, map, key, node, order);
      continue;
    }
    const oldJS = nodeJS(doc, old);
    if (val === undefined) {
      if (map.has(key) && !isEmptyish(oldJS)) map.delete(key);
      continue;
    }
    if (old !== undefined && JSON.stringify(oldJS) === JSON.stringify(val)) continue;
    if (isScalar(old) && typeof val !== 'object') {
      if (typeof val === 'string' && val.includes('\n')) {
        if (old.type !== Scalar.BLOCK_LITERAL && old.type !== Scalar.BLOCK_FOLDED) old.type = Scalar.BLOCK_LITERAL;
      } else if (old.type === Scalar.BLOCK_LITERAL || old.type === Scalar.BLOCK_FOLDED) {
        old.type = undefined;
      }
      old.value = val;
      continue;
    }
    const node = doc.createNode(val);
    if ((isSeq(old) || isMap(old)) && (isSeq(node) || isMap(node)) && !hasMultiline(val)) node.flow = old.flow;
    if (typeof val === 'string' && val.includes('\n') && isScalar(node)) node.type = Scalar.BLOCK_LITERAL;
    setOrdered(doc, map, key, node, order);
  }
  if (map.flow && hasMultiline(map.toJS(doc))) map.flow = false;
}

/** Builder for a list of mappings, matched to the old items by index. */
function seqOfMaps<T>(doc: Document, items: T[], entries: (item: T) => Entries, order: string[]): Builder {
  return (old) => {
    if (items.length === 0) return undefined;
    const seq = isSeq(old) ? old : new YAMLSeq();
    seq.items = items.map((item, i) => {
      const src = seq.items[i];
      const m = isMap(src) ? src : new YAMLMap();
      if (!isMap(src) && isSeq(old)) m.flow = old.flow;
      applyFields(doc, m, entries(item), order);
      return m;
    });
    if (seq.flow && hasMultiline(seq.toJS(doc))) seq.flow = false;
    return seq;
  };
}

/** Builder for a mapping of named mappings (roles, artifacts). */
function namedMaps<T extends { key: string; origKey: string | null }>(
  doc: Document, items: T[], entries: (item: T) => Entries, order: string[],
): Builder {
  return (old) => {
    if (items.length === 0) return undefined;
    const map = isMap(old) ? old : new YAMLMap();
    const oldPairs = map.items as Pair[];
    const used = new Set<Pair>();
    map.items = items.map((item) => {
      const lookup = item.origKey ?? item.key;
      let pair = oldPairs.find((p) => keyOf(p) === lookup) ?? oldPairs.find((p) => keyOf(p) === item.key);
      if (pair && used.has(pair)) pair = pair.clone() as Pair;
      if (!pair) pair = doc.createPair(item.key, new YAMLMap()) as Pair;
      used.add(pair);
      if (isScalar(pair.key)) pair.key.value = item.key;
      else pair.key = doc.createNode(item.key);
      if (!isMap(pair.value)) pair.value = new YAMLMap();
      applyFields(doc, pair.value as YAMLMap, entries(item), order);
      return pair;
    }) as Pair<unknown, unknown>[];
    return map;
  };
}

const ruleEntries = (r: RuleForm): Entries => [['if', r.if], ['error', optStr(r.error)]];

function roleEntries(doc: Document, r: RoleForm): Entries {
  return [
    ['phase', optStr(r.phase)],
    ['prompt_text', optStr(r.prompt_text)],
    ['note', optStr(r.note)],
    ['intro', optStr(r.intro)],
    ['tools', optStr(r.tools)],
    ['write', seqOfMaps(doc, r.write, (w) => [
      ['file', w.mode === 'file' ? w.path : undefined],
      ['under', w.mode === 'under' ? w.path : undefined],
      ['stages', optArr(w.stages)],
    ], FIELDS.write_rule)],
    ['mcp_deny', optArr(r.mcp_deny)],
    ['serial_tools', optBool(r.serial_tools)],
    ['max_steps', optNum(r.max_steps)],
  ];
}

function subMap(doc: Document, entries: Entries, order: string[]): Builder {
  return (old) => {
    const m = isMap(old) ? old : new YAMLMap();
    applyFields(doc, m, entries, order);
    return m;
  };
}

const removeKey: Builder = () => undefined;

function stepEntries(doc: Document, s: StepForm): Entries {
  const c = s.coordinator;
  const a = s.agent;
  return [
    ['id', s.id],
    ['builtin', s.type === 'builtin' ? s.builtin : undefined],
    ['coordinator', s.type === 'coordinator'
      ? subMap(doc, [
        ['roles', c.roles],
        ['goal', optStr(c.goal)],
        ['artifacts', optArr(c.artifacts)],
        ['pass_failure', optBool(c.pass_failure)],
        ['require', seqOfMaps(doc, c.require, ruleEntries, FIELDS.rule)],
      ], FIELDS.coordinator)
      : removeKey],
    ['agent', s.type === 'agent'
      ? subMap(doc, [
        ['role', a.role],
        ['task', optStr(a.task)],
        ['require', seqOfMaps(doc, a.require, ruleEntries, FIELDS.rule)],
        ['retries', optNum(a.retries)],
      ], FIELDS.agent)
      : removeKey],
    ['run', s.type === 'run' ? s.run : undefined],
    ['attempt', optBool(s.attempt)],
    ['progress', optStr(s.progress)],
    ['local', optStr(s.local)],
    ['before', optArr(s.before)],
    ['routes', seqOfMaps(doc, s.routes, (r) => [
      ['if', r.if], ['failure', optStr(r.failure)], ['log', optStr(r.log)], ['next', r.next],
    ], FIELDS.route)],
    ['next', optStr(s.next)],
  ];
}

function stepsBuilder(doc: Document, steps: StepForm[]): Builder {
  return (old) => {
    const seq = isSeq(old) ? old : new YAMLSeq();
    const oldMaps = seq.items.filter(isMap) as YAMLMap[];
    const used = new Set<YAMLMap>();
    seq.items = steps.map((s) => {
      let m = s.origId === null ? undefined : oldMaps.find((x) => String(x.get('id') ?? '') === s.origId);
      if (m && used.has(m)) m = m.clone() as YAMLMap;
      if (!m) m = new YAMLMap();
      used.add(m);
      applyFields(doc, m, stepEntries(doc, s), FIELDS.step);
      return m;
    });
    return seq;
  };
}

/**
 * Applies the form onto `baseYaml` (the YAML the form was last synced with)
 * and returns the new YAML text.
 */
export function formToYaml(form: WorkflowForm, baseYaml = ''): string {
  let doc: Document = parseDocument(baseYaml);
  if (doc.errors.length > 0 || !isMap(doc.contents)) doc = new Document({});
  const root = doc.contents as YAMLMap;
  applyFields(doc, root, [
    ['name', form.name],
    ['kind', form.kind],
    ['description', optStr(form.description)],
    ['outcome', optStr(form.outcome)],
    ['roles', namedMaps(doc, form.roles, (r) => roleEntries(doc, r), FIELDS.role)],
    ['artifacts', namedMaps(doc, form.artifacts, (a) => [['path', a.path], ['label', optStr(a.label)]], FIELDS.artifact)],
    ['exhausted', optStr(form.exhausted)],
    ['steps', stepsBuilder(doc, form.steps)],
  ], FIELDS.workflow);
  return doc.toString({ lineWidth: 0 });
}

// ---------------------------------------------------------------------------
// Editor helpers.

export function builtinsForKind(kind: string) {
  return WORKFLOW_SCHEMA.builtins.filter((b) => kind === '' || b.kinds.includes(kind));
}

export function outcomesForKind(kind: string) {
  return WORKFLOW_SCHEMA.outcomes.filter((o) => kind === '' || o.kinds.includes(kind));
}

export function conditionSpec(name: string) {
  return WORKFLOW_SCHEMA.conditions.find((c) => c.name === name);
}

/** Splits a condition for the condition builder. */
export function splitCondition(text: string): WorkflowCondition {
  return parseCondition(text);
}

/** Joins the condition builder's parts, dropping parts the condition does not take. */
export function joinCondition(c: WorkflowCondition): string {
  const spec = conditionSpec(c.name);
  if (!spec) return formatCondition(c);
  return formatCondition({
    neg: c.neg,
    name: c.name,
    artifact: spec.artifact ? c.artifact : '',
    arg: spec.arg ? c.arg : '',
  });
}

export function moveItem<T>(items: T[], from: number, to: number): T[] {
  if (to < 0 || to >= items.length || from === to) return items;
  const out = items.slice();
  const [it] = out.splice(from, 1);
  out.splice(to, 0, it);
  return out;
}

/** A name not in `taken`: base, base-2, base-3, … */
export function uniqueName(base: string, taken: Iterable<string>): string {
  const set = new Set(taken);
  if (!set.has(base)) return base;
  for (let i = 2; ; i++) if (!set.has(`${base}-${i}`)) return `${base}-${i}`;
}

export type RefKind = 'step' | 'role' | 'artifact';

function renameCondArtifact(cond: string, from: string, to: string): string {
  const c = parseCondition(cond);
  return c.artifact === from ? formatCondition({ ...c, artifact: to }) : cond;
}

/**
 * Renames a step id, role or artifact in every reference to it. Nothing is
 * renamed when `from` or `to` names another item (ambiguous while typing).
 */
export function renameRefs(form: WorkflowForm, kind: RefKind, from: string, to: string): WorkflowForm {
  if (from === '' || from === to) return form;
  const names = kind === 'step' ? form.steps.map((s) => s.id) : kind === 'role' ? form.roles.map((r) => r.key) : form.artifacts.map((a) => a.key);
  // `names` already holds the new name once; any other hit is a collision.
  if (names.filter((n) => n === to).length > 1 || names.includes(from)) return form;
  const sub = (v: string) => (v === from ? to : v);
  if (kind === 'step') {
    return {
      ...form,
      roles: form.roles.map((r) => ({ ...r, write: r.write.map((w) => ({ ...w, stages: w.stages.map(sub) })) })),
      steps: form.steps.map((s) => ({ ...s, next: sub(s.next), routes: s.routes.map((r) => ({ ...r, next: sub(r.next) })) })),
    };
  }
  if (kind === 'role') {
    return {
      ...form,
      steps: form.steps.map((s) => ({
        ...s,
        coordinator: { ...s.coordinator, roles: s.coordinator.roles.map(sub) },
        agent: { ...s.agent, role: sub(s.agent.role) },
      })),
    };
  }
  const cond = <T extends { if: string }>(r: T): T => ({ ...r, if: renameCondArtifact(r.if, from, to) });
  return {
    ...form,
    steps: form.steps.map((s) => ({
      ...s,
      coordinator: { ...s.coordinator, artifacts: s.coordinator.artifacts.map(sub), require: s.coordinator.require.map(cond) },
      agent: { ...s.agent, require: s.agent.require.map(cond) },
      before: s.before.map((b) => (b === `remove:${from}` ? `remove:${to}` : b)),
      routes: s.routes.map(cond),
    })),
  };
}

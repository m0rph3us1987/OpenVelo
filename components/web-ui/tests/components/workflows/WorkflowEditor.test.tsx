import { describe, it } from 'node:test';
import assert from 'node:assert';
import * as fs from 'node:fs';
import * as path from 'node:path';
import * as React from 'react';
import ReactDOMServer from 'react-dom/server';
import { WorkflowEditor, type EditorTab } from '@/components/workflows/WorkflowEditor';
import type { Workflow } from '@/lib/types';

const TABS: EditorTab[] = ['general', 'roles', 'artifacts', 'steps', 'yaml'];

function workflow(kind: 'coder' | 'tester', isSystem: boolean): Workflow {
  const yaml = fs.readFileSync(path.join(process.cwd(), 'workflows', `${kind}.yaml`), 'utf8');
  return {
    id: 1, name: kind, kind, description: null, yaml, is_system: isSystem ? 1 : 0,
    created_by: null, created_at: '', updated_at: '',
  };
}

function render(w: Workflow, tab: EditorTab, canEdit: boolean): string {
  const noop = () => {};
  return ReactDOMServer.renderToString(
    <WorkflowEditor
      workflow={w} otherNames={[]} canEdit={canEdit} tab={tab}
      onTabChange={noop} onDirtyChange={noop} onSaved={noop} onClone={noop} onDelete={noop}
    />,
  );
}

describe('WorkflowEditor', () => {
  for (const kind of ['coder', 'tester'] as const) {
    for (const tab of TABS) {
      it(`renders the ${tab} tab of the ${kind} workflow`, () => {
        assert.ok(render(workflow(kind, false), tab, true).length > 0);
      });
    }
  }

  it('fills the steps form from the YAML', () => {
    const w = workflow('coder', false);
    const firstId = /^\s*- id:\s*(\S+)/m.exec(w.yaml)![1];
    assert.ok(render(w, 'steps', true).includes(`value="${firstId}"`));
  });

  it('shows system workflows read-only with a clone button for admins', () => {
    const html = render(workflow('coder', true), 'general', true);
    assert.match(html, /System workflows are read-only/);
    assert.match(html, /Clone to edit/);
    assert.doesNotMatch(html, />Save</);
  });

  it('hides edit actions from non-admins', () => {
    const html = render(workflow('coder', false), 'yaml', false);
    assert.match(html, /only administrators can edit/);
    assert.doesNotMatch(html, /Clone|Delete|>Save</);
    assert.match(html, /readOnly|readonly/);
  });
});

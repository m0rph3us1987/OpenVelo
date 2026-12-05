package job

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"agent-cli/internal/workflow"
)

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sorted(s []string) []string {
	s = append([]string(nil), s...)
	sort.Strings(s)
	return s
}

// TestRegistriesMatchSchema: every builtin, condition and outcome the
// workflow package (and schema.json) declares has a Go implementation here,
// and vice versa.
func TestRegistriesMatchSchema(t *testing.T) {
	for _, c := range []struct {
		name      string
		got, want []string
	}{
		{"builtins", keys(builtins), sorted(workflow.BuiltinNames())},
		{"conditions", keys(conditions), sorted(workflow.ConditionNames())},
		{"outcomes", keys(outcomeReporters), sorted(workflow.OutcomeNames())},
	} {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s: implemented %v, declared %v", c.name, c.got, c.want)
		}
	}
}

// noReviewWorkflow is the coder system workflow without the reviewing step.
func noReviewWorkflow(t *testing.T) string {
	t.Helper()
	src := string(workflow.Source("coder"))
	start, end := strings.Index(src, "  - id: reviewing\n"), strings.Index(src, "  - id: documenting\n")
	if start < 0 || end < start {
		t.Fatal("coder.yaml has no reviewing step before documenting")
	}
	src = src[:start] + src[end:]
	src = strings.Replace(src, "name: coder\n", "name: no-review\n", 1)
	if !strings.Contains(src, "    next: reviewing\n") {
		t.Fatal("testing does not route to reviewing")
	}
	return strings.Replace(src, "    next: reviewing\n", "    next: documenting\n", 1)
}

// TestHandshakeWorkflowOverride: a workflow sent in the handshake replaces
// the default: here the reviewing stage is skipped.
func TestHandshakeWorkflowOverride(t *testing.T) {
	h := newHarness(t, &scripted{fn: delegating(call("write_file", map[string]string{"path": "out.txt", "content": "ok"}), "wrote out.txt")})
	_ = os.MkdirAll(h.opts.RepoPath, 0o755)
	o := New(Config{Story: "write out.txt", BuildCmd: "test -f out.txt", Workflow: noReviewWorkflow(t)}, h.opts).Run(context.Background())
	if o.Status != "success" {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	if got := h.stageSeq(); got != "blueprinting/1,implementing/1,testing/1,documenting/1" {
		t.Fatalf("stages %s", got)
	}
	if !strings.Contains(h.log.String(), "Workflow: no-review (coder)") {
		t.Errorf("workflow not logged:\n%s", h.log)
	}
}

// TestHandshakeWorkflowInvalid: an invalid handshake workflow ends the job
// with status error before any work.
func TestHandshakeWorkflowInvalid(t *testing.T) {
	fake := &scripted{fn: delegating(answer("x"), "x")}
	h := newHarness(t, fake)
	_ = os.MkdirAll(h.opts.RepoPath, 0o755)
	bad := strings.Replace(noReviewWorkflow(t), "builtin: build_test", "builtin: nope", 1)
	o := New(Config{Story: "x", Workflow: bad}, h.opts).Run(context.Background())
	if o.Status != "error" || !strings.Contains(o.Error, "handshake workflow") || !strings.Contains(o.Error, `unknown builtin "nope"`) {
		t.Fatalf("outcome %+v", o)
	}
	if len(h.stages()) != 0 {
		t.Fatalf("stages ran: %v", h.stages())
	}
}

// TestDefaultWorkflowByPipeline: without a handshake workflow the pipeline
// picks the embedded system workflow.
func TestDefaultWorkflowByPipeline(t *testing.T) {
	for pipeline, want := range map[string]string{"": "coder", "agent": "coder", "tester": "tester"} {
		j := New(Config{}, Options{Pipeline: pipeline, PlanPath: filepath.Join(t.TempDir(), "p")})
		if j.wfErr != nil || j.WorkflowKind() != want {
			t.Errorf("%q: kind %q err %v", pipeline, j.WorkflowKind(), j.wfErr)
		}
	}
}

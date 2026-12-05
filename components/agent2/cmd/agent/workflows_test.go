package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-cli/internal/workflow"
)

func TestValidateArg(t *testing.T) {
	for _, c := range []struct {
		args []string
		path string
		ok   bool
	}{
		{[]string{"-validate", "x.yaml"}, "x.yaml", true},
		{[]string{"--validate=-"}, "-", true},
		{[]string{"-validate"}, "", true},
		{[]string{"-serve"}, "", false},
	} {
		if p, ok := validateArg(c.args); p != c.path || ok != c.ok {
			t.Errorf("%v: %q %v", c.args, p, ok)
		}
	}
}

func TestValidateWorkflow(t *testing.T) {
	run := func(path, stdin string) (int, validateResult) {
		var out bytes.Buffer
		code := validateWorkflow(path, strings.NewReader(stdin), &out)
		var res validateResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatalf("output %q: %v", out.String(), err)
		}
		return code, res
	}
	if code, res := run("-", string(workflow.Source("tester"))); code != 0 || !res.OK || res.Kind != "tester" || len(res.Errors) != 0 {
		t.Errorf("tester: %d %+v", code, res)
	}
	f := filepath.Join(t.TempDir(), "bad.yaml")
	_ = os.WriteFile(f, []byte("name: Bad\nkind: coder\nsteps:\n  - id: a\n    builtin: nope\n    next: zz\n"), 0o644)
	code, res := run(f, "")
	if code != 1 || res.OK || len(res.Errors) < 3 {
		t.Errorf("bad: %d %+v", code, res)
	}
	if code, res := run(filepath.Join(t.TempDir(), "missing"), ""); code != 2 || res.OK || len(res.Errors) != 1 {
		t.Errorf("missing: %d %+v", code, res)
	}
}

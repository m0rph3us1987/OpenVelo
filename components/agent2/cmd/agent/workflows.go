package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"agent-cli/internal/workflow"
)

// validateResult is the output of -validate.
type validateResult struct {
	OK     bool     `json:"ok"`
	Kind   string   `json:"kind,omitempty"`
	Name   string   `json:"name,omitempty"`
	Errors []string `json:"errors"`
}

// validateArg returns the argument of -validate / --validate (ok = the
// command line is a validation request).
func validateArg(args []string) (string, bool) { return flagArg(args, "validate") }

// flagArg returns the value of the flag -name / --name / -name=v (ok = the
// flag is present).
func flagArg(args []string, flagName string) (string, bool) {
	for i, a := range args {
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") || name != flagName {
			continue
		}
		if hasVal {
			return val, true
		}
		if i+1 < len(args) {
			return args[i+1], true
		}
		return "", true
	}
	return "", false
}

// validateWorkflow validates a workflow definition (a file, or stdin for
// "-") and prints {"ok", "errors"} as JSON; the exit code is 0 when it is
// valid, else 1 (2 when it cannot be read).
func validateWorkflow(path string, in io.Reader, out io.Writer) int {
	var b []byte
	var err error
	switch path {
	case "":
		err = fmt.Errorf("-validate needs a file or - (stdin)")
	case "-":
		b, err = io.ReadAll(in)
	default:
		b, err = os.ReadFile(path)
	}
	res := validateResult{Errors: []string{}}
	code := 0
	if err != nil {
		res.Errors = []string{err.Error()}
		code = 2
	} else if wf, perr := workflow.Parse(b); perr != nil {
		res.Errors = workflow.Problems(perr)
		code = 1
	} else {
		res.OK, res.Kind, res.Name = true, wf.Kind, wf.Name
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	_ = enc.Encode(res)
	return code
}

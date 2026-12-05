package main

import (
	"reflect"
	"testing"

	"agent-cli/internal/job"
)

func TestFinishData(t *testing.T) {
	for _, c := range []struct {
		name string
		o    job.Outcome
		want map[string]any
	}{
		{"agent success", job.Outcome{Status: "success", Branch: "feature-1", Result: "done"},
			map[string]any{"status": "success", "branch": "feature-1", "result": "done"}},
		{"agent error", job.Outcome{Status: "error", Error: "boom", MaxRetriesReached: true},
			map[string]any{"status": "error", "error": "boom", "maxRetriesReached": true}},
		{"tester fail", job.Outcome{Status: "success", Result: "s", Verdict: "fail", Summary: "s", PassedTests: `{"tasks":[]}`},
			map[string]any{"status": "success", "result": "s", "verdict": "fail", "summary": "s", "passed_tests": `{"tasks":[]}`}},
		{"tester error", job.Outcome{Status: "error", Error: "boom", Verdict: "fail", PassedTests: `{"tasks":[]}`},
			map[string]any{"status": "error", "error": "boom", "maxRetriesReached": false, "verdict": "fail", "passed_tests": `{"tasks":[]}`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := finishData(c.o); !reflect.DeepEqual(got, c.want) {
				t.Errorf("finishData = %v, want %v", got, c.want)
			}
		})
	}
}

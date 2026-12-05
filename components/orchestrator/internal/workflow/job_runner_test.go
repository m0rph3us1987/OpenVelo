package workflow

import (
	"testing"

	"openvelo/orchestrator/internal/wsclient"
)

func TestJobKind(t *testing.T) {
	str := func(s string) *string { return &s }
	cases := []struct {
		name string
		job  wsclient.JobPayload
		want string
	}{
		{"tester workflow", wsclient.JobPayload{WorkflowKind: "tester", Type: str("implementation")}, JobKindTester},
		{"coder workflow", wsclient.JobPayload{WorkflowKind: "coder", Type: str("test")}, JobKindAgent},
		{"case-insensitive", wsclient.JobPayload{WorkflowKind: " Tester "}, JobKindTester},
		{"fallback test type", wsclient.JobPayload{Type: str("test")}, JobKindTester},
		{"fallback implementation", wsclient.JobPayload{Type: str("implementation")}, JobKindAgent},
		{"fallback no type", wsclient.JobPayload{}, JobKindAgent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := JobKind(tc.job); got != tc.want {
				t.Fatalf("JobKind = %q, want %q", got, tc.want)
			}
		})
	}
}

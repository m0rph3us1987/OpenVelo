package agentws

import (
	"encoding/json"
	"strings"
	"testing"

	"openvelo/orchestrator/internal/config"
)

func TestHandshakesIncludeWorkflow(t *testing.T) {
	cfg := &config.GlobalConfig{StagingBranch: "staging"}
	yaml := "name: big\n" + strings.Repeat("# padding line\n", 7000) // ~100KB

	for name, msg := range map[string]interface{}{
		"agent":  buildAgentHandshake(cfg, 5, "Title", "story", yaml),
		"tester": buildTesterHandshake(cfg, 5, "Title", "story", "t1", yaml),
	} {
		b, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		var decoded struct {
			Type   string                 `json:"type"`
			JobID  int64                  `json:"job_id"`
			Config map[string]interface{} `json:"config"`
		}
		if err := json.Unmarshal(b, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.Type != "handshake" || decoded.JobID != 5 {
			t.Fatalf("%s: bad envelope %+v", name, decoded)
		}
		if decoded.Config["workflow"] != yaml {
			t.Fatalf("%s: config.workflow missing or altered", name)
		}
	}
}

func TestHandshakeOmitsEmptyWorkflow(t *testing.T) {
	b, _ := json.Marshal(buildAgentHandshake(&config.GlobalConfig{}, 1, "t", "s", ""))
	if strings.Contains(string(b), `"workflow"`) {
		t.Fatalf("empty workflow should be omitted: %s", b)
	}
}

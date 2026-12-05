// Package tokenlog records one line per LLM request of a job (prompt size,
// cache hits, output, latency, which tool outputs the prompt carried) and
// aggregates those lines into a report: where the tokens of a job went.
package tokenlog

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"agent-cli/internal/llm"
)

// Record is one LLM request.
type Record struct {
	Time       time.Time      `json:"t"`
	Job        string         `json:"job,omitempty"`
	Agent      string         `json:"agent"`           // coordinator, w1, setup, …
	Role       string         `json:"role,omitempty"`  // workflow role
	Model      string         `json:"model,omitempty"` // model name
	Stage      string         `json:"stage,omitempty"` // coordinator stage active at the time
	Kind       string         `json:"kind"`            // step or summary
	Step       int            `json:"step"`
	Messages   int            `json:"messages"`
	EstPrompt  int            `json:"est_prompt"`            // estimated prompt tokens
	EstTools   int            `json:"est_tools,omitempty"`   // of which tool schemas
	ToolTokens map[string]int `json:"tool_tokens,omitempty"` // estimated tool-result tokens in the prompt, by tool
	Prompt     int            `json:"prompt"`                // reported prompt tokens incl. cache read/write (0 = not reported)
	Cached     int            `json:"cached,omitempty"`      // reported cache reads
	CacheWrite int            `json:"cache_write,omitempty"` // reported cache writes
	Output     int            `json:"output"`                // reported output tokens incl. reasoning
	Reasoning  int            `json:"reasoning,omitempty"`
	LatencyMS  int64          `json:"latency_ms"`
	Error      string         `json:"error,omitempty"`
}

// SetUsage fills the reported counters from a completion's usage. The
// prompt always includes the cache counters and the output the reasoning
// (OpenAI counts them inside, Anthropic on top).
func (r *Record) SetUsage(u *llm.Usage) {
	if u == nil {
		return
	}
	r.Cached, r.CacheWrite, r.Reasoning = u.CachedTokens, u.CacheWriteTokens, u.ReasoningTokens
	r.Prompt = u.PromptTokens
	if r.Prompt < r.Cached+r.CacheWrite {
		r.Prompt += r.Cached + r.CacheWrite
	}
	r.Output = u.CompletionTokens
	if r.Output < r.Reasoning {
		r.Output += r.Reasoning
	}
}

// input is the prompt size: reported, else estimated.
func (r Record) input() int {
	if r.Prompt > 0 {
		return r.Prompt
	}
	return r.EstPrompt
}

// Log collects the records of a job, writes them to an optional JSONL file
// and aggregates them. Safe for concurrent use; a nil *Log ignores records.
type Log struct {
	mu   sync.Mutex
	w    io.WriteCloser
	agg  Aggregate
	path string
}

// Open returns a Log appending to path ("" = in memory only). On error the
// returned Log is still usable (in memory).
func Open(path string) (*Log, error) {
	l := &Log{}
	if path == "" {
		return l, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return l, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return l, err
	}
	l.w, l.path = f, path
	return l, nil
}

// Path is the JSONL file ("" = none).
func (l *Log) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Add records r.
func (l *Log) Add(r Record) {
	if l == nil {
		return
	}
	b, _ := json.Marshal(r)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.agg.Add(r)
	if l.w != nil {
		_, _ = l.w.Write(append(b, '\n'))
	}
}

// Report is the aggregate of all records so far.
func (l *Log) Report() string {
	if l == nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.agg.Report()
}

// Close closes the JSONL file.
func (l *Log) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.w == nil {
		return nil
	}
	err := l.w.Close()
	l.w = nil
	return err
}

// Read parses a JSONL token log; each line is a Record or an llm_request
// event ({"request": Record, …}, e.g. saved from the SSE stream). Other
// lines are skipped.
func Read(r io.Reader) ([]Record, error) {
	var out []Record
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		line := bytes.TrimPrefix(bytes.TrimSpace(sc.Bytes()), []byte("data:"))
		var rec struct {
			Record
			Request *Record `json:"request"`
		}
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		if rec.Request != nil {
			rec.Record = *rec.Request
		}
		if rec.Kind != "" {
			out = append(out, rec.Record)
		}
	}
	return out, sc.Err()
}

// Totals are the summed counters of a group of requests.
type Totals struct {
	Requests   int
	Input      int64 // prompt tokens (reported, else estimated)
	Cached     int64
	CacheWrite int64
	Output     int64
	MaxPrompt  int
	Latency    time.Duration
	Errors     int
	Reported   int // requests with provider usage
}

func (t *Totals) add(r Record) {
	t.Requests++
	in := r.input()
	t.Input += int64(in)
	t.Cached += int64(r.Cached)
	t.CacheWrite += int64(r.CacheWrite)
	t.Output += int64(r.Output)
	t.MaxPrompt = max(t.MaxPrompt, in)
	t.Latency += time.Duration(r.LatencyMS) * time.Millisecond
	if r.Error != "" {
		t.Errors++
	}
	if r.Prompt > 0 {
		t.Reported++
	}
}

// CacheRatio is the share of the input read from the cache.
func (t Totals) CacheRatio() float64 {
	if t.Input == 0 {
		return 0
	}
	return float64(t.Cached) / float64(t.Input)
}

// Aggregate groups records by agent, coordinator stage and model, and sums
// the tool output each prompt carried.
type Aggregate struct {
	All     Totals
	Summary Totals // compaction summaries
	ByAgent map[string]*Totals
	ByStage map[string]*Totals // coordinator requests by stage
	ByModel map[string]*Totals
	Resend  map[string]int64 // estimated tool-result tokens summed over all requests, by tool
	agents  []string         // in order of first request
}

// Add adds one record.
func (a *Aggregate) Add(r Record) {
	if a.ByAgent == nil {
		a.ByAgent, a.ByStage, a.ByModel, a.Resend = map[string]*Totals{}, map[string]*Totals{}, map[string]*Totals{}, map[string]int64{}
	}
	a.All.add(r)
	key := r.Agent
	if r.Role != "" && r.Role != r.Agent {
		key += " (" + r.Role + ")"
	}
	if _, ok := a.ByAgent[key]; !ok {
		a.agents = append(a.agents, key)
	}
	group(a.ByAgent, key).add(r)
	if r.Model != "" {
		group(a.ByModel, r.Model).add(r)
	}
	if r.Agent == "coordinator" && r.Stage != "" {
		group(a.ByStage, r.Stage).add(r)
	}
	if r.Kind == "summary" {
		a.Summary.add(r)
	}
	for k, v := range r.ToolTokens {
		a.Resend[k] += int64(v)
	}
}

func group(m map[string]*Totals, k string) *Totals {
	t := m[k]
	if t == nil {
		t = &Totals{}
		m[k] = t
	}
	return t
}

// Report renders the aggregate as plain text.
func (a *Aggregate) Report() string {
	if a.All.Requests == 0 {
		return "Token report: no LLM requests.\n"
	}
	var b strings.Builder
	t := a.All
	fmt.Fprintf(&b, "Token report: %d LLM requests, input %s (cached %s = %.0f%%, cache writes %s, uncached %s), output %s, max prompt %s, LLM time %s",
		t.Requests, num(t.Input), num(t.Cached), 100*t.CacheRatio(), num(t.CacheWrite), num(t.Input-t.Cached-t.CacheWrite), num(t.Output), num(int64(t.MaxPrompt)), t.Latency.Round(time.Second))
	if t.Errors > 0 {
		fmt.Fprintf(&b, ", %d failed", t.Errors)
	}
	if t.Reported < t.Requests {
		fmt.Fprintf(&b, " (%d requests without provider usage: input estimated)", t.Requests-t.Reported)
	}
	b.WriteString("\n")
	if a.Summary.Requests > 0 {
		fmt.Fprintf(&b, "  compaction summaries: %d requests, input %s, output %s\n", a.Summary.Requests, num(a.Summary.Input), num(a.Summary.Output))
	}
	table := func(title string, keys []string, m map[string]*Totals) {
		if len(keys) == 0 {
			return
		}
		fmt.Fprintf(&b, "  by %s:\n", title)
		for _, k := range keys {
			g := m[k]
			fmt.Fprintf(&b, "    %-28s %4d req  input %8s  avg %7s  max %7s  cached %3.0f%%  output %7s  %s\n",
				k, g.Requests, num(g.Input), num(g.Input/int64(g.Requests)), num(int64(g.MaxPrompt)), 100*g.CacheRatio(), num(g.Output), g.Latency.Round(time.Second))
		}
	}
	table("agent", a.agents, a.ByAgent)
	table("coordinator stage", byInput(a.ByStage), a.ByStage)
	if len(a.ByModel) > 1 {
		table("model", byInput(a.ByModel), a.ByModel)
	}
	if len(a.Resend) > 0 {
		type kv struct {
			k string
			v int64
		}
		var list []kv
		for k, v := range a.Resend {
			list = append(list, kv{k, v})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].v > list[j].v || list[i].v == list[j].v && list[i].k < list[j].k })
		if len(list) > 10 {
			list = list[:10]
		}
		b.WriteString("  tool output resent in prompts (estimated, summed over all requests):\n")
		for _, e := range list {
			fmt.Fprintf(&b, "    %-28s %8s  (%.0f%% of input)\n", e.k, num(e.v), 100*float64(e.v)/float64(max(t.Input, 1)))
		}
	}
	return b.String()
}

func byInput(m map[string]*Totals) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return m[keys[i]].Input > m[keys[j]].Input || m[keys[i]].Input == m[keys[j]].Input && keys[i] < keys[j]
	})
	return keys
}

// num formats a token count compactly (1234 → 1.2k, 3456789 → 3.46M).
func num(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1e6)
	case n >= 10_000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

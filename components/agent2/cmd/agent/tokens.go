package main

import (
	"fmt"
	"io"
	"os"

	"agent-cli/internal/tokenlog"
)

// analyzeTokens prints the token report of a JSONL token log (a file, or
// stdin for "-"): where a job's tokens went by agent, coordinator stage,
// model and resent tool output. Exit code 0, or 2 when it cannot be read.
func analyzeTokens(path string, in io.Reader, out, errOut io.Writer) int {
	var r io.Reader
	switch path {
	case "":
		fmt.Fprintln(errOut, "-analyze-tokens needs a file or - (stdin)")
		return 2
	case "-":
		r = in
	default:
		f, err := os.Open(path)
		if err != nil {
			fmt.Fprintln(errOut, err)
			return 2
		}
		defer f.Close()
		r = f
	}
	recs, err := tokenlog.Read(r)
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 2
	}
	var agg tokenlog.Aggregate
	for _, rec := range recs {
		agg.Add(rec)
	}
	fmt.Fprint(out, agg.Report())
	return 0
}

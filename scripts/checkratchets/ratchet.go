package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
)

// Ratchets maps rule name -> relative forward-slash file path -> max allowed count.
type Ratchets map[string]map[string]int

var trackedRules = []string{
	RuleExecNoCtx,
	RuleWallclockSleep,
}

type ruleFailure struct {
	Rule   string
	File   string
	Actual int
	Limit  int
	Lines  []int
}

type evalResult struct {
	Failures    []ruleFailure
	Tightenable int
}

func loadRatchets(path string) (Ratchets, []byte, error) {
	origBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read ratchets file %s: %w", path, err)
	}
	var r Ratchets
	if err := json.Unmarshal(origBytes, &r); err != nil {
		return nil, nil, fmt.Errorf("parse ratchets file %s: %w", path, err)
	}
	if r == nil {
		r = Ratchets{}
	}
	allowed := map[string]bool{
		RuleExecNoCtx:      true,
		RuleWallclockSleep: true,
	}
	for rule, files := range r {
		if !allowed[rule] {
			return nil, nil, fmt.Errorf("unknown ratchet rule %q in %s", rule, path)
		}
		for file, limit := range files {
			if limit < 0 {
				return nil, nil, fmt.Errorf("negative ratchet limit %d for %s (%s)", limit, file, rule)
			}
		}
	}
	for _, rule := range trackedRules {
		if r[rule] == nil {
			r[rule] = map[string]int{}
		}
	}
	return r, origBytes, nil
}

func marshalRatchets(r Ratchets) ([]byte, error) {
	out := make(Ratchets, len(trackedRules))
	for _, rule := range trackedRules {
		files := r[rule]
		if files == nil {
			files = map[string]int{}
		}
		out[rule] = files
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func evaluate(ratchets Ratchets, scan *ScanResult) evalResult {
	var res evalResult
	for _, rule := range trackedRules {
		limits := ratchets[rule]
		hitsByFile := scan.Violations[rule]

		fileSet := make(map[string]struct{}, len(limits)+len(hitsByFile))
		for f := range limits {
			fileSet[f] = struct{}{}
		}
		for f := range hitsByFile {
			fileSet[f] = struct{}{}
		}
		files := make([]string, 0, len(fileSet))
		for f := range fileSet {
			files = append(files, f)
		}
		sort.Strings(files)

		for _, f := range files {
			limit, recorded := limits[f]
			lines := hitsByFile[f]
			actual := len(lines)
			switch {
			case actual > limit:
				res.Failures = append(res.Failures, ruleFailure{
					Rule:   rule,
					File:   f,
					Actual: actual,
					Limit:  limit,
					Lines:  lines,
				})
			case recorded && (actual < limit || actual == 0):
				res.Tightenable++
			}
		}
	}
	return res
}

// tightenRatchets returns a strictly monotonically tightened copy of ratchets
// (zero headroom) along with the number of lowered or removed entries.
// Callers must only invoke this when evaluate reports zero failures.
func tightenRatchets(ratchets Ratchets, scan *ScanResult) (Ratchets, int) {
	out := make(Ratchets, len(trackedRules))
	changed := 0
	for _, rule := range trackedRules {
		next := make(map[string]int)
		hitsByFile := scan.Violations[rule]
		for f, limit := range ratchets[rule] {
			actual := len(hitsByFile[f])
			if actual <= 0 {
				changed++
				continue
			}
			if actual < limit {
				next[f] = actual
				changed++
			} else {
				next[f] = limit
			}
		}
		out[rule] = next
	}
	return out, changed
}

func ruleGuidance(rule string) string {
	switch rule {
	case RuleWallclockSleep:
		return "use testing/synctest or add '// wallclock-sleep: <reason>'"
	case RuleExecNoCtx:
		return "use exec.CommandContext or add '// exec-detached: <reason>'"
	default:
		return "reduce occurrences to meet ratchet limit"
	}
}

func writeFailureReport(w io.Writer, eval evalResult, scan *ScanResult) {
	for _, f := range eval.Failures {
		guidance := ruleGuidance(f.Rule)
		for _, line := range f.Lines {
			fmt.Fprintf(w, "::error file=%s,line=%d::%s: %s exceeds ratchet limit (%d > %d); %s\n",
				f.File, line, f.Rule, f.File, f.Actual, f.Limit, guidance)
		}
		fmt.Fprintf(w, "%s: %s has %d %s (limit %d); %s\n",
			f.Rule, f.File, f.Actual, plural(f.Actual, "occurrence", "occurrences"), f.Limit, guidance)
	}
	for _, se := range scan.SunsetErrors {
		fmt.Fprintf(w, "::error file=%s,line=%d::%s\n", se.File, se.Line, se.Message)
	}
}

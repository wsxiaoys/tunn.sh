// Command checkratchets enforces fast, zero-dependency static anti-pattern
// ratchets and comment-based expiry gates across the repository:
//
//   - wallclock_sleep: prevents new real wall-clock time.Sleep calls in Go tests
//     outside testing/synctest bubbles.
//   - exec_no_ctx: prevents new uncancelled exec.Command calls in production Go
//     packages under cmd/ and internal/.
//   - sunset markers: fails CI once a dated temporary migration comment has
//     passed its YYYY-MM-DD expiry date.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, time.Now().UTC()))
}

func run(args []string, stdout, stderr io.Writer, nowUTC time.Time) int {
	fs := flag.NewFlagSet("checkratchets", flag.ContinueOnError)
	fs.SetOutput(stderr)

	root := fs.String("root", ".", "repository root directory")
	ratchetsFlag := fs.String("ratchets", "scripts/checkratchets/ratchets.json", "path to ratchet JSON file (relative to -root unless absolute)")
	tighten := fs.Bool("tighten", false, "monotonically tighten ratchet limits to current measurements")
	asOfFlag := fs.String("as-of", "", "override UTC date (YYYY-MM-DD) for expiry checks")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "checkratchets: unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	asOfUTC := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)
	if *asOfFlag != "" {
		parsed, ok := parseStrictDate(*asOfFlag)
		if !ok {
			fmt.Fprintf(stderr, "checkratchets: invalid -as-of date %q (expected YYYY-MM-DD)\n", *asOfFlag)
			return 2
		}
		asOfUTC = parsed
	}

	ratchetsPath := *ratchetsFlag
	if !filepath.IsAbs(ratchetsPath) {
		ratchetsPath = filepath.Join(*root, ratchetsPath)
	}

	ratchets, origBytes, err := loadRatchets(ratchetsPath)
	if err != nil {
		fmt.Fprintf(stderr, "checkratchets: %v\n", err)
		return 1
	}

	scanRes, err := scanRepo(*root, asOfUTC)
	if err != nil {
		fmt.Fprintf(stderr, "checkratchets: scan failed: %v\n", err)
		return 1
	}

	eval := evaluate(ratchets, scanRes)
	if len(eval.Failures) > 0 || len(scanRes.SunsetErrors) > 0 {
		writeFailureReport(stdout, eval, scanRes)
		return 1
	}

	if *tighten {
		tightened, changedCount := tightenRatchets(ratchets, scanRes)
		newBytes, err := marshalRatchets(tightened)
		if err != nil {
			fmt.Fprintf(stderr, "checkratchets: marshal ratchets: %v\n", err)
			return 1
		}
		if string(origBytes) != string(newBytes) {
			if err := os.WriteFile(ratchetsPath, newBytes, 0o644); err != nil {
				fmt.Fprintf(stderr, "checkratchets: write %s: %v\n", ratchetsPath, err)
				return 1
			}
			if changedCount > 0 {
				fmt.Fprintf(stdout, "tightened %s (%d %s updated)\n", filepath.ToSlash(*ratchetsFlag), changedCount, plural(changedCount, "entry", "entries"))
			}
		}
		return 0
	}

	if eval.Tightenable > 0 {
		fmt.Fprintf(stdout, "note: %d ratchet %s can be tightened; run 'go run ./scripts/checkratchets -tighten'\n",
			eval.Tightenable, plural(eval.Tightenable, "entry", "entries"))
	}
	return 0
}

func plural(n int, singular, pluralForm string) string {
	if n == 1 {
		return singular
	}
	return pluralForm
}

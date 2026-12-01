package sysproxy

import "fmt"

// applyPacOther reports that system PAC management is not implemented for this
// platform (Windows, BSD, …). It is never an error: the caller falls back to
// the printed Clash/Surge rules from FormatRules.
func applyPacOther(goos string) (ApplyResult, error) {
	return ApplyResult{
		Unsupported:       true,
		UnsupportedReason: fmt.Sprintf("system PAC management is not supported on %s", goos),
	}, nil
}

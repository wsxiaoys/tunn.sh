package ping

import "tunn.sh/internal/x/link"

func hasCandidateType(cands []link.Candidate, typ string) bool {
	for _, c := range cands {
		if c.Type == typ {
			return true
		}
	}
	return false
}

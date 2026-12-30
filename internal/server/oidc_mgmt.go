package server

import (
	"fmt"
	"maps"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/naming"
	"tunn.sh/internal/store"
)

type oidcRuleJSON struct {
	Name   string            `json:"name"`
	Room   string            `json:"room,omitempty"`
	Issuer string            `json:"issuer"`
	Claims map[string]string `json:"claims,omitempty"`
	Added  time.Time         `json:"added"`
}

type oidcAllowedIssuerJSON struct {
	Issuer         string   `json:"issuer"`
	RequiredClaims []string `json:"required_claims,omitempty"`
	TTL            string   `json:"ttl"`
}

type oidcInfoJSON struct {
	Room           string                  `json:"room"`
	Rules          []oidcRuleJSON          `json:"rules"`
	AllowedIssuers []oidcAllowedIssuerJSON `json:"allowed_issuers"`
}

func toOIDCRuleJSON(r store.OIDCRule, roomID string) oidcRuleJSON {
	var claims map[string]string
	if len(r.Claims) > 0 {
		claims = maps.Clone(r.Claims)
	}
	return oidcRuleJSON{
		Name:   r.Name,
		Room:   roomID,
		Issuer: r.Issuer,
		Claims: claims,
		Added:  r.Added,
	}
}

func toOIDCAllowedIssuerJSON(iss oidcIssuer) oidcAllowedIssuerJSON {
	var req []string
	if len(iss.requiredClaims) > 0 {
		req = append([]string(nil), iss.requiredClaims...)
	}
	return oidcAllowedIssuerJSON{
		Issuer:         iss.issuer,
		RequiredClaims: req,
		TTL:            formatOIDCTTL(iss.ttl),
	}
}

var oidcRmHelp = mgmtHelp{
	usage: "oidc rm <name> [--json]",
	rows:  jsonFlagRows,
}

func (s *Server) oidcAllowedIssuersFooter() []string {
	ext := s.externalOIDCIssuers()
	if len(ext) == 0 {
		return []string{"Configured external OIDC issuers: none (external OIDC enrollment is disabled on this server)."}
	}
	lines := make([]string, 0, len(ext)+1)
	lines = append(lines, "Configured external OIDC issuers:")
	for _, iss := range ext {
		if len(iss.requiredClaims) > 0 {
			lines = append(lines, fmt.Sprintf("  %s (required claims: %s; ttl: %s)",
				iss.issuer, strings.Join(iss.requiredClaims, ", "), formatOIDCTTL(iss.ttl)))
		} else {
			lines = append(lines, fmt.Sprintf("  %s (ttl: %s)", iss.issuer, formatOIDCTTL(iss.ttl)))
		}
	}
	return lines
}

func (s *Server) oidcHelp() mgmtHelp {
	return mgmtHelp{
		usage: "oidc [add|rm|help] [args]",
		rows: [][2]string{
			{"oidc [--json]", "show room OIDC trust rules and configured external issuers"},
			{"oidc add <name> --issuer <url> --claim k=v [--claim ...] [--json]", "add an OIDC trust rule"},
			{"oidc rm <name> [--json]", "remove an OIDC trust rule"},
			{"oidc help", "show this help and configured external issuers"},
		},
		footer: s.oidcAllowedIssuersFooter(),
	}
}

func (s *Server) oidcAddHelp() mgmtHelp {
	return mgmtHelp{
		usage: "oidc add <name> --issuer <url> --claim k=v [--claim ...] [--json]",
		rows: [][2]string{
			{"--issuer <url>", "canonical external OIDC issuer URL (allowlisted on server)"},
			{"--claim k=v", "exact-match JWT claim (repeatable; at least one required)"},
			{"--json", "print result as JSON"},
		},
		footer: s.oidcAllowedIssuersFooter(),
	}
}

func (s *Server) cmdOIDCMgmt(sess ssh.Session, args []string, res store.LookupResult, ok bool) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return s.cmdOIDCInfo(sess, res, ok)
	}
	switch args[0] {
	case "help":
		s.oidcHelp().write(sess, s.Public.SSH())
		return 0
	case "add":
		return s.cmdOIDCAdd(sess, res, ok)
	case "rm":
		return s.cmdOIDCRm(sess, res, ok)
	default:
		return s.mgmtUsageErr(sess, fmt.Sprintf("unknown oidc subcommand %q", args[0]), s.oidcHelp())
	}
}

func (s *Server) cmdOIDCInfo(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, err := parseMgmtArgs(sess.RawCommand(), 1, mgmtSpec{flags: jsonOnlyFlags})
	if err != nil {
		return s.mgmtUsageErr(sess, err.Error(), s.oidcHelp())
	}
	if opts.help {
		s.oidcHelp().write(sess, s.Public.SSH())
		return 0
	}
	if !s.authorizeRoomAdmin(sess, res, ok, "manage OIDC rules") {
		return 1
	}

	ext := s.externalOIDCIssuers()
	if opts.flag("--json") {
		rules := make([]oidcRuleJSON, 0, len(res.Room.OIDC))
		for _, r := range res.Room.OIDC {
			rules = append(rules, toOIDCRuleJSON(r, ""))
		}
		allowed := make([]oidcAllowedIssuerJSON, 0, len(ext))
		for _, iss := range ext {
			allowed = append(allowed, toOIDCAllowedIssuerJSON(iss))
		}
		return writeJSON(sess, oidcInfoJSON{
			Room:           res.Room.ID,
			Rules:          rules,
			AllowedIssuers: allowed,
		})
	}

	fmt.Fprintf(sess, "room %s · OIDC trust rules\n\n", res.Room.ID)
	if len(res.Room.OIDC) == 0 {
		fmt.Fprintln(sess, "  none")
	} else {
		tw := tabwriter.NewWriter(sess, 0, 0, 3, ' ', 0)
		for _, r := range res.Room.OIDC {
			added := "-"
			if !r.Added.IsZero() {
				added = r.Added.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", r.Name, r.Issuer, formatOIDCClaims(r.Claims), added)
		}
		tw.Flush()
	}

	fmt.Fprintln(sess)
	if len(ext) == 0 {
		fmt.Fprintln(sess, "allowed external issuers: none (external OIDC enrollment is disabled on this server)")
		return 0
	}
	fmt.Fprintln(sess, "allowed external issuers:")
	tw := tabwriter.NewWriter(sess, 0, 0, 3, ' ', 0)
	for _, iss := range ext {
		req := "-"
		if len(iss.requiredClaims) > 0 {
			req = "required: " + strings.Join(iss.requiredClaims, ", ")
		}
		fmt.Fprintf(tw, "  %s\t%s\tttl: %s\n", iss.issuer, req, formatOIDCTTL(iss.ttl))
	}
	tw.Flush()
	return 0
}

func formatOIDCClaims(claims map[string]string) string {
	if len(claims) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(claims))
	for k := range claims {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + claims[k]
	}
	return strings.Join(parts, ", ")
}

func (s *Server) cmdOIDCAdd(sess ssh.Session, res store.LookupResult, ok bool) int {
	help := s.oidcAddHelp()
	opts, code, cont := s.parseMgmtSubcmd(sess, "rule name", map[string]mgmtFlagKind{
		"--issuer": flagString,
		"--claim":  flagRepeat,
		"--json":   flagBool,
	}, help)
	if !cont {
		return code
	}
	if !opts.has("--issuer") {
		return s.mgmtUsageErr(sess, "--issuer <url> is required", help)
	}
	rawClaims := opts.strs("--claim")
	if len(rawClaims) == 0 {
		return s.mgmtUsageErr(sess, "at least one --claim k=v is required", help)
	}
	if !s.authorizeRoomAdmin(sess, res, ok, "manage OIDC rules") {
		return 1
	}

	name := opts.arg(0)
	if !naming.ValidName(name) {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrBadName)
		return 1
	}

	ext := s.externalOIDCIssuers()
	if len(ext) == 0 {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: external OIDC issuers are not enabled on this server")
		return 1
	}

	canonIssuer, err := ValidateOIDCIssuer(opts.str("--issuer"))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	iss, exists := s.oidcIssuers[canonIssuer]
	if !exists || !iss.external {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: issuer %q is not an allowed external OIDC issuer (allowed: %s)\n",
			canonIssuer, strings.Join(s.ExternalOIDCIssuers(), ", "))
		return 1
	}

	claims := make(map[string]string, len(rawClaims))
	for _, raw := range rawClaims {
		k, v, hasEq := strings.Cut(raw, "=")
		if !hasEq {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: invalid --claim %q: expected k=v\n", raw)
			return 1
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" || v == "" {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: invalid --claim %q: claim key and value must be non-empty\n", raw)
			return 1
		}
		if strings.ContainsAny(k, " \t\r\n") {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: invalid --claim %q: claim key must not contain whitespace\n", raw)
			return 1
		}
		if isReservedOIDCClaim(k) {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: claim %q is reserved and cannot be used in an OIDC rule\n", k)
			return 1
		}
		if _, dup := claims[k]; dup {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: duplicate --claim key %q\n", k)
			return 1
		}
		claims[k] = v
	}

	rule := store.OIDCRule{
		Name:   name,
		Issuer: iss.issuer,
		Claims: claims,
	}
	if err := ruleMeetsIssuerPolicy(rule, iss); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}

	added, err := s.Mesh.AddOIDCRule(res.Room.ID, rule)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}

	if opts.flag("--json") {
		return writeJSON(sess, toOIDCRuleJSON(added, res.Room.ID))
	}
	fmt.Fprintf(sess, "added OIDC rule %s\n", added.Name)
	return 0
}

func (s *Server) cmdOIDCRm(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, code, cont := s.parseMgmtSubcmd(sess, "rule name", jsonOnlyFlags, oidcRmHelp)
	if !cont {
		return code
	}
	if !s.authorizeRoomAdmin(sess, res, ok, "manage OIDC rules") {
		return 1
	}

	target := opts.arg(0)
	if _, err := s.Mesh.RemoveOIDCRule(res.Room.ID, target); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}

	if opts.flag("--json") {
		return writeJSON(sess, struct {
			Name    string `json:"name"`
			Removed bool   `json:"removed"`
		}{
			Name:    target,
			Removed: true,
		})
	}
	fmt.Fprintf(sess, "removed OIDC rule %s\n", target)
	return 0
}

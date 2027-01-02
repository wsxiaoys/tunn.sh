package workspace

import (
	"strings"

	"tunn.sh/cmd/tunn-app/internal/muxer"
)

// chatSupportedAgents lists coding-agent executable/package names supported by
// tunn-sh-chat.
var chatSupportedAgents = map[string]bool{
	"claude":          true,
	"claude-code":     true,
	"claudecode":      true,
	"codex":           true,
	"codex-cli":       true,
	"agy":             true,
	"antigravity":     true,
	"opencode":        true,
	"open-code":       true,
	"pi":              true,
	"pi-coding-agent": true,
	"gemini":          true,
	"cursor":          true,
	"cursor-agent":    true,
	"copilot":         true,
	"grok":            true,
	"devin":           true,
	"hermes":          true,
	"kimi":            true,
	"omp":             true,
	"omo":             true,
	"muse":            true,
	"gjc":             true,
	"dsh":             true,
}

// tabSupportsChat reports whether tab is currently running a coding agent
// supported by tunn-sh-chat. Plain shells and non-agent tools return false.
func tabSupportsChat(tab muxer.Tab) bool {
	if strings.TrimSpace(tab.App) != "" {
		return true
	}
	if tab.Status != nil {
		return true
	}
	return foregroundSupportsChat(tab.Foreground)
}

func foregroundSupportsChat(fg *muxer.ForegroundProcess) bool {
	if fg == nil {
		return false
	}
	if matchesChatAgentToken(fg.Name) {
		return true
	}
	if len(fg.Argv) == 0 {
		return false
	}
	if matchesChatAgentToken(fg.Argv[0]) {
		return true
	}
	wrapper := chatRuntimeWrapper(fg.Argv[0])
	if wrapper == "" {
		wrapper = chatRuntimeWrapper(fg.Name)
	}
	if wrapper == "" {
		return false
	}
	return matchWrapperArgs(wrapper, fg.Argv[1:])
}

func crossBase(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "-")
	s = strings.TrimRight(s, `/\`)
	if i := strings.LastIndexAny(s, `/\`); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimPrefix(s, "-")
}

func stripChatSuffixes(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	for _, suf := range []string{".exe", ".cmd", ".js", ".mjs", ".cjs"} {
		if strings.HasSuffix(s, suf) {
			return strings.TrimSuffix(s, suf)
		}
	}
	return s
}

func matchesChatAgentToken(raw string) bool {
	return chatSupportedAgents[stripChatSuffixes(crossBase(raw))]
}

func matchesChatWrapperArg(raw string, allowPySuffix bool) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	for _, pref := range []string{"npm:", "jsr:"} {
		if strings.HasPrefix(lower, pref) {
			s = s[len(pref):]
			break
		}
	}
	// Strip package version specifiers such as pkg@latest or @scope/pkg@1.2.3
	// without touching a leading @scope prefix.
	lastSep := strings.LastIndexAny(s, `/\`)
	if at := strings.LastIndexByte(s, '@'); at > 0 && at > lastSep+1 {
		s = s[:at]
	}

	base := stripChatSuffixes(crossBase(s))
	if chatSupportedAgents[base] {
		return true
	}
	if allowPySuffix && strings.HasSuffix(base, ".py") {
		if chatSupportedAgents[strings.TrimSuffix(base, ".py")] {
			return true
		}
	}
	if pkg := nodeModulesPackageName(s); pkg != "" && chatSupportedAgents[pkg] {
		return true
	}
	return false
}

// nodeModulesPackageName extracts the npm package name from a script path
// inside node_modules (e.g., ".../node_modules/@anthropic-ai/claude-code/cli.js"
// -> "claude-code", ".../node_modules/opencode/dist/index.js" -> "opencode").
func nodeModulesPackageName(p string) string {
	norm := strings.ToLower(strings.ReplaceAll(p, `\`, "/"))
	const marker = "/node_modules/"
	var rest string
	if idx := strings.LastIndex(norm, marker); idx >= 0 {
		rest = norm[idx+len(marker):]
	} else if strings.HasPrefix(norm, "node_modules/") {
		rest = norm[len("node_modules/"):]
	} else {
		return ""
	}
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		return ""
	}
	if strings.HasPrefix(parts[0], "@") {
		if len(parts) >= 2 && parts[1] != "" {
			return parts[1]
		}
		return ""
	}
	return parts[0]
}

func chatRuntimeWrapper(raw string) string {
	base := stripChatSuffixes(crossBase(raw))
	switch base {
	case "node", "nodejs":
		return "node"
	case "bun":
		return "bun"
	case "npx":
		return "npx"
	case "bunx":
		return "bunx"
	case "deno":
		return "deno"
	case "python", "python3":
		return "python"
	case "uv":
		return "uv"
	case "uvx":
		return "uvx"
	}
	if strings.HasPrefix(base, "python3.") {
		rest := base[len("python3."):]
		if len(rest) > 0 && isAllDigits(rest) {
			return "python"
		}
	}
	return ""
}

func isAllDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func matchWrapperArgs(wrapper string, args []string) bool {
	switch wrapper {
	case "node":
		return matchNodeArgs(args)
	case "bun":
		return matchBunArgs(args)
	case "npx", "bunx":
		return matchNPXArgs(args)
	case "deno":
		return matchDenoArgs(args)
	case "python":
		return matchPythonArgs(args)
	case "uvx":
		return matchUVExecArgs(args)
	case "uv":
		return matchUVArgs(args)
	default:
		return false
	}
}

func nodeFlagTakesValue(flag string) bool {
	switch flag {
	case "-r", "--require", "--import", "-C", "--conditions",
		"--loader", "--experimental-loader", "--env-file", "--env-file-if-exists",
		"--input-type", "--title", "--redirect-warnings", "--diagnostic-dir":
		return true
	default:
		return false
	}
}

func matchNodeArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "" {
			continue
		}
		if a == "--" {
			return i+1 < len(args) && matchesChatWrapperArg(args[i+1], false)
		}
		if a == "-e" || a == "--eval" || a == "-p" || a == "--print" {
			return false
		}
		if nodeFlagTakesValue(a) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return matchesChatWrapperArg(a, false)
	}
	return false
}

func bunFlagTakesValue(flag string) bool {
	switch flag {
	case "--cwd", "-c", "--config", "--env-file", "-r", "--preload",
		"--conditions", "--define", "--port", "--tsconfig-override":
		return true
	default:
		return false
	}
}

func matchBunArgs(args []string) bool {
	i := 0
	for i < len(args) {
		a := strings.TrimSpace(args[i])
		if a == "" {
			i++
			continue
		}
		if a == "run" || a == "x" {
			i++
			break
		}
		if a == "--" {
			return i+1 < len(args) && matchesChatWrapperArg(args[i+1], false)
		}
		if a == "-e" || a == "--eval" || a == "-p" || a == "--print" {
			return false
		}
		if bunFlagTakesValue(a) {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-") {
			i++
			continue
		}
		return matchesChatWrapperArg(a, false)
	}
	for ; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "" {
			continue
		}
		if a == "--" {
			return i+1 < len(args) && matchesChatWrapperArg(args[i+1], false)
		}
		if bunFlagTakesValue(a) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return matchesChatWrapperArg(a, false)
	}
	return false
}

func matchNPXArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "" {
			continue
		}
		if a == "--" {
			return i+1 < len(args) && matchesChatWrapperArg(args[i+1], false)
		}
		if a == "-c" || a == "--call" {
			return false
		}
		if a == "-p" || a == "--package" {
			if i+1 < len(args) && matchesChatWrapperArg(args[i+1], false) {
				return true
			}
			i++
			continue
		}
		if strings.HasPrefix(a, "--package=") {
			if matchesChatWrapperArg(strings.TrimPrefix(a, "--package="), false) {
				return true
			}
			continue
		}
		if a == "--userconfig" || a == "--cache" || a == "--cwd" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return matchesChatWrapperArg(a, false)
	}
	return false
}

func denoFlagTakesValue(flag string) bool {
	switch flag {
	case "-c", "--config", "--import-map", "--env-file", "--lock",
		"--location", "--seed", "--v8-flags", "--cert":
		return true
	default:
		return false
	}
}

func matchDenoArgs(args []string) bool {
	i := 0
	for i < len(args) {
		a := strings.TrimSpace(args[i])
		if a == "" {
			i++
			continue
		}
		if a == "run" || a == "x" {
			i++
			break
		}
		if denoFlagTakesValue(a) {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-") {
			i++
			continue
		}
		return matchesChatWrapperArg(a, false)
	}
	for ; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "" {
			continue
		}
		if a == "--" {
			return i+1 < len(args) && matchesChatWrapperArg(args[i+1], false)
		}
		if denoFlagTakesValue(a) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return matchesChatWrapperArg(a, false)
	}
	return false
}

func matchPythonArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "" {
			continue
		}
		if a == "-" || a == "-c" {
			return false
		}
		if a == "-m" {
			if i+1 >= len(args) {
				return false
			}
			root, _, _ := strings.Cut(strings.TrimSpace(args[i+1]), ".")
			return matchesChatAgentToken(root)
		}
		if strings.HasPrefix(a, "-m") && len(a) > 2 {
			root, _, _ := strings.Cut(a[2:], ".")
			return matchesChatAgentToken(root)
		}
		if a == "-W" || a == "-X" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return matchesChatWrapperArg(a, true)
	}
	return false
}

func uvFlagTakesValue(flag string) bool {
	switch flag {
	case "--from", "--with", "-w", "--with-editable", "--with-requirements",
		"-p", "--python", "--directory", "--project", "--index-url",
		"--extra-index-url", "--default-index", "--index", "--cache-dir",
		"--config-file", "--env-file":
		return true
	default:
		return false
	}
}

func matchUVArgs(args []string) bool {
	i := 0
	for i < len(args) {
		a := strings.TrimSpace(args[i])
		if a == "" {
			i++
			continue
		}
		if uvFlagTakesValue(a) {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-") {
			i++
			continue
		}
		switch a {
		case "run":
			return matchUVExecArgs(args[i+1:])
		case "tool":
			j := i + 1
			for j < len(args) {
				sub := strings.TrimSpace(args[j])
				if sub == "" {
					j++
					continue
				}
				if uvFlagTakesValue(sub) {
					j += 2
					continue
				}
				if strings.HasPrefix(sub, "-") {
					j++
					continue
				}
				if sub == "run" {
					return matchUVExecArgs(args[j+1:])
				}
				return false
			}
			return false
		default:
			return false
		}
	}
	return false
}

func matchUVExecArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "" {
			continue
		}
		if a == "--" {
			return i+1 < len(args) && matchUVTarget(args[i+1], args[i+2:])
		}
		if a == "--script" {
			return i+1 < len(args) && matchesChatWrapperArg(args[i+1], true)
		}
		if strings.HasPrefix(a, "--script=") {
			return matchesChatWrapperArg(strings.TrimPrefix(a, "--script="), true)
		}
		if uvFlagTakesValue(a) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return matchUVTarget(a, args[i+1:])
	}
	return false
}

func matchUVTarget(target string, rest []string) bool {
	if matchesChatWrapperArg(target, true) {
		return true
	}
	if sub := chatRuntimeWrapper(target); sub != "" && sub != "uv" && sub != "uvx" {
		return matchWrapperArgs(sub, rest)
	}
	return false
}

package node

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"tunn.sh/internal/proto"
)

const (
	notesFileName           = "NOTES.md"
	maxNotesReadBytes       = 8 * 1024
	defaultNotePollInterval = 2 * time.Second
)

// notesPath returns the path to NOTES.md under configDir, or "" when configDir
// is empty (disabled/unset).
func notesPath(configDir string) string {
	if configDir == "" {
		return ""
	}
	return filepath.Join(configDir, notesFileName)
}

type noteStat struct {
	exists  bool
	modTime int64
	size    int64
}

func statNoteFile(path string) noteStat {
	if path == "" {
		return noteStat{}
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return noteStat{}
	}
	return noteStat{
		exists:  true,
		modTime: info.ModTime().UnixNano(),
		size:    info.Size(),
	}
}

// readNoteFromFile reads at most maxNotesReadBytes from path and extracts the
// normalized `description:` value from its YAML frontmatter. Missing files,
// read errors, or files without valid `---` frontmatter return "".
func readNoteFromFile(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf, err := io.ReadAll(io.LimitReader(f, maxNotesReadBytes))
	if err != nil {
		return ""
	}
	return parseNotesDescription(buf)
}

// parseNotesDescription extracts and normalizes the single-line `description:`
// field from YAML frontmatter delimited by `---` on line 1 and a closing `---`
// line. It never returns body text: if valid frontmatter or `description:` is
// absent, it returns "".
func parseNotesDescription(data []byte) string {
	// Strip optional UTF-8 BOM.
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(s, "\n")
	if len(lines) < 2 || strings.TrimRight(lines[0], " \t") != "---" {
		return ""
	}
	closeIdx := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], " \t") == "---" {
			closeIdx = i
			break
		}
	}
	if closeIdx < 0 {
		return ""
	}
	for i := 1; i < closeIdx; i++ {
		after, ok := strings.CutPrefix(lines[i], "description:")
		if !ok {
			continue
		}
		raw := strings.Trim(after, " \t")
		if raw == "" {
			return ""
		}
		if isYAMLBlockIndicator(raw) {
			var parts []string
			for j := i + 1; j < closeIdx; j++ {
				if len(lines[j]) == 0 {
					continue
				}
				if lines[j][0] != ' ' && lines[j][0] != '\t' {
					break
				}
				parts = append(parts, strings.TrimSpace(lines[j]))
			}
			return proto.NormalizeNote(strings.Join(parts, " "))
		}
		val := parseYAMLScalar(raw)
		return proto.NormalizeNote(val)
	}
	return ""
}

func isYAMLBlockIndicator(raw string) bool {
	switch raw {
	case ">", ">-", ">+", "|", "|-", "|+":
		return true
	default:
		return false
	}
}

func parseYAMLScalar(raw string) string {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		if u, err := strconv.Unquote(raw); err == nil {
			return u
		}
		return raw[1 : len(raw)-1]
	}
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		return strings.ReplaceAll(raw[1:len(raw)-1], "''", "'")
	}
	return raw
}

// watchNotes periodically stats path and calls send whenever the normalized
// frontmatter description changes (including "" when cleared or deleted).
// It exits when done is closed.
func watchNotes(path string, initStat noteStat, initNote string, interval time.Duration, send func(string) error, done <-chan struct{}) {
	if path == "" {
		return
	}
	if interval <= 0 {
		interval = defaultNotePollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	lastStat := initStat
	lastNote := initNote
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
		}
		st := statNoteFile(path)
		if st == lastStat {
			continue
		}
		lastStat = st
		note := ""
		if st.exists {
			note = readNoteFromFile(path)
		}
		if note == lastNote {
			continue
		}
		lastNote = note
		if err := send(note); err != nil {
			return
		}
	}
}

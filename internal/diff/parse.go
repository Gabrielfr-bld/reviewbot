package diff

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// ErrMalformed is returned (wrapped) when the input is not a valid unified diff.
var ErrMalformed = errors.New("malformed diff")

var hunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@ ?(.*)$`)

// ParseString parses a unified diff held in a string.
func ParseString(s string) ([]File, error) {
	return Parse(strings.NewReader(s))
}

// Parse reads a unified diff, with or without git extended headers, and
// returns one File per file in the diff.
//
// Hunk bodies are consumed by the line counts in the `@@` header rather than
// by guessing from line prefixes: a removed line whose content is "-- x"
// renders as "--- x" and would otherwise be mistaken for a file header.
func Parse(r io.Reader) ([]File, error) {
	p := parser{}
	br := bufio.NewReader(r)
	for {
		raw, err := br.ReadString('\n')
		if raw != "" {
			p.lineNo++
			line := strings.TrimRight(raw, "\r\n")
			if perr := p.feed(line); perr != nil {
				return nil, perr
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read diff: %w", err)
		}
	}
	return p.finish()
}

type parser struct {
	files  []File
	cur    *File
	hunk   *Hunk
	oldRem int // lines still expected on the old side of the current hunk
	newRem int // lines still expected on the new side of the current hunk
	oldNum int // next old-side line number
	newNum int // next new-side line number
	lineNo int
}

func (p *parser) errf(format string, args ...any) error {
	return fmt.Errorf("%w: line %d: %s", ErrMalformed, p.lineNo, fmt.Sprintf(format, args...))
}

func (p *parser) inHunk() bool { return p.hunk != nil && (p.oldRem > 0 || p.newRem > 0) }

func (p *parser) feed(line string) error {
	if p.inHunk() {
		return p.hunkLine(line)
	}
	p.closeHunk()

	switch {
	case strings.HasPrefix(line, "diff --git "):
		p.startFile()
		p.cur.OldPath, p.cur.NewPath = parseGitHeaderPaths(strings.TrimPrefix(line, "diff --git "))
	case strings.HasPrefix(line, "new file mode"):
		p.ensureFile().Status = AddedFile
	case strings.HasPrefix(line, "deleted file mode"):
		p.ensureFile().Status = DeletedFile
	case strings.HasPrefix(line, "rename from "):
		f := p.ensureFile()
		f.Status = Renamed
		f.OldPath = cleanPath(strings.TrimPrefix(line, "rename from "), false)
	case strings.HasPrefix(line, "rename to "):
		f := p.ensureFile()
		f.Status = Renamed
		f.NewPath = cleanPath(strings.TrimPrefix(line, "rename to "), false)
	case strings.HasPrefix(line, "copy to "):
		f := p.ensureFile()
		f.Status = AddedFile
		f.NewPath = cleanPath(strings.TrimPrefix(line, "copy to "), false)
	case strings.HasPrefix(line, "Binary files ") || line == "GIT binary patch":
		p.ensureFile().IsBinary = true
	case strings.HasPrefix(line, "--- "):
		// A plain (non-git) diff has no "diff --git" line, so "---" starts
		// the next file once the current one already has hunks.
		if p.cur == nil || len(p.cur.Hunks) > 0 {
			p.startFile()
		}
		path := strings.TrimPrefix(line, "--- ")
		if isDevNull(path) {
			p.cur.Status = AddedFile
			p.cur.OldPath = ""
		} else {
			p.cur.OldPath = cleanPath(path, true)
		}
	case strings.HasPrefix(line, "+++ "):
		f := p.ensureFile()
		path := strings.TrimPrefix(line, "+++ ")
		if isDevNull(path) {
			f.Status = DeletedFile
			f.NewPath = ""
		} else {
			f.NewPath = cleanPath(path, true)
		}
	case strings.HasPrefix(line, "@@ "):
		return p.startHunk(line)
	default:
		// index, mode, similarity lines, "\ No newline at end of file" after
		// the last hunk line, and free text before the first file: ignored.
	}
	return nil
}

func (p *parser) hunkLine(line string) error {
	if line == "" {
		// Some tools strip the single space of empty context lines.
		line = " "
	}
	switch line[0] {
	case ' ':
		if p.oldRem == 0 || p.newRem == 0 {
			return p.errf("context line exceeds hunk length")
		}
		p.hunk.Lines = append(p.hunk.Lines, Line{Kind: Context, Content: line[1:], OldNum: p.oldNum, NewNum: p.newNum})
		p.oldNum++
		p.newNum++
		p.oldRem--
		p.newRem--
	case '+':
		if p.newRem == 0 {
			return p.errf("added line exceeds hunk length")
		}
		p.hunk.Lines = append(p.hunk.Lines, Line{Kind: Added, Content: line[1:], NewNum: p.newNum})
		p.newNum++
		p.newRem--
	case '-':
		if p.oldRem == 0 {
			return p.errf("deleted line exceeds hunk length")
		}
		p.hunk.Lines = append(p.hunk.Lines, Line{Kind: Deleted, Content: line[1:], OldNum: p.oldNum})
		p.oldNum++
		p.oldRem--
	case '\\':
		// "\ No newline at end of file" between lines of a hunk.
	default:
		return p.errf("unexpected line in hunk: %q", truncate(line, 40))
	}
	return nil
}

func (p *parser) startHunk(line string) error {
	if p.cur == nil {
		return p.errf("hunk before any file header")
	}
	m := hunkHeader.FindStringSubmatch(line)
	if m == nil {
		return p.errf("invalid hunk header %q", truncate(line, 60))
	}
	h := Hunk{
		OldStart: atoi(m[1]),
		OldLines: atoiDefault(m[2], 1),
		NewStart: atoi(m[3]),
		NewLines: atoiDefault(m[4], 1),
		Section:  strings.TrimSpace(m[5]),
	}
	p.cur.Hunks = append(p.cur.Hunks, h)
	p.hunk = &p.cur.Hunks[len(p.cur.Hunks)-1]
	p.oldRem, p.newRem = h.OldLines, h.NewLines
	p.oldNum, p.newNum = h.OldStart, h.NewStart
	return nil
}

func (p *parser) closeHunk() { p.hunk = nil }

func (p *parser) startFile() {
	p.flushFile()
	p.cur = &File{}
}

func (p *parser) ensureFile() *File {
	if p.cur == nil {
		p.cur = &File{}
	}
	return p.cur
}

func (p *parser) flushFile() {
	if p.cur == nil {
		return
	}
	f := p.cur
	if f.Status == Modified && f.OldPath != "" && f.NewPath != "" && f.OldPath != f.NewPath {
		f.Status = Renamed
	}
	p.files = append(p.files, *f)
	p.cur = nil
	p.hunk = nil
}

func (p *parser) finish() ([]File, error) {
	if p.inHunk() {
		return nil, p.errf("unexpected end of input: hunk is missing %d old and %d new lines", p.oldRem, p.newRem)
	}
	p.flushFile()
	return p.files, nil
}

// parseGitHeaderPaths extracts the paths from "a/old b/new". Paths may contain
// spaces, so for the common unrenamed case it splits the string in half.
func parseGitHeaderPaths(s string) (oldPath, newPath string) {
	if strings.HasPrefix(s, `"`) {
		// Quoted paths (non-ASCII or special characters).
		if oldQ, rest, ok := splitQuoted(s); ok {
			return cleanPath(oldQ, true), cleanPath(strings.TrimSpace(rest), true)
		}
	}
	if n := len(s); n%2 == 1 {
		left, right := s[:n/2], s[n/2+1:]
		if strings.HasPrefix(left, "a/") && strings.HasPrefix(right, "b/") && left[2:] == right[2:] {
			return left[2:], right[2:]
		}
	}
	if i := strings.LastIndex(s, " b/"); i >= 0 {
		return cleanPath(s[:i], true), cleanPath(s[i+1:], true)
	}
	return "", ""
}

func splitQuoted(s string) (first, rest string, ok bool) {
	for i := 1; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == '"' {
			return s[:i+1], s[i+1:], true
		}
	}
	return "", "", false
}

// cleanPath unquotes a path, drops a trailing timestamp and, for paths that
// come from ---/+++ or the git header, the a/ or b/ prefix.
func cleanPath(p string, stripPrefix bool) string {
	if i := strings.IndexByte(p, '\t'); i >= 0 {
		p = p[:i]
	}
	if strings.HasPrefix(p, `"`) {
		if u, err := strconv.Unquote(p); err == nil {
			p = u
		}
	}
	if stripPrefix && (strings.HasPrefix(p, "a/") || strings.HasPrefix(p, "b/")) {
		p = p[2:]
	}
	return p
}

func isDevNull(p string) bool {
	return cleanPath(p, false) == "/dev/null"
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	return atoi(s)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

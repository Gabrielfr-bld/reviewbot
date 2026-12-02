package diff

import (
	"fmt"
	"strings"
)

// Section is the part of one file's diff that goes into a chunk: the whole
// file, a subset of its hunks, or a slice of one oversized hunk.
type Section struct {
	Path   string
	Status FileStatus
	// Part and Parts say which piece of the file this is (1-based); Parts is 1
	// when the file was not split.
	Part, Parts int
	Hunks       []Hunk
}

// Chunk is one unit of work for the LLM. Small files are packed together so
// the fixed per-request overhead (system prompt, rules) is paid fewer times.
type Chunk struct {
	Sections  []Section
	EstTokens int
}

// ChunkOptions controls Split.
type ChunkOptions struct {
	// MaxTokens is the estimated token budget for the rendered diff of one
	// chunk. It excludes the system prompt and the model's answer.
	MaxTokens int
	// PackFiles allows several small files in the same chunk.
	PackFiles bool
}

// EstimateTokens approximates the number of tokens in s without calling a
// tokenizer. Source code averages ~3 to 4 characters per token; dividing by 3
// errs on the side of smaller chunks. It is a variable so tests and providers
// with a real tokenizer can replace it.
var EstimateTokens = func(s string) int {
	return (len(s) + 2) / 3
}

// Split turns parsed files into chunks whose rendered size fits opts.MaxTokens.
// Binary files and files without hunks are skipped. Order is preserved, so
// related files that sit next to each other in the diff tend to share a chunk.
//
// Splitting goes file -> hunk -> lines: a file that does not fit is split
// between hunks, and a single hunk that does not fit is cut into runs of lines
// (each piece gets a recomputed @@ header, so line numbers stay correct).
func Split(files []File, opts ChunkOptions) []Chunk {
	if opts.MaxTokens <= 0 {
		opts.MaxTokens = 8000
	}
	var sections []Section
	for i := range files {
		sections = append(sections, splitFile(&files[i], opts.MaxTokens)...)
	}

	var chunks []Chunk
	var cur Chunk
	for _, s := range sections {
		cost := EstimateTokens(s.Render())
		if len(cur.Sections) > 0 && (!opts.PackFiles || cur.EstTokens+cost > opts.MaxTokens) {
			chunks = append(chunks, cur)
			cur = Chunk{}
		}
		cur.Sections = append(cur.Sections, s)
		cur.EstTokens += cost
	}
	if len(cur.Sections) > 0 {
		chunks = append(chunks, cur)
	}
	return chunks
}

func splitFile(f *File, budget int) []Section {
	if f.IsBinary || len(f.Hunks) == 0 {
		return nil
	}
	base := Section{Path: f.Path(), Status: f.Status}

	// Break oversized hunks into line runs first, then pack hunks greedily.
	var hunks []Hunk
	for _, h := range f.Hunks {
		hunks = append(hunks, splitHunk(base, h, budget)...)
	}

	var out []Section
	cur := base
	for _, h := range hunks {
		candidate := cur
		candidate.Hunks = append(append([]Hunk(nil), cur.Hunks...), h)
		if len(cur.Hunks) > 0 && EstimateTokens(candidate.Render()) > budget {
			out = append(out, cur)
			cur = base
			candidate = base
			candidate.Hunks = []Hunk{h}
		}
		cur = candidate
	}
	out = append(out, cur)
	for i := range out {
		out[i].Part, out[i].Parts = i+1, len(out)
	}
	return out
}

// splitHunk cuts h into consecutive pieces whose rendering fits budget.
func splitHunk(base Section, h Hunk, budget int) []Hunk {
	whole := base
	whole.Hunks = []Hunk{h}
	if EstimateTokens(whole.Render()) <= budget {
		return []Hunk{h}
	}
	overhead := EstimateTokens(base.header() + hunkHeaderLine(h))
	var out []Hunk
	var cur []Line
	size := overhead
	for _, l := range h.Lines {
		cost := EstimateTokens(renderLine(l))
		if len(cur) > 0 && size+cost > budget {
			out = append(out, subHunk(h.Section, cur))
			cur, size = nil, overhead
		}
		cur = append(cur, l)
		size += cost
	}
	if len(cur) > 0 {
		out = append(out, subHunk(h.Section, cur))
	}
	return out
}

// subHunk builds a valid hunk from a run of lines, recomputing its header.
func subHunk(section string, lines []Line) Hunk {
	h := Hunk{Section: section, Lines: lines}
	for _, l := range lines {
		if l.Kind != Added {
			if h.OldStart == 0 {
				h.OldStart = l.OldNum
			}
			h.OldLines++
		}
		if l.Kind != Deleted {
			if h.NewStart == 0 {
				h.NewStart = l.NewNum
			}
			h.NewLines++
		}
	}
	// A run with no lines on one side starts where the next line on that
	// side would be; approximate it with the other side's start.
	if h.OldStart == 0 {
		h.OldStart = h.NewStart
	}
	if h.NewStart == 0 {
		h.NewStart = h.OldStart
	}
	return h
}

// Render formats the section for the LLM. Each line is prefixed with its line
// number in the new file (blank for deleted lines) so the model can cite exact
// lines without doing arithmetic on @@ headers, which LLMs get wrong often.
//
//	### path/to/file.go (modified, part 1/2)
//	@@ -10,3 +10,4 @@ func Foo()
//	  10    ctx := context.Background()
//	  11  + if err != nil {
//	      - return nil
func (s Section) Render() string {
	var b strings.Builder
	b.WriteString(s.header())
	for _, h := range s.Hunks {
		b.WriteString(hunkHeaderLine(h))
		for _, l := range h.Lines {
			b.WriteString(renderLine(l))
		}
	}
	return b.String()
}

// Render formats every section of the chunk.
func (c Chunk) Render() string {
	parts := make([]string, len(c.Sections))
	for i, s := range c.Sections {
		parts[i] = s.Render()
	}
	return strings.Join(parts, "\n")
}

// Paths lists the files in the chunk.
func (c Chunk) Paths() []string {
	out := make([]string, len(c.Sections))
	for i, s := range c.Sections {
		out[i] = s.Path
	}
	return out
}

func (s Section) header() string {
	if s.Parts > 1 {
		return fmt.Sprintf("### %s (%s, part %d/%d)\n", s.Path, s.Status, s.Part, s.Parts)
	}
	return fmt.Sprintf("### %s (%s)\n", s.Path, s.Status)
}

func hunkHeaderLine(h Hunk) string {
	hdr := fmt.Sprintf("@@ -%d,%d +%d,%d @@", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
	if h.Section != "" {
		hdr += " " + h.Section
	}
	return hdr + "\n"
}

func renderLine(l Line) string {
	switch l.Kind {
	case Added:
		return fmt.Sprintf("%5d  + %s\n", l.NewNum, l.Content)
	case Deleted:
		return fmt.Sprintf("%5s  - %s\n", "", l.Content)
	default:
		return fmt.Sprintf("%5d    %s\n", l.NewNum, l.Content)
	}
}

package diff

import (
	"fmt"
	"strings"
	"testing"
)

// countLines makes "tokens" equal to rendered lines so budgets are easy to
// reason about in tests.
func countLines(t *testing.T) {
	t.Helper()
	orig := EstimateTokens
	EstimateTokens = func(s string) int { return strings.Count(s, "\n") }
	t.Cleanup(func() { EstimateTokens = orig })
}

// fileWith builds a modified file with one hunk per entry in hunkSizes, each
// made of n added lines.
func fileWith(path string, hunkSizes ...int) File {
	f := File{OldPath: path, NewPath: path}
	next := 1
	for _, n := range hunkSizes {
		h := Hunk{OldStart: next, OldLines: 0, NewStart: next, NewLines: n}
		for i := 0; i < n; i++ {
			h.Lines = append(h.Lines, Line{Kind: Added, Content: fmt.Sprintf("line %d", next), NewNum: next})
			next++
		}
		f.Hunks = append(f.Hunks, h)
		next += 10
	}
	return f
}

func TestSplit(t *testing.T) {
	// Rendered cost with countLines: 1 (file header) + per hunk 1 (@@) + lines.
	tests := []struct {
		name       string
		files      []File
		opts       ChunkOptions
		wantChunks [][]string // paths per chunk, with part suffix when split
	}{
		{
			name:       "small files packed together",
			files:      []File{fileWith("a", 2), fileWith("b", 2), fileWith("c", 2)}, // 4 each
			opts:       ChunkOptions{MaxTokens: 8, PackFiles: true},
			wantChunks: [][]string{{"a", "b"}, {"c"}},
		},
		{
			name:       "packing disabled gives one chunk per file",
			files:      []File{fileWith("a", 1), fileWith("b", 1)},
			opts:       ChunkOptions{MaxTokens: 100},
			wantChunks: [][]string{{"a"}, {"b"}},
		},
		{
			name:       "file split between hunks",
			files:      []File{fileWith("big", 3, 3, 3)}, // 1 + 3*4 = 13
			opts:       ChunkOptions{MaxTokens: 9, PackFiles: true},
			wantChunks: [][]string{{"big 1/2"}, {"big 2/2"}},
		},
		{
			name:       "oversized hunk split into line runs",
			files:      []File{fileWith("huge", 10)}, // 1 + 1 + 10 = 12
			opts:       ChunkOptions{MaxTokens: 6},   // 2 overhead + 4 lines per piece
			wantChunks: [][]string{{"huge 1/3"}, {"huge 2/3"}, {"huge 3/3"}},
		},
		{
			name: "binary and empty files skipped",
			files: []File{
				{NewPath: "img.png", IsBinary: true},
				{OldPath: "x", NewPath: "y", Status: Renamed},
				fileWith("code.go", 1),
			},
			opts:       ChunkOptions{MaxTokens: 100, PackFiles: true},
			wantChunks: [][]string{{"code.go"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			countLines(t)
			chunks := Split(tt.files, tt.opts)
			var got [][]string
			for _, c := range chunks {
				var names []string
				for _, s := range c.Sections {
					name := s.Path
					if s.Parts > 1 {
						name = fmt.Sprintf("%s %d/%d", s.Path, s.Part, s.Parts)
					}
					names = append(names, name)
				}
				got = append(got, names)
				if c.EstTokens > tt.opts.MaxTokens {
					t.Errorf("chunk %v uses %d tokens, budget %d", names, c.EstTokens, tt.opts.MaxTokens)
				}
			}
			if fmt.Sprint(got) != fmt.Sprint(tt.wantChunks) {
				t.Errorf("chunks = %v, want %v", got, tt.wantChunks)
			}
		})
	}
}

func TestSplitKeepsEveryLine(t *testing.T) {
	countLines(t)
	f := fileWith("huge", 10)
	chunks := Split([]File{f}, ChunkOptions{MaxTokens: 6})
	next := 1
	for _, c := range chunks {
		for _, s := range c.Sections {
			for _, h := range s.Hunks {
				if h.NewStart != h.Lines[0].NewNum || h.NewLines != len(h.Lines) {
					t.Errorf("bad sub-hunk header: +%d,%d for lines starting at %d (n=%d)",
						h.NewStart, h.NewLines, h.Lines[0].NewNum, len(h.Lines))
				}
				for _, l := range h.Lines {
					if l.NewNum != next {
						t.Fatalf("line %d missing or out of order (got %d)", next, l.NewNum)
					}
					next++
				}
			}
		}
	}
	if next != 11 {
		t.Errorf("saw %d lines, want 10", next-1)
	}
}

func TestSubHunkMixedLines(t *testing.T) {
	h := subHunk("func f()", []Line{
		{Kind: Deleted, Content: "a", OldNum: 7},
		{Kind: Context, Content: "b", OldNum: 8, NewNum: 9},
		{Kind: Added, Content: "c", NewNum: 10},
	})
	if h.OldStart != 7 || h.OldLines != 2 || h.NewStart != 9 || h.NewLines != 2 {
		t.Errorf("header = -%d,%d +%d,%d, want -7,2 +9,2", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
	}
}

func TestRender(t *testing.T) {
	files, err := ParseString(d(
		"diff --git a/main.go b/main.go",
		"--- a/main.go",
		"+++ b/main.go",
		"@@ -10,3 +10,3 @@ func main()",
		" \tctx := context.Background()",
		"-\treturn nil",
		"+\treturn err",
		" }",
	))
	if err != nil {
		t.Fatal(err)
	}
	chunks := Split(files, ChunkOptions{MaxTokens: 1000})
	want := "### main.go (modified)\n" +
		"@@ -10,3 +10,3 @@ func main()\n" +
		"   10    \tctx := context.Background()\n" +
		"       - \treturn nil\n" +
		"   11  + \treturn err\n" +
		"   12    }\n"
	if got := chunks[0].Render(); got != want {
		t.Errorf("Render() =\n%s\nwant\n%s", got, want)
	}
	if p := chunks[0].Paths(); len(p) != 1 || p[0] != "main.go" {
		t.Errorf("Paths() = %v", p)
	}
}

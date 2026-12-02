package diff

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// d joins lines with "\n" so whitespace-significant diffs stay readable.
func d(lines ...string) string { return strings.Join(lines, "\n") + "\n" }

func TestParse(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []File
	}{
		{
			name:  "empty input",
			input: "",
			want:  nil,
		},
		{
			name: "simple modification",
			input: d(
				"diff --git a/main.go b/main.go",
				"index 83db48f..bf269f4 100644",
				"--- a/main.go",
				"+++ b/main.go",
				"@@ -1,3 +1,4 @@ package main",
				" import \"fmt\"",
				"-func a() {}",
				"+func a() int { return 1 }",
				"+func b() {}",
				" func c() {}",
			),
			want: []File{{
				OldPath: "main.go", NewPath: "main.go", Status: Modified,
				Hunks: []Hunk{{
					OldStart: 1, OldLines: 3, NewStart: 1, NewLines: 4, Section: "package main",
					Lines: []Line{
						{Kind: Context, Content: `import "fmt"`, OldNum: 1, NewNum: 1},
						{Kind: Deleted, Content: "func a() {}", OldNum: 2},
						{Kind: Added, Content: "func a() int { return 1 }", NewNum: 2},
						{Kind: Added, Content: "func b() {}", NewNum: 3},
						{Kind: Context, Content: "func c() {}", OldNum: 3, NewNum: 4},
					},
				}},
			}},
		},
		{
			name: "new file with omitted counts",
			input: d(
				"diff --git a/a.txt b/a.txt",
				"new file mode 100644",
				"index 0000000..e69de29",
				"--- /dev/null",
				"+++ b/a.txt",
				"@@ -0,0 +1 @@",
				"+hello",
			),
			want: []File{{
				NewPath: "a.txt", Status: AddedFile,
				Hunks: []Hunk{{
					OldStart: 0, OldLines: 0, NewStart: 1, NewLines: 1,
					Lines: []Line{{Kind: Added, Content: "hello", NewNum: 1}},
				}},
			}},
		},
		{
			name: "deleted file",
			input: d(
				"diff --git a/old.txt b/old.txt",
				"deleted file mode 100644",
				"--- a/old.txt",
				"+++ /dev/null",
				"@@ -1,2 +0,0 @@",
				"-x",
				"-y",
			),
			want: []File{{
				OldPath: "old.txt", Status: DeletedFile,
				Hunks: []Hunk{{
					OldStart: 1, OldLines: 2, NewStart: 0, NewLines: 0,
					Lines: []Line{
						{Kind: Deleted, Content: "x", OldNum: 1},
						{Kind: Deleted, Content: "y", OldNum: 2},
					},
				}},
			}},
		},
		{
			name: "pure rename without hunks",
			input: d(
				"diff --git a/old name.go b/new name.go",
				"similarity index 100%",
				"rename from old name.go",
				"rename to new name.go",
			),
			want: []File{{OldPath: "old name.go", NewPath: "new name.go", Status: Renamed}},
		},
		{
			name: "binary file",
			input: d(
				"diff --git a/logo.png b/logo.png",
				"index 1111111..2222222 100644",
				"Binary files a/logo.png and b/logo.png differ",
			),
			want: []File{{OldPath: "logo.png", NewPath: "logo.png", IsBinary: true}},
		},
		{
			name: "no newline at end of file",
			input: d(
				"diff --git a/f b/f",
				"--- a/f",
				"+++ b/f",
				"@@ -1 +1 @@",
				"-a",
				`\ No newline at end of file`,
				"+b",
				`\ No newline at end of file`,
			),
			want: []File{{
				OldPath: "f", NewPath: "f",
				Hunks: []Hunk{{
					OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1,
					Lines: []Line{
						{Kind: Deleted, Content: "a", OldNum: 1},
						{Kind: Added, Content: "b", NewNum: 1},
					},
				}},
			}},
		},
		{
			name: "deleted line that looks like a file header",
			input: d(
				"diff --git a/q.sql b/q.sql",
				"--- a/q.sql",
				"+++ b/q.sql",
				"@@ -1,2 +1,2 @@",
				"--- comment",
				"+++ counter",
				" select 1;",
			),
			want: []File{{
				OldPath: "q.sql", NewPath: "q.sql",
				Hunks: []Hunk{{
					OldStart: 1, OldLines: 2, NewStart: 1, NewLines: 2,
					Lines: []Line{
						{Kind: Deleted, Content: "-- comment", OldNum: 1},
						{Kind: Added, Content: "++ counter", NewNum: 1},
						{Kind: Context, Content: "select 1;", OldNum: 2, NewNum: 2},
					},
				}},
			}},
		},
		{
			name: "multiple hunks, multiple files, stripped empty context line",
			input: d(
				"diff --git a/a.go b/a.go",
				"--- a/a.go",
				"+++ b/a.go",
				"@@ -1,2 +1,2 @@",
				"-x",
				"+y",
				"",
				"@@ -10 +10,2 @@ func f()",
				" z",
				"+w",
				"diff --git a/b.go b/b.go",
				"--- a/b.go",
				"+++ b/b.go",
				"@@ -5 +5 @@",
				"-1",
				"+2",
			),
			want: []File{
				{
					OldPath: "a.go", NewPath: "a.go",
					Hunks: []Hunk{
						{
							OldStart: 1, OldLines: 2, NewStart: 1, NewLines: 2,
							Lines: []Line{
								{Kind: Deleted, Content: "x", OldNum: 1},
								{Kind: Added, Content: "y", NewNum: 1},
								{Kind: Context, Content: "", OldNum: 2, NewNum: 2},
							},
						},
						{
							OldStart: 10, OldLines: 1, NewStart: 10, NewLines: 2, Section: "func f()",
							Lines: []Line{
								{Kind: Context, Content: "z", OldNum: 10, NewNum: 10},
								{Kind: Added, Content: "w", NewNum: 11},
							},
						},
					},
				},
				{
					OldPath: "b.go", NewPath: "b.go",
					Hunks: []Hunk{{
						OldStart: 5, OldLines: 1, NewStart: 5, NewLines: 1,
						Lines: []Line{
							{Kind: Deleted, Content: "1", OldNum: 5},
							{Kind: Added, Content: "2", NewNum: 5},
						},
					}},
				},
			},
		},
		{
			name: "plain diff without git headers, with timestamps",
			input: d(
				"--- a/x.txt\t2026-01-01 00:00:00",
				"+++ b/x.txt\t2026-01-02 00:00:00",
				"@@ -1 +1 @@",
				"-old",
				"+new",
				"--- a/y.txt",
				"+++ b/y.txt",
				"@@ -1 +1 @@",
				"-a",
				"+b",
			),
			want: []File{
				{
					OldPath: "x.txt", NewPath: "x.txt",
					Hunks: []Hunk{{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1, Lines: []Line{
						{Kind: Deleted, Content: "old", OldNum: 1},
						{Kind: Added, Content: "new", NewNum: 1},
					}}},
				},
				{
					OldPath: "y.txt", NewPath: "y.txt",
					Hunks: []Hunk{{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1, Lines: []Line{
						{Kind: Deleted, Content: "a", OldNum: 1},
						{Kind: Added, Content: "b", NewNum: 1},
					}}},
				},
			},
		},
		{
			name: "quoted paths and CRLF",
			input: "diff --git \"a/caf\\303\\251.txt\" \"b/caf\\303\\251.txt\"\r\n" +
				"--- \"a/caf\\303\\251.txt\"\r\n" +
				"+++ \"b/caf\\303\\251.txt\"\r\n" +
				"@@ -1 +1 @@\r\n" +
				"-a\r\n" +
				"+b\r\n",
			want: []File{{
				OldPath: "café.txt", NewPath: "café.txt",
				Hunks: []Hunk{{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1, Lines: []Line{
					{Kind: Deleted, Content: "a", OldNum: 1},
					{Kind: Added, Content: "b", NewNum: 1},
				}}},
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseString(tt.input)
			if err != nil {
				t.Fatalf("ParseString() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ParseString() mismatch\n got: %+v\nwant: %+v", got, tt.want)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"hunk without file", d("@@ -1 +1 @@", "-a", "+b")},
		{"invalid hunk header", d("--- a/f", "+++ b/f", "@@ -x +1 @@")},
		{"truncated hunk", d("--- a/f", "+++ b/f", "@@ -1,3 +1,3 @@", " a")},
		{"garbage inside hunk", d("--- a/f", "+++ b/f", "@@ -1,2 +1,2 @@", " a", "?oops")},
		{"too many added lines", d("--- a/f", "+++ b/f", "@@ -1,2 +1,1 @@", "+a", "+b")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseString(tt.input)
			if !errors.Is(err, ErrMalformed) {
				t.Fatalf("want ErrMalformed, got %v", err)
			}
		})
	}
}

func TestFileHelpers(t *testing.T) {
	files, err := ParseString(d(
		"--- a/f",
		"+++ b/f",
		"@@ -1,3 +1,3 @@",
		" keep",
		"-gone",
		"+new",
		" tail",
	))
	if err != nil {
		t.Fatal(err)
	}
	f := files[0]
	if got, want := f.CommentableLines(), map[int]bool{1: true, 2: true, 3: true}; !reflect.DeepEqual(got, want) {
		t.Errorf("CommentableLines() = %v, want %v", got, want)
	}
	if f.AddedCount() != 1 || f.DeletedCount() != 1 {
		t.Errorf("counts = +%d -%d, want +1 -1", f.AddedCount(), f.DeletedCount())
	}
	if f.Path() != "f" {
		t.Errorf("Path() = %q", f.Path())
	}
}

// Package diff parses unified diffs (as produced by `git diff` and the GitHub
// API) into a structured model and splits them into token-bounded chunks that
// can be sent to an LLM.
package diff

// LineKind says whether a diff line was kept, added or removed.
type LineKind int

const (
	// Context is an unchanged line shown around a change.
	Context LineKind = iota
	// Added is a line present only in the new version.
	Added
	// Deleted is a line present only in the old version.
	Deleted
)

// Line is one line of a hunk. OldNum is 0 for added lines and NewNum is 0 for
// deleted lines.
type Line struct {
	Kind    LineKind
	Content string
	OldNum  int
	NewNum  int
}

// Hunk is one `@@ -a,b +c,d @@` block.
type Hunk struct {
	OldStart, OldLines int
	NewStart, NewLines int
	// Section is the optional text after the second @@ (usually the enclosing
	// function), useful context for the reviewer.
	Section string
	Lines   []Line
}

// FileStatus is the kind of change made to a file.
type FileStatus int

const (
	// Modified means the file exists in both versions.
	Modified FileStatus = iota
	// AddedFile means the file is new.
	AddedFile
	// DeletedFile means the file was removed.
	DeletedFile
	// Renamed means the file moved (possibly with edits).
	Renamed
)

func (s FileStatus) String() string {
	switch s {
	case AddedFile:
		return "added"
	case DeletedFile:
		return "deleted"
	case Renamed:
		return "renamed"
	default:
		return "modified"
	}
}

// File is the diff of a single file.
type File struct {
	OldPath  string
	NewPath  string
	Status   FileStatus
	IsBinary bool
	Hunks    []Hunk
}

// Path is the path a reviewer should refer to: the new path, or the old one
// for deleted files.
func (f *File) Path() string {
	if f.Status == DeletedFile || f.NewPath == "" {
		return f.OldPath
	}
	return f.NewPath
}

// CommentableLines returns the line numbers on the new side of the diff that
// GitHub accepts inline comments on (added and context lines).
func (f *File) CommentableLines() map[int]bool {
	lines := make(map[int]bool)
	for _, h := range f.Hunks {
		for _, l := range h.Lines {
			if l.Kind != Deleted {
				lines[l.NewNum] = true
			}
		}
	}
	return lines
}

// AddedCount and DeletedCount report the number of changed lines.
func (f *File) AddedCount() int   { return f.count(Added) }
func (f *File) DeletedCount() int { return f.count(Deleted) }

func (f *File) count(kind LineKind) int {
	n := 0
	for _, h := range f.Hunks {
		for _, l := range h.Lines {
			if l.Kind == kind {
				n++
			}
		}
	}
	return n
}

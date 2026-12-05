package tools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// skipDirs are never descended into by glob/grep/ls.
var skipDirs = map[string]bool{
	".git": true, "node_modules": true, "__pycache__": true, ".venv": true, ".idea": true,
}

func registerFilesystem(r *Registry) {
	readParams := schema(map[string]any{
		"path":   prop("string", "File path (relative to the project directory or absolute)"),
		"offset": prop("integer", "1-based line number to start reading from (default 1)"),
		"limit":  prop("integer", "Maximum number of lines to return (default 2000)"),
	}, "path")

	r.Register(&Tool{
		Name:        "read_file",
		Description: "Read a text file and return its content with line numbers. Use offset/limit for large files.",
		Parameters:  readParams,
		Run:         runReadFile,
	})
	r.Register(&Tool{
		Name:        "view_file",
		Description: "Alias of read_file: view a file with line numbers (supports offset and limit).",
		Parameters:  readParams,
		Run:         runReadFile,
	})

	r.Register(&Tool{
		Name:        "write_file",
		Description: "Create a new file or completely overwrite an existing one. Parent directories are created automatically. Prefer edit_file for modifying existing files.",
		Parameters: schema(map[string]any{
			"path":    prop("string", "File path to write"),
			"content": prop("string", "Full file content"),
		}, "path", "content"),
		Check: func(a Args, env *Env) Check {
			p := env.abs(a.String("path"))
			old, err := os.ReadFile(p)
			isNew := err != nil
			title := "Create " + env.display(p)
			if !isNew {
				title = "Overwrite " + env.display(p)
			}
			if !env.inside(p) {
				title += "  ⚠ OUTSIDE the project directory"
			}
			return Check{
				NeedsApproval: true,
				Title:         title,
				Preview:       UnifiedDiff(env.display(p), string(old), a.String("content"), isNew),
			}
		},
		Run: func(_ context.Context, a Args, env *Env) (string, error) {
			if a.String("path") == "" {
				return "", errors.New("path is required")
			}
			p := env.abs(a.String("path"))
			content := a.String("content")
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				return "", err
			}
			return fmt.Sprintf("Wrote %d bytes (%d lines) to %s", len(content), len(splitLines(content)), env.display(p)), nil
		},
	})

	r.Register(&Tool{
		Name: "edit_file",
		Description: "Edit a file by replacing an exact string. old_string must match the file exactly " +
			"(including whitespace and indentation) and be unique unless replace_all is true. " +
			"Read the file first so you know the exact text.",
		Parameters: schema(map[string]any{
			"path":        prop("string", "File to edit"),
			"old_string":  prop("string", "Exact text to replace"),
			"new_string":  prop("string", "Replacement text"),
			"replace_all": prop("boolean", "Replace every occurrence (default false)"),
		}, "path", "old_string", "new_string"),
		Check: func(a Args, env *Env) Check {
			p := env.abs(a.String("path"))
			b, err := os.ReadFile(p)
			if err != nil {
				return Check{} // Run will report the error without bothering the user
			}
			updated, _, err := applyEdit(string(b), a.String("old_string"), a.String("new_string"), a.Bool("replace_all"))
			if err != nil {
				return Check{}
			}
			title := "Edit " + env.display(p)
			if !env.inside(p) {
				title += "  ⚠ OUTSIDE the project directory"
			}
			return Check{NeedsApproval: true, Title: title, Preview: UnifiedDiff(env.display(p), string(b), updated, false)}
		},
		Run: func(_ context.Context, a Args, env *Env) (string, error) {
			p := env.abs(a.String("path"))
			b, err := os.ReadFile(p)
			if err != nil {
				return "", err
			}
			updated, n, err := applyEdit(string(b), a.String("old_string"), a.String("new_string"), a.Bool("replace_all"))
			if err != nil {
				return "", err
			}
			mode := os.FileMode(0o644)
			if info, serr := os.Stat(p); serr == nil {
				mode = info.Mode().Perm()
			}
			if err := os.WriteFile(p, []byte(updated), mode); err != nil {
				return "", err
			}
			return fmt.Sprintf("Edited %s (%d replacement(s))", env.display(p), n), nil
		},
	})

	r.Register(&Tool{
		Name:        "glob",
		Description: "Find files by glob pattern, e.g. \"**/*.go\", \"src/**/*.ts\" or \"*.md\". A pattern without \"/\" matches file names anywhere. Newest files first.",
		Parameters: schema(map[string]any{
			"pattern": prop("string", "Glob pattern"),
			"path":    prop("string", "Directory to search in (default: project directory)"),
		}, "pattern"),
		Run: runGlob,
	})

	r.Register(&Tool{
		Name:        "grep",
		Description: "Search file contents with a regular expression (Go RE2 syntax). Returns matches as path:line:text. Binary files and common vendor directories are skipped.",
		Parameters: schema(map[string]any{
			"pattern":     prop("string", "Regular expression to search for"),
			"path":        prop("string", "File or directory to search (default: project directory)"),
			"include":     prop("string", "Only search files matching this glob, e.g. \"*.go\""),
			"ignore_case": prop("boolean", "Case-insensitive search"),
			"max_results": prop("integer", "Maximum matches to return (default 200)"),
		}, "pattern"),
		Run: runGrep,
	})

	r.Register(&Tool{
		Name:        "ls",
		Description: "List a directory. Use depth (1-4) to see nested structure.",
		Parameters: schema(map[string]any{
			"path":  prop("string", "Directory to list (default: project directory)"),
			"depth": prop("integer", "How many levels to show (default 1, max 4)"),
		}),
		Run: runLs,
	})
}

func runReadFile(_ context.Context, a Args, env *Env) (string, error) {
	if a.String("path") == "" {
		return "", errors.New("path is required")
	}
	p := env.abs(a.String("path"))
	info, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory; use the ls tool", env.display(p))
	}
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()

	head := make([]byte, 8000)
	n, _ := f.Read(head)
	if bytes.IndexByte(head[:n], 0) >= 0 {
		return "", fmt.Errorf("%s looks like a binary file (%d bytes)", env.display(p), info.Size())
	}
	if _, err := f.Seek(0, 0); err != nil {
		return "", err
	}

	offset := a.Int("offset", 1)
	if offset < 1 {
		offset = 1
	}
	limit := a.Int("limit", 2000)
	if limit < 1 {
		limit = 2000
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	var sb strings.Builder
	line, shown := 0, 0
	for sc.Scan() {
		line++
		if line < offset || shown >= limit {
			continue
		}
		text := sc.Text()
		if len(text) > 2000 {
			text = text[:2000] + "… [line truncated]"
		}
		fmt.Fprintf(&sb, "%6d\t%s\n", line, text)
		shown++
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	if line == 0 {
		return "(empty file)", nil
	}
	if offset > line {
		return fmt.Sprintf("(file has only %d lines)", line), nil
	}
	if last := offset + shown - 1; last < line {
		fmt.Fprintf(&sb, "\n… %d more lines. Use offset=%d to continue.\n", line-last, last+1)
	}
	return sb.String(), nil
}

func applyEdit(content, oldS, newS string, all bool) (string, int, error) {
	if oldS == "" {
		return "", 0, errors.New("old_string must not be empty (use write_file to create files)")
	}
	if oldS == newS {
		return "", 0, errors.New("old_string and new_string are identical")
	}
	count := strings.Count(content, oldS)
	switch {
	case count == 0:
		return "", 0, errors.New("old_string not found; it must match the file exactly, including whitespace. Re-read the file and try again")
	case count > 1 && !all:
		return "", 0, fmt.Errorf("old_string appears %d times; add surrounding context to make it unique, or set replace_all=true", count)
	}
	if all {
		return strings.ReplaceAll(content, oldS, newS), count, nil
	}
	return strings.Replace(content, oldS, newS, 1), 1, nil
}

// ---- glob ----

type globMatcher struct {
	re       *regexp.Regexp
	baseOnly bool
}

func globToRegex(p string) (*regexp.Regexp, error) {
	p = filepath.ToSlash(p)
	var sb strings.Builder
	sb.WriteString("^")
	braces := 0
	for i := 0; i < len(p); {
		c := p[i]
		switch c {
		case '*':
			if i+1 < len(p) && p[i+1] == '*' {
				if i+2 < len(p) && p[i+2] == '/' {
					sb.WriteString("(?:.*/)?")
					i += 3
					continue
				}
				sb.WriteString(".*")
				i += 2
				continue
			}
			sb.WriteString("[^/]*")
		case '?':
			sb.WriteString("[^/]")
		case '{':
			sb.WriteString("(?:")
			braces++
		case '}':
			if braces > 0 {
				sb.WriteString(")")
				braces--
			} else {
				sb.WriteString(`\}`)
			}
		case ',':
			if braces > 0 {
				sb.WriteString("|")
			} else {
				sb.WriteString(",")
			}
		case '[':
			if j := strings.IndexByte(p[i:], ']'); j > 1 {
				sb.WriteString(p[i : i+j+1])
				i += j + 1
				continue
			}
			sb.WriteString(`\[`)
		default:
			sb.WriteString(regexp.QuoteMeta(string(c)))
		}
		i++
	}
	sb.WriteString("$")
	return regexp.Compile(sb.String())
}

func newGlobMatcher(pattern string) (*globMatcher, error) {
	re, err := globToRegex(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid glob %q: %v", pattern, err)
	}
	return &globMatcher{re: re, baseOnly: !strings.Contains(pattern, "/")}, nil
}

func (g *globMatcher) match(rel string) bool {
	rel = filepath.ToSlash(rel)
	if g.baseOnly {
		return g.re.MatchString(path.Base(rel))
	}
	return g.re.MatchString(rel)
}

func runGlob(ctx context.Context, a Args, env *Env) (string, error) {
	pattern := a.String("pattern")
	if pattern == "" {
		return "", errors.New("pattern is required")
	}
	gm, err := newGlobMatcher(pattern)
	if err != nil {
		return "", err
	}
	root := env.abs(a.String("path"))

	type hit struct {
		path string
		mod  time.Time
	}
	var hits []hit
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if werr != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return nil
		}
		if gm.match(rel) {
			var mod time.Time
			if info, ierr := d.Info(); ierr == nil {
				mod = info.ModTime()
			}
			hits = append(hits, hit{p, mod})
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return "No files matched.", nil
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].mod.After(hits[j].mod) })
	const maxHits = 500
	var sb strings.Builder
	for i, h := range hits {
		if i >= maxHits {
			fmt.Fprintf(&sb, "… and %d more (refine the pattern)\n", len(hits)-maxHits)
			break
		}
		sb.WriteString(env.display(h.path))
		sb.WriteByte('\n')
	}
	return sb.String(), nil
}

// ---- grep ----

func runGrep(ctx context.Context, a Args, env *Env) (string, error) {
	pattern := a.String("pattern")
	if pattern == "" {
		return "", errors.New("pattern is required")
	}
	if a.Bool("ignore_case") {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("invalid regex: %v", err)
	}
	var include *globMatcher
	if inc := a.String("include"); inc != "" {
		if include, err = newGlobMatcher(inc); err != nil {
			return "", err
		}
	}
	maxResults := a.Int("max_results", 200)
	if maxResults < 1 {
		maxResults = 200
	}

	root := env.abs(a.String("path"))
	info, err := os.Stat(root)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	matches := 0
	truncated := false

	searchFile := func(p string) {
		f, err := os.Open(p)
		if err != nil {
			return
		}
		defer f.Close()
		head := make([]byte, 512)
		n, _ := f.Read(head)
		if bytes.IndexByte(head[:n], 0) >= 0 {
			return
		}
		if _, err := f.Seek(0, 0); err != nil {
			return
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
		disp := env.display(p)
		for ln := 1; sc.Scan(); ln++ {
			text := sc.Text()
			if re.MatchString(text) {
				if len(text) > 300 {
					text = text[:300] + "…"
				}
				fmt.Fprintf(&sb, "%s:%d:%s\n", disp, ln, text)
				matches++
				if matches >= maxResults {
					truncated = true
					return
				}
			}
		}
	}

	if !info.IsDir() {
		searchFile(root)
	} else {
		walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if werr != nil {
				return nil
			}
			if d.IsDir() {
				if p != root && skipDirs[d.Name()] {
					return filepath.SkipDir
				}
				return nil
			}
			if include != nil {
				rel, _ := filepath.Rel(root, p)
				if !include.match(rel) {
					return nil
				}
			}
			if fi, ierr := d.Info(); ierr != nil || fi.Size() > 2*1024*1024 || !fi.Mode().IsRegular() {
				return nil
			}
			searchFile(p)
			if truncated {
				return fs.SkipAll
			}
			return nil
		})
		if walkErr != nil {
			return "", walkErr
		}
	}

	if matches == 0 {
		return "No matches found.", nil
	}
	if truncated {
		fmt.Fprintf(&sb, "… results truncated at %d matches; narrow the pattern or path.\n", maxResults)
	}
	return sb.String(), nil
}

// ---- ls ----

func runLs(ctx context.Context, a Args, env *Env) (string, error) {
	root := env.abs(a.String("path"))
	info, err := os.Stat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", env.display(root))
	}
	depth := a.Int("depth", 1)
	if depth < 1 {
		depth = 1
	}
	if depth > 4 {
		depth = 4
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%s/\n", env.display(root))
	count := 0
	const maxEntries = 500
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if werr != nil || p == root {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		level := strings.Count(rel, string(filepath.Separator)) + 1
		indent := strings.Repeat("  ", level)
		if d.IsDir() {
			fmt.Fprintf(&sb, "%s%s/\n", indent, d.Name())
		} else if fi, ierr := d.Info(); ierr == nil {
			fmt.Fprintf(&sb, "%s%s  (%s)\n", indent, d.Name(), humanSize(fi.Size()))
		} else {
			fmt.Fprintf(&sb, "%s%s\n", indent, d.Name())
		}
		count++
		if count >= maxEntries {
			fmt.Fprintf(&sb, "… listing truncated at %d entries\n", maxEntries)
			return fs.SkipAll
		}
		if d.IsDir() && (skipDirs[d.Name()] || level >= depth) {
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if count == 0 {
		sb.WriteString("  (empty directory)\n")
	}
	return sb.String(), nil
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

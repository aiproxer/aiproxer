package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

type (
	stagedFile struct{ old, path string }
	lineRange  struct{ first, last int }
)

var hunkHeader = regexp.MustCompile(`(?m)^@@ -[0-9]+(?:,[0-9]+)? \+([0-9]+)(?:,([0-9]+))? @@`)

func gitOutput(root string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	for _, env := range os.Environ() {
		if !strings.HasPrefix(env, "GIT_DIFF_OPTS=") {
			cmd.Env = append(cmd.Env, env)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %q: %w", args, err)
	}
	return out, nil
}

func stagedAdvisory(root string, out io.Writer) error {
	data, err := gitOutput(root, "diff", "--cached", "--name-status", "-z", "--find-renames", "--diff-filter=ACMR", "--", "*.go")
	if err != nil {
		return err
	}
	fields := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	var files []stagedFile
	for i := 0; i < len(fields) && fields[i] != ""; {
		status := fields[i]
		i++
		if i >= len(fields) {
			return fmt.Errorf("malformed staged file list")
		}
		old := fields[i]
		i++
		name := old
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			if i >= len(fields) {
				return fmt.Errorf("malformed staged rename")
			}
			name = fields[i]
			i++
		}
		if strings.HasSuffix(name, ".go") && !vendorPath(name) {
			files = append(files, stagedFile{old, name})
		}
	}
	total, shown := 0, 0
	var failures []error
	for _, file := range files {
		paths := []string{":(literal)" + file.path}
		if file.old != file.path {
			paths = append(paths, ":(literal)"+file.old)
		}
		args := []string{"diff", "--cached", "--no-ext-diff", "--no-textconv", "--no-color", "--text", "--inter-hunk-context=0", "--find-renames", "--unified=0", "--"}
		args = append(args, paths...)
		patch, err := gitOutput(root, args...)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		var ranges []lineRange
		for _, match := range hunkHeader.FindAllSubmatch(patch, -1) {
			first, err := strconv.Atoi(string(match[1]))
			if err != nil {
				return err
			}
			count := 1
			if len(match[2]) > 0 {
				count, err = strconv.Atoi(string(match[2]))
				if err != nil {
					return err
				}
			}
			if count > 0 {
				ranges = append(ranges, lineRange{first, first + count - 1})
			}
		}
		if len(ranges) == 0 {
			continue
		}
		src, err := gitOutput(root, "show", ":0:"+file.path)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, strconv.QuoteToASCII(file.path), src, parser.ParseComments|parser.AllErrors)
		if err != nil {
			failures = append(failures, fmt.Errorf("parse staged %q: %w", file.path, err))
			continue
		}
		if ast.IsGenerated(f) {
			continue
		}
		for _, c := range f.Comments {
			start, end := fset.PositionFor(c.Pos(), false).Line, fset.PositionFor(c.End(), false).Line
			changed := false
			for _, r := range ranges {
				if start <= r.last && end >= r.first {
					changed = true
					break
				}
			}
			if !changed {
				continue
			}
			total++
			if shown >= 50 {
				continue
			}
			var texts []string
			for _, comment := range c.List {
				texts = append(texts, comment.Text)
			}
			inTest := false
			if strings.HasSuffix(file.path, "_test.go") {
				for _, d := range f.Decls {
					fn, ok := d.(*ast.FuncDecl)
					if ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") && fn.Pos() <= c.Pos() && c.End() <= fn.End() {
						inTest = true
						break
					}
				}
			}
			hints := classify(strings.Join(texts, "\n"), "", inTest)
			categories := make([]string, 0, len(hints))
			for _, hint := range hints {
				categories = append(categories, hint.Category)
			}
			if shown == 0 {
				if _, err := fmt.Fprintln(out, "Comment advisory (staged changes only; hints need judgment):"); err != nil {
					return err
				}
			}
			quotedPath := strconv.QuoteToASCII(file.path)
			if _, err := fmt.Fprintf(out, "  %s:%d [%s]\n", quotedPath[1:len(quotedPath)-1], start, strings.Join(categories, ", ")); err != nil {
				return err
			}
			shown++
		}
	}
	if total > shown {
		if _, err := fmt.Fprintf(out, "  ... %d more comment groups omitted\n", total-shown); err != nil {
			return err
		}
	}
	return errors.Join(failures...)
}

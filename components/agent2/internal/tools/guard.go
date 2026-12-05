package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Guard vets the absolute path a write tool is about to change; a non-nil
// error rejects the write (the error text goes to the model).
type Guard func(abs string) error

// Check runs the guard; a nil Guard allows everything.
func (g Guard) Check(abs string) error {
	if g == nil {
		return nil
	}
	return g(abs)
}

// AllowFiles allows writes to exactly these files.
func AllowFiles(files ...string) Guard {
	return allow(files, nil, "only these files may be written: "+strings.Join(files, ", "))
}

// AllowUnder allows writes anywhere below (or at) these directories.
func AllowUnder(dirs ...string) Guard {
	return allow(nil, dirs, "files may only be written under: "+strings.Join(dirs, ", "))
}

// AnyOf allows a write that any of the guards allows; the first guard's
// error is reported otherwise.
func AnyOf(guards ...Guard) Guard {
	return func(abs string) error {
		var first error
		for _, g := range guards {
			err := g.Check(abs)
			if err == nil {
				return nil
			}
			if first == nil {
				first = err
			}
		}
		if first == nil {
			return fmt.Errorf("writing %s is not allowed", abs)
		}
		return first
	}
}

// allow compares canonical paths (symlinks of existing ancestors resolved),
// so a symlink inside an allowed directory can't redirect a write outside.
func allow(files, dirs []string, why string) Guard {
	return func(abs string) error {
		p := canonical(abs)
		for _, f := range files {
			if f != "" && p == canonical(f) {
				return nil
			}
		}
		for _, d := range dirs {
			if d == "" {
				continue
			}
			c := canonical(d)
			if p == c || strings.HasPrefix(p, strings.TrimSuffix(c, string(filepath.Separator))+string(filepath.Separator)) {
				return nil
			}
		}
		return fmt.Errorf("permission denied: your role may not write %s (%s)", abs, why)
	}
}

// canonical returns the cleaned absolute path with the symlinks of its
// longest existing prefix resolved.
func canonical(p string) string {
	p, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	rest := ""
	cur := p
	for {
		if _, err := os.Lstat(cur); err == nil {
			if r, err := filepath.EvalSymlinks(cur); err == nil {
				return filepath.Join(r, rest)
			}
			return filepath.Join(cur, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

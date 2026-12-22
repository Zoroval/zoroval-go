package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	keyVar = "ZOROVAL_INGEST_KEY"
	urlVar = "ZOROVAL_INGEST_URL"
	marker = "# Added by `zoroval login`. Remove with `zoroval logout`."
)

func git(dir string, args ...string) (string, bool) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err == nil
}

func gitRoot(dir string) string {
	out, _ := git(dir, "rev-parse", "--show-toplevel")
	return out
}

func isTracked(path, repo string) bool {
	_, ok := git(repo, "ls-files", "--error-unmatch", "--", path)
	return ok
}

func isIgnored(path, repo string) bool {
	_, ok := git(repo, "check-ignore", "-q", "--", path)
	return ok
}

// checkEnvFile says why the key must not go into path, or nil. The file has to be a regular file inside
// the project that git ignores.
func checkEnvFile(path, root string, allowNoGit bool) error {
	name := filepath.Base(path)
	root, err := realPath(root)
	if err != nil {
		return fmt.Errorf("folder %s does not exist", root)
	}
	parent, err := realPath(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("folder %s does not exist", filepath.Dir(path))
	}
	if rel, err := filepath.Rel(root, parent); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%s is outside the project folder %s", path, root)
	}
	target := filepath.Join(parent, name)
	info, err := os.Lstat(target)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return fmt.Errorf("%s cannot be read", name)
	case info.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%s is a symlink; write the key to a regular file", name)
	case !info.Mode().IsRegular():
		return fmt.Errorf("%s is not a regular file", name)
	}
	repo := gitRoot(parent)
	switch {
	case repo == "" && allowNoGit:
		return nil
	case repo == "":
		return errors.New("not inside a git repository, so the file cannot be shown to be git-ignored; " +
			"use --allow-no-git if this folder is never committed")
	case isTracked(target, repo):
		return fmt.Errorf("%s is tracked by git; a key must never be committed", name)
	case !isIgnored(target, repo):
		return fmt.Errorf("%s is not git-ignored; add it to .gitignore first", name)
	}
	return nil
}

func realPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return abs, err
	}
	return real, nil
}

// assignment splits a line of an env file. ok is false for comments and blank lines.
func assignment(line string) (name, value string, ok bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}
	name, value, ok = strings.Cut(line, "=")
	name = strings.TrimSpace(name)
	if rest, found := strings.CutPrefix(name, "export "); found {
		name = strings.TrimSpace(rest)
	}
	return name, strings.TrimSpace(value), ok && name != ""
}

func isManaged(line string) (string, bool) {
	name, _, ok := assignment(line)
	return name, ok && (name == keyVar || name == urlVar)
}

// envNames returns the variable names in an env file, never the values.
func envNames(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	names := []string{}
	for _, line := range strings.Split(string(data), "\n") {
		if name, _, ok := assignment(line); ok {
			names = append(names, name)
		}
	}
	return names, err
}

// envValue reads one value for this program to use. Callers must never print a key.
func envValue(path, name string) string {
	data, _ := os.ReadFile(path)
	for _, line := range strings.Split(string(data), "\n") {
		if n, value, ok := assignment(line); ok && n == name {
			if len(value) >= 2 && value[0] == value[len(value)-1] && (value[0] == '"' || value[0] == '\'') {
				value = value[1 : len(value)-1]
			}
			return value
		}
	}
	return ""
}

// writeAtomic replaces a file in one step, with mode 600, so nobody reads half a file.
func writeAtomic(path, text string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".zoroval-tmp-*") // mode 600
	if err != nil {
		return err
	}
	_, err = tmp.WriteString(text)
	err = errors.Join(err, tmp.Sync(), tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// writeKey puts the key at the end of the file, in place of any earlier one. Other lines stay as they are.
func writeKey(path, key, ingestURL string) error {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var out strings.Builder
	for _, line := range strings.SplitAfter(string(data), "\n") {
		if _, managed := isManaged(line); !managed && strings.TrimSpace(line) != marker {
			out.WriteString(line)
		}
	}
	if s := out.String(); s != "" && !strings.HasSuffix(s, "\n") {
		out.WriteString("\n")
	}
	out.WriteString(marker + "\n" + keyVar + "=" + key + "\n")
	if ingestURL != "" {
		out.WriteString(urlVar + "=" + ingestURL + "\n")
	}
	return writeAtomic(path, out.String())
}

// removeKey takes out the marker line and the Zoroval lines right below it, and deletes the file when
// nothing else is in it. left names the Zoroval lines that login did not write.
func removeKey(path string) (removed, left []string, err error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var out strings.Builder
	ours, changed := false, false
	for _, line := range strings.SplitAfter(string(data), "\n") {
		name, managed := isManaged(line)
		switch {
		case strings.TrimSpace(line) == marker:
			ours, changed = true, true
			continue
		case managed && ours:
			removed = append(removed, name)
			continue
		case managed:
			left = append(left, name)
		}
		ours = false
		out.WriteString(line)
	}
	switch {
	case !changed:
		return nil, left, nil
	case strings.TrimSpace(out.String()) == "":
		return removed, left, os.Remove(path)
	}
	return removed, left, writeAtomic(path, out.String())
}

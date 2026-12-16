package importer

import (
	"fmt"
	"os"
	"os/exec"
	"path"
	"strings"
)

// Import commit metadata is carried in the commit message as a fenced block.
// The begin/end markers must match as exact, full lines (note the three spaces
// in the end marker). Between them is YAML recording the package identity, the
// imported version, and the auto-update source.
const (
	importMetaBegin = "---BEGIN PKG IMPORT METADATA---"
	importMetaEnd   = "---END   PKG IMPORT METADATA---"
)

// importCommit is a validated upstream import commit for a package: its commit
// hash and the version recorded in its metadata block.
type importCommit struct {
	Hash    string
	Version string
}

// isGitRepo reports whether root is inside a git working tree.
func isGitRepo(root string) bool {
	cmd := exec.Command("git", "-C", root, "rev-parse", "--is-inside-work-tree")
	return cmd.Run() == nil
}

// formatImportMessage builds the commit message for an import: a human subject
// line followed by the fenced metadata block.
func formatImportMessage(pkg, version, autoUpdate string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "import %s %s from debian\n\n", pkg, version)
	b.WriteString(importMetaBegin + "\n")
	fmt.Fprintf(&b, "pkg: %s\n", pkg)
	fmt.Fprintf(&b, "version: %s\n", version)
	fmt.Fprintf(&b, "auto_update: %s\n", autoUpdate)
	b.WriteString(importMetaEnd + "\n")
	return b.String()
}

// parseImportMetadata extracts the metadata key/value pairs from a commit
// message. ok is false when the message is not an import commit (no exact begin
// marker). A begin marker without a matching exact end marker is an error.
func parseImportMetadata(msg string) (fields map[string]string, ok bool, err error) {
	lines := strings.Split(msg, "\n")
	begin := -1
	for i, line := range lines {
		if line == importMetaBegin {
			begin = i
			break
		}
	}
	if begin < 0 {
		return nil, false, nil
	}

	end := -1
	for i := begin + 1; i < len(lines); i++ {
		if lines[i] == importMetaEnd {
			end = i
			break
		}
	}
	if end < 0 {
		return nil, false, fmt.Errorf("import metadata begin marker without a matching %q end marker", importMetaEnd)
	}

	fields = make(map[string]string)
	for _, line := range lines[begin+1 : end] {
		if strings.TrimSpace(line) == "" {
			continue
		}
		key, val, found := strings.Cut(line, ":")
		if !found {
			return nil, false, fmt.Errorf("malformed import metadata line %q", line)
		}
		fields[strings.TrimSpace(key)] = strings.TrimSpace(val)
	}
	return fields, true, nil
}

// findPreviousImport returns the most recent valid import commit for pkg
// reachable from HEAD, or nil when the package has never been imported. The
// scan matches the exact metadata begin marker in each commit touching
// pkgs/<pkg>, newest first; the first match is the previous import. A match
// that fails validateImportCommit is a hard error (corrupt lineage), not a
// reason to fall through to an older commit.
func findPreviousImport(root, subDir, pkg string) (*importCommit, error) {
	// An unborn branch (no commit yet) trivially has no prior import, and
	// git log would error on it.
	if exec.Command("git", "-C", root, "rev-parse", "--verify", "-q", "HEAD").Run() != nil {
		return nil, nil
	}

	// --full-history disables history simplification: when a merge brings the
	// import onto a side branch whose <subDir>/<pkg> tree matches the first
	// parent, default path-filtered git log follows only the first parent and
	// prunes the side holding the import, hiding it from the walk. --topo-order
	// keeps the output strictly newest-ancestor-first so the first marker match
	// is the most recent import.
	pkgPath := path.Join(subDir, pkg)
	out, err := exec.Command("git", "-C", root, "log", "--full-history", "--topo-order", "--format=%H", "--", pkgPath).Output()
	if err != nil {
		return nil, fmt.Errorf("listing history for %s: %w", pkgPath, err)
	}

	for _, hash := range strings.Fields(string(out)) {
		msg, err := commitMessage(root, hash)
		if err != nil {
			return nil, err
		}
		fields, ok, err := parseImportMetadata(msg)
		if err != nil {
			return nil, fmt.Errorf("import commit %s: %w", hash, err)
		}
		if !ok {
			continue
		}
		if err := validateImportCommit(root, hash, subDir, pkg); err != nil {
			return nil, fmt.Errorf("import commit %s for %s is invalid: %w", hash, pkg, err)
		}
		return &importCommit{Hash: hash, Version: fields["version"]}, nil
	}
	return nil, nil
}

// PkgMetadata is one package's most-recent import, as recorded in the metadata
// block of its import commit: the commit hash plus the recorded fields. The
// struct tags fix the key order and names of the serialized form.
type PkgMetadata struct {
	Commit     string `yaml:"commit" json:"commit"`
	Pkg        string `yaml:"pkg" json:"pkg"`
	Version    string `yaml:"version" json:"version"`
	AutoUpdate string `yaml:"auto_update" json:"auto_update"`
}

// CollectPkgMetadata returns the most-recent import commit for each package that
// currently has a directory under pkgs/ in the working tree. It asks git for the
// import commits — those carrying the metadata begin marker — in topological
// order (every commit before any of its ancestors) and takes the first one seen
// for each package, so that commit is the package's newest import and anything
// behind it is an older version of the same lineage. A package whose pkgs/
// directory is absent is filtered out even when its lineage is still reachable,
// so a removed package drops out as soon as its directory is gone. Entries are
// returned in the order first discovered. An unborn branch yields no entries.
func CollectPkgMetadata(root string) ([]PkgMetadata, error) {
	if exec.Command("git", "-C", root, "rev-parse", "--verify", "-q", "HEAD").Run() != nil {
		// No commit yet: nothing to collect.
		return nil, nil
	}

	present, err := presentPackages(root)
	if err != nil {
		return nil, err
	}

	// Select only import commits — those whose message carries the begin marker —
	// and emit one record per commit: the hash, a NUL, then the raw commit body.
	// Records are separated by a record-separator byte so bodies containing blank
	// lines parse unambiguously. Topological order (every commit before its
	// ancestors) is preserved among the selected commits, so the first commit seen
	// for a package is its newest import.
	out, err := exec.Command("git", "-C", root, "rev-list", "--topo-order", "--no-commit-header",
		"--grep="+importMetaBegin, "-F", "--format=%H%x00%B%x1e", "HEAD").Output()
	if err != nil {
		return nil, fmt.Errorf("listing history: %w", err)
	}

	seen := map[string]bool{}
	var result []PkgMetadata
	for _, record := range strings.Split(string(out), "\x1e") {
		record = strings.Trim(record, "\n")
		if record == "" {
			continue
		}
		hash, msg, found := strings.Cut(record, "\x00")
		if !found {
			return nil, fmt.Errorf("malformed commit record %q", record)
		}
		fields, ok, err := parseImportMetadata(msg)
		if err != nil {
			return nil, fmt.Errorf("import commit %s: %w", hash, err)
		}
		if !ok {
			// The begin marker matched as a substring of a longer line rather than
			// as a full marker line; not an import commit.
			continue
		}
		pkg := fields["pkg"]
		if !present[pkg] || seen[pkg] {
			continue
		}
		seen[pkg] = true
		result = append(result, PkgMetadata{
			Commit:     hash,
			Pkg:        pkg,
			Version:    fields["version"],
			AutoUpdate: fields["auto_update"],
		})
	}
	return result, nil
}

// presentPackages is the set of package names that currently have a directory
// under pkgs/ in the working tree, including uncommitted additions and removals.
// A missing pkgs/ directory is an empty set, not an error.
func presentPackages(root string) (map[string]bool, error) {
	entries, err := os.ReadDir(path.Join(root, "pkgs"))
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]bool{}, nil
		}
		return nil, fmt.Errorf("reading pkgs directory: %w", err)
	}
	present := make(map[string]bool, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			present[e.Name()] = true
		}
	}
	return present, nil
}

// validateImportCommit sanity-checks that commit is a well-formed import for
// pkg under subDir: its message carries both exact markers, and its tree
// contains nothing outside <subDir>/<pkg>/. The structure inside is not checked.
func validateImportCommit(root, commit, subDir, pkg string) error {
	msg, err := commitMessage(root, commit)
	if err != nil {
		return err
	}
	if !hasExactLine(msg, importMetaBegin) {
		return fmt.Errorf("missing %q marker", importMetaBegin)
	}
	if !hasExactLine(msg, importMetaEnd) {
		return fmt.Errorf("missing %q marker", importMetaEnd)
	}

	out, err := exec.Command("git", "-C", root, "ls-tree", "-r", "-z", "--name-only", commit).Output()
	if err != nil {
		return fmt.Errorf("listing tree: %w", err)
	}
	prefix := path.Join(subDir, pkg) + "/"
	// -z: NUL-separated, unquoted names (without it git C-quotes any path with
	// a backslash, quote or control character, which then fails the prefix test).
	for _, p := range strings.Split(string(out), "\x00") {
		if p == "" {
			continue
		}
		if !strings.HasPrefix(p, prefix) {
			return fmt.Errorf("tree contains %q outside %s", p, prefix)
		}
	}
	return nil
}

// hasExactLine reports whether msg contains line as a full line (not as a
// substring of a longer line).
func hasExactLine(msg, line string) bool {
	for _, l := range strings.Split(msg, "\n") {
		if l == line {
			return true
		}
	}
	return false
}

// commitMessage returns the full commit message (subject + body) for a commit.
func commitMessage(root, commit string) (string, error) {
	out, err := exec.Command("git", "-C", root, "log", "-1", "--format=%B", commit).Output()
	if err != nil {
		return "", fmt.Errorf("reading commit %s: %w", commit, err)
	}
	return string(out), nil
}

// commitImportTree builds an import commit for pkg from the self-contained
// contentDir (which becomes the <subDir>/<pkg>/ subtree) and returns its hash.
// The commit is constructed entirely through plumbing against a throwaway
// index, so neither the real index, the working tree, nor any branch is
// touched. parent is the previous import commit, or empty for a first (orphan)
// import.
func commitImportTree(root, subDir, contentDir, pkg, message, parent string) (string, error) {
	idx, err := os.CreateTemp("", "glbx-import-index-*")
	if err != nil {
		return "", fmt.Errorf("creating temp index: %w", err)
	}
	indexPath := idx.Name()
	idx.Close()
	// git refuses to read a zero-byte index file; let git create it fresh.
	os.Remove(indexPath)
	defer os.Remove(indexPath)

	git := func(args ...string) (string, error) {
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+indexPath)
		out, err := cmd.Output()
		if err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, exitErr.Stderr)
			}
			return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
		return strings.TrimSpace(string(out)), nil
	}

	// Stage contentDir into the throwaway index and capture it as a subtree.
	addCmd := exec.Command("git", "-C", root, "add", "-A")
	addCmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+indexPath, "GIT_WORK_TREE="+contentDir)
	if out, err := addCmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("staging import content: %w: %s", err, out)
	}
	subtree, err := git("write-tree")
	if err != nil {
		return "", err
	}

	// Re-read that subtree under <subDir>/<pkg>/ into a fresh index, giving a
	// top-level tree whose only content is the package directory.
	if err := os.Remove(indexPath); err != nil {
		return "", fmt.Errorf("resetting temp index: %w", err)
	}
	if _, err := git("read-tree", "--prefix="+path.Join(subDir, pkg)+"/", subtree); err != nil {
		return "", err
	}
	topTree, err := git("write-tree")
	if err != nil {
		return "", err
	}

	args := []string{"commit-tree", topTree, "-m", message}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	return git(args...)
}

// pathInHEAD reports whether path (relative to the repository root) exists in
// the tree of HEAD's commit. An unborn branch has no tree, so nothing exists.
func pathInHEAD(root, p string) bool {
	return exec.Command("git", "-C", root, "cat-file", "-e", "HEAD:"+p).Run() == nil
}

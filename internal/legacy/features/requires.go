package features

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Phase names a legacy build phase. Each phase stages only the builder-contract
// files it consumes plus whatever builder.requires asks for.
type Phase string

const (
	// Configure is the rootfs phase: exec.early … exec.post, file.include …
	Configure Phase = "configure"
	// Image is the disk phase: fstab, image/convert scripts, requirements.mod.
	Image Phase = "image"
)

// contractPatterns are the per-feature builder-contract names each phase
// stages, as globs relative to the feature directory. A matched directory
// carries its whole subtree.
var contractPatterns = map[Phase][]string{
	Configure: {"exec.early", "file.include", "file.include.stat", "exec.config", "exec.late", "file.exclude", "exec.post"},
	Image:     {"fstab", "fstab.mod", "image", "image.*", "convert.*", "requirements.mod"},
}

// RequiresFile is the optional per-feature file naming files the feature's own
// scripts read beyond the builder contract. The old builder ignores it.
const RequiresFile = "builder.requires"

// Requires is a parsed builder.requires: per phase, a list of
// "<placeholder>/<glob>" patterns.
type Requires map[Phase][]string

const (
	phSelf     = "{self}"
	phIncluded = "{included_features}"
	phAll      = "{all_features}"
)

// LoadRequires reads <feature>/builder.requires, returning nil when absent.
// Unknown phases, unknown placeholders and escaping globs are errors.
func (t *Tree) LoadRequires(feature string) (Requires, error) {
	p := filepath.Join(t.Path(feature), RequiresFile)
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var raw map[string][]string
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("%s/%s: %w", feature, RequiresFile, err)
	}
	req := Requires{}
	for k, pats := range raw {
		ph := Phase(k)
		if _, ok := contractPatterns[ph]; !ok {
			return nil, fmt.Errorf("%s/%s: unknown phase %q (want configure or image)", feature, RequiresFile, k)
		}
		for _, pat := range pats {
			if _, _, err := splitRequire(pat); err != nil {
				return nil, fmt.Errorf("%s/%s: %w", feature, RequiresFile, err)
			}
		}
		req[ph] = pats
	}
	return req, nil
}

// splitRequire splits "<placeholder>/<glob>" and validates the glob.
func splitRequire(pat string) (placeholder, glob string, err error) {
	placeholder, glob, ok := strings.Cut(pat, "/")
	if !ok || glob == "" {
		return "", "", fmt.Errorf("pattern %q must be <placeholder>/<glob>", pat)
	}
	switch placeholder {
	case phSelf, phIncluded, phAll:
	default:
		return "", "", fmt.Errorf("pattern %q: unknown placeholder %q (want %s, %s or %s)", pat, placeholder, phSelf, phIncluded, phAll)
	}
	if strings.HasPrefix(glob, "/") {
		return "", "", fmt.Errorf("pattern %q: absolute glob", pat)
	}
	for _, seg := range strings.Split(glob, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return "", "", fmt.Errorf("pattern %q: path segment %q not allowed", pat, seg)
		}
		if _, err := path.Match(seg, ""); err != nil && seg != "**" {
			return "", "", fmt.Errorf("pattern %q: %w", pat, err)
		}
	}
	return placeholder, glob, nil
}

// matchGlob matches a slash-separated relative path against a glob whose
// segments use path.Match syntax, with "**" matching any number (including
// zero) of segments.
func matchGlob(glob, rel string) bool {
	return matchSegs(strings.Split(glob, "/"), strings.Split(rel, "/"))
}

func matchSegs(g, p []string) bool {
	for len(g) > 0 {
		if g[0] == "**" {
			for i := 0; i <= len(p); i++ {
				if matchSegs(g[1:], p[i:]) {
					return true
				}
			}
			return false
		}
		if len(p) == 0 {
			return false
		}
		if ok, _ := path.Match(g[0], p[0]); !ok {
			return false
		}
		g, p = g[1:], p[1:]
	}
	return len(p) == 0
}

// featureMatches walks feature dir f and returns every relative path (with
// feature prefix stripped) matching glob. Symlinks are not followed.
func (t *Tree) featureMatches(f, glob string) ([]string, error) {
	root := t.Path(f)
	var out []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if matchGlob(glob, rel) {
			out = append(out, rel)
			if d.IsDir() {
				return filepath.SkipDir // subtree comes along with the match
			}
		}
		return nil
	})
	return out, err
}

// selectFeatures expands a placeholder to the features it denotes.
func (t *Tree) selectFeatures(placeholder, self string, r *Resolution) []string {
	switch placeholder {
	case phSelf:
		return []string{self}
	case phIncluded:
		return r.Features
	default:
		return t.Names()
	}
}

// requiredPaths returns the "<feature>/<rel>" roots builder.requires adds to a
// phase for resolution r. Only features in r contribute requires.
func (t *Tree) requiredPaths(phase Phase, r *Resolution) ([]string, error) {
	var out []string
	for _, f := range r.Features {
		req, err := t.LoadRequires(f)
		if err != nil {
			return nil, err
		}
		for _, pat := range req[phase] {
			ph, glob, _ := splitRequire(pat)
			for _, sel := range t.selectFeatures(ph, f, r) {
				m, err := t.featureMatches(sel, glob)
				if err != nil {
					return nil, err
				}
				for _, rel := range m {
					out = append(out, sel+"/"+rel)
				}
			}
		}
	}
	return out, nil
}

// contractPaths returns the "<feature>/<name>" roots of the builder-contract
// files phase stages for every feature in r.
func (t *Tree) contractPaths(phase Phase, r *Resolution) ([]string, error) {
	var out []string
	for _, f := range r.Features {
		entries, err := os.ReadDir(t.Path(f))
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		sort.Strings(names)
		for _, n := range names {
			for _, pat := range contractPatterns[phase] {
				if ok, _ := path.Match(pat, n); ok {
					out = append(out, f+"/"+n)
					break
				}
			}
		}
	}
	return out, nil
}

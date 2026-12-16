// Package features is the pure, container-free half of glbx's legacy-builder
// compat mode: it reads a Garden Linux style feature tree and answers every
// question the two legacy kinds need before (and while) they build — feature
// resolution (a port of the builder's parse_features), pkg.include evaluation,
// builder.requires scoping, the phase-staged file sets and their hashes, the
// image-plan DAG and the fstab/partition plan. Nothing here spawns a process or
// touches a sandbox, so all of it is unit-testable.
package features

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"gopkg.in/yaml.v3"
)

// Type is a feature's info.yaml type.
type Type string

const (
	Platform Type = "platform"
	Element  Type = "element"
	Flag     Type = "flag"
)

// typePrefix is the sort-key prefix parse_features gives each type, so that
// platforms order before elements before flags.
var typePrefix = map[Type]string{Platform: "0", Element: "1", Flag: "2"}

// Feature is one feature directory's info.yaml: its type and its include and
// exclude edges, in file order.
type Feature struct {
	Name    string
	Type    Type
	Include []string
	Exclude []string
}

// Tree is a loaded feature directory: every <name>/info.yaml under Dir.
type Tree struct {
	Dir      string
	features map[string]*Feature
	names    []string // sorted
}

type infoYAML struct {
	Type     string `yaml:"type"`
	Features struct {
		Include []string `yaml:"include"`
		Exclude []string `yaml:"exclude"`
	} `yaml:"features"`
}

// Load reads every <dir>/<name>/info.yaml. Every include/exclude reference
// must name a feature that exists, every type must be platform, element or
// flag, and the combined include+exclude graph must be acyclic — the same
// checks parse_features asserts.
func Load(dir string) (*Tree, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	matches, err := filepath.Glob(filepath.Join(abs, "*", "info.yaml"))
	if err != nil {
		return nil, err
	}
	t := &Tree{Dir: abs, features: make(map[string]*Feature)}
	for _, m := range matches {
		name := filepath.Base(filepath.Dir(m))
		data, err := os.ReadFile(m)
		if err != nil {
			return nil, err
		}
		var raw infoYAML
		if err := yaml.Unmarshal(data, &raw); err != nil {
			return nil, fmt.Errorf("features: parse %s/info.yaml: %w", name, err)
		}
		typ := Type(raw.Type)
		if _, ok := typePrefix[typ]; !ok {
			return nil, fmt.Errorf("features: %s/info.yaml: unknown type %q", name, raw.Type)
		}
		t.features[name] = &Feature{
			Name:    name,
			Type:    typ,
			Include: raw.Features.Include,
			Exclude: raw.Features.Exclude,
		}
		t.names = append(t.names, name)
	}
	sort.Strings(t.names)
	if len(t.names) == 0 {
		return nil, fmt.Errorf("features: no */info.yaml under %s", abs)
	}
	for _, name := range t.names {
		f := t.features[name]
		for _, ref := range append(append([]string{}, f.Include...), f.Exclude...) {
			if _, ok := t.features[ref]; !ok {
				return nil, fmt.Errorf("features: feature %s references feature %s, but %s/info.yaml does not exist", name, ref, ref)
			}
		}
	}
	if err := t.checkAcyclic(); err != nil {
		return nil, err
	}
	return t, nil
}

// Names returns every feature name, sorted.
func (t *Tree) Names() []string { return append([]string(nil), t.names...) }

// Feature returns the named feature, or nil.
func (t *Tree) Feature(name string) *Feature { return t.features[name] }

// Path returns the feature directory of name.
func (t *Tree) Path(name string) string { return filepath.Join(t.Dir, name) }

// checkAcyclic rejects a cycle over include and exclude edges together.
func (t *Tree) checkAcyclic() error {
	const (
		white = iota
		grey
		black
	)
	color := make(map[string]int, len(t.names))
	var visit func(n string, path []string) error
	visit = func(n string, path []string) error {
		switch color[n] {
		case grey:
			return fmt.Errorf("features: feature graph has a cycle: %v", append(path, n))
		case black:
			return nil
		}
		color[n] = grey
		f := t.features[n]
		for _, s := range append(append([]string{}, f.Include...), f.Exclude...) {
			if err := visit(s, append(path, n)); err != nil {
				return err
			}
		}
		color[n] = black
		return nil
	}
	for _, n := range t.names {
		if err := visit(n, nil); err != nil {
			return err
		}
	}
	return nil
}

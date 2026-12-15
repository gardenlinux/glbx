package features

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// The builder's artifact extensions. ".tar" is the rootfs (the configure
// phase's output); ".raw" is the default disk image.
const (
	ExtTar = ".tar"
	ExtRaw = ".raw"
)

// extRE is the builder's extension grammar: the longest run of ".<ext>"
// groups at the end of a script name (an ext starts with a lower-case letter,
// so a version's ".1" never counts).
var extRE = regexp.MustCompile(`(\.[a-z][a-zA-Z0-9\-_~]*)*$`)

// Step is one node of the image plan: how one extension is produced.
type Step struct {
	Ext string // produced extension, e.g. ".qcow2"
	In  string // input extension, e.g. ".raw" or ".tar"
	// Feature and Script name the feature script (e.g. "_usi",
	// "convert.raw~esp.tar"); both are empty for the built-in default .raw.
	Feature string
	Script  string
}

// Builtin reports whether the step is the built-in default image.
func (s Step) Builtin() bool { return s.Script == "" }

// ImagePlan is the DAG of image steps for a resolution, in execution
// (topological) order: every step's input is .tar or produced by an earlier
// step.
type ImagePlan struct {
	Steps []Step
	// Requested are the extensions the builder lists as artifacts (every
	// image.*/convert.* of the resolved features, or .raw by default).
	Requested []string
}

// scriptExt returns the artifact extension a script name yields (convert.a~b
// yields .a), and the raw extension string.
func scriptExt(name string) (ext, raw string) {
	raw = extRE.FindString(name)
	ext = raw
	if i := strings.LastIndex(raw, "~"); i >= 0 {
		ext = raw[:i]
	}
	return ext, raw
}

// nonEmpty is the builder's `-s`.
func nonEmpty(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Size() > 0
}

// Plan ports make_list_build_artifacts + make_get_image_dependencies: the
// requested extensions are every resolved feature's image.*/convert.* (with
// convert.a~b yielding .a), or .raw alone when nothing is declared and a
// platform exists. Each extension (and, recursively, each input it needs) gets
// exactly one producer: a feature's image<ext> (input .tar), convert<ext>
// (input .raw) or convert<ext>~<b> (input .<b>), else the built-in default for
// .raw. Only non-empty scripts count; two feature claimants are an error.
func (t *Tree) Plan(r *Resolution) (*ImagePlan, error) {
	p := &ImagePlan{}
	seen := map[string]bool{}
	for _, f := range r.Features {
		names, err := t.scriptNames(f)
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			ext, _ := scriptExt(n)
			if ext == "" {
				continue
			}
			if !seen[ext] {
				seen[ext] = true
				p.Requested = append(p.Requested, ext)
			}
		}
	}
	if len(p.Requested) == 0 && len(r.Platforms) > 0 {
		p.Requested = []string{ExtRaw}
	}

	producers := map[string]Step{}
	var order []string
	var visit func(ext string, stack []string) error
	visit = func(ext string, stack []string) error {
		if ext == ExtTar {
			return nil
		}
		if _, ok := producers[ext]; ok {
			return nil
		}
		for _, s := range stack {
			if s == ext {
				return fmt.Errorf("image plan: cycle through %s", strings.Join(append(stack, ext), " -> "))
			}
		}
		step, err := t.producer(r, ext)
		if err != nil {
			return err
		}
		if err := visit(step.In, append(stack, ext)); err != nil {
			return err
		}
		producers[ext] = step
		order = append(order, ext)
		return nil
	}
	for _, ext := range p.Requested {
		if err := visit(ext, nil); err != nil {
			return nil, err
		}
	}
	for _, ext := range order {
		p.Steps = append(p.Steps, producers[ext])
	}
	return p, nil
}

// scriptNames lists a feature's image.* and convert.* names, sorted.
func (t *Tree) scriptNames(f string) ([]string, error) {
	ents, err := os.ReadDir(t.Path(f))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		n := e.Name()
		if strings.HasPrefix(n, "image.") || strings.HasPrefix(n, "convert.") {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// producer resolves the one script producing ext (make_get_image_dependencies).
func (t *Tree) producer(r *Resolution, ext string) (Step, error) {
	// The builder looks scripts up by "image<ext>" and "convert<ext>", where
	// .raw is the empty extension.
	lookup := ext
	if ext == ExtRaw {
		lookup = ""
	}
	var step *Step
	if ext == ExtRaw {
		step = &Step{Ext: ext, In: ExtTar} // built-in default `image`
	}
	claimed := false
	claim := func(s Step) error {
		if claimed {
			return fmt.Errorf("error: %s conflicts with %s", step.Feature+"/"+step.Script, s.Feature+"/"+s.Script)
		}
		claimed = true
		step = &s
		return nil
	}
	for _, f := range r.Features {
		dir := t.Path(f)
		if nonEmpty(filepath.Join(dir, "image"+lookup)) {
			if err := claim(Step{Ext: ext, In: ExtTar, Feature: f, Script: "image" + lookup}); err != nil {
				return Step{}, err
			}
		}
		if nonEmpty(filepath.Join(dir, "convert"+lookup)) {
			if err := claim(Step{Ext: ext, In: ExtRaw, Feature: f, Script: "convert" + lookup}); err != nil {
				return Step{}, err
			}
		}
		adv := lookup
		if adv == "" {
			adv = ExtRaw
		}
		matches, _ := filepath.Glob(filepath.Join(dir, "convert"+globEscape(adv)+"~*"))
		sort.Strings(matches)
		for _, m := range matches {
			name := filepath.Base(m)
			in := "." + name[strings.LastIndex(name, "~")+1:]
			if err := claim(Step{Ext: ext, In: in, Feature: f, Script: name}); err != nil {
				return Step{}, err
			}
		}
	}
	if step == nil {
		return Step{}, fmt.Errorf("no image or convert script found to build %s", strings.TrimPrefix(ext, "."))
	}
	return *step, nil
}

func globEscape(s string) string {
	r := strings.NewReplacer("*", `\*`, "?", `\?`, "[", `\[`)
	return r.Replace(s)
}

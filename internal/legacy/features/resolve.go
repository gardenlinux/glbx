package features

import (
	"container/heap"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Resolution is the outcome of resolving a cname against a feature tree: the
// canonical cname, the execution order of every included feature (the
// builder's BUILDER_FEATURES) and the same list split by type.
type Resolution struct {
	CName     string
	Features  []string // execution order: included features before their includers
	Platforms []string
	Elements  []string
	Flags     []string
	// Warnings are non-fatal diagnostics, e.g. an allowed frankenstein platform
	// count.
	Warnings []string
}

// FrankensteinError reports a platform count other than one when frankenstein
// builds are not allowed. Its message is the builder's.
type FrankensteinError struct{ Count int }

func (e *FrankensteinError) Error() string {
	return fmt.Sprintf("error: number of platforms is %d, but should be 1", e.Count)
}

// targetRE is the builder's target grammar: a cname, optionally followed by
// -<arch> and -<version>.
var targetRE = regexp.MustCompile(`^([a-z][a-zA-Z0-9_-]*?)(-(amd64|arm64)(-([a-z0-9.]+))?)?$`)

// ParseTarget splits a builder-style target (cname[-arch[-version]]) into its
// parts, using the builder's own regular expression.
func ParseTarget(target string) (cname, arch, version string, err error) {
	m := targetRE.FindStringSubmatch(target)
	if m == nil {
		return "", "", "", fmt.Errorf("not a valid target %s", target)
	}
	return m[1], m[3], m[5], nil
}

// ValidateCName checks that s is a bare cname: a valid builder target with no
// architecture or version suffix.
func ValidateCName(s string) error {
	cname, arch, version, err := ParseTarget(s)
	if err != nil {
		return err
	}
	if arch != "" || version != "" || cname != s {
		return fmt.Errorf("cname %q must not carry an architecture or version suffix (the architecture is a separate key field)", s)
	}
	return nil
}

// reverseCName splits a cname into its feature names the way parse_features
// does: every "_" starts a new flag, and "-" separates features.
func reverseCName(cname string) []string {
	parts := strings.Split(strings.ReplaceAll(cname, "_", "-_"), "-")
	seen := make(map[string]bool, len(parts))
	var out []string
	for _, p := range parts {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// Resolve ports parse_features: the include closure of the cname's features,
// then the exclude loop (the first exclude in lexicographic-topological order is
// removed, repeated until none is left; excluding a requested feature is an
// error), the platform-count check, and both orderings. With allowFrankenstein
// a platform count other than one is a warning instead of an error.
func (t *Tree) Resolve(cname string, allowFrankenstein bool) (*Resolution, error) {
	if _, _, _, err := ParseTarget(cname); err != nil {
		return nil, err
	}
	input := reverseCName(cname)
	return t.ResolveFeatures(input, allowFrankenstein)
}

// ResolveFeatures is Resolve over an explicit input feature list.
func (t *Tree) ResolveFeatures(input []string, allowFrankenstein bool) (*Resolution, error) {
	requested := make(map[string]bool, len(input))
	for _, f := range input {
		if _, ok := t.features[f]; !ok {
			return nil, fmt.Errorf("feature %s not found", f)
		}
		requested[f] = true
	}

	// The live set starts as every feature: the first include closure walks
	// the full graph, exactly as parse_features' first iteration does.
	live := make(map[string]bool, len(t.names))
	for _, n := range t.names {
		live[n] = true
	}
	for {
		// Include closure from the requested features over include edges whose
		// both ends are still live.
		next := make(map[string]bool)
		var walk func(n string)
		walk = func(n string) {
			if next[n] {
				return
			}
			next[n] = true
			for _, s := range t.features[n].Include {
				if live[s] {
					walk(s)
				}
			}
		}
		for _, f := range input {
			walk(f)
		}
		live = next

		// The first exclude (in the lexicographic-topological order of the live
		// graph, with node name as the key) whose target is live.
		exclude := ""
		for _, n := range t.topoSort(live, false, func(n string) string { return n }) {
			for _, ex := range t.features[n].Exclude {
				if live[ex] {
					exclude = ex
					break
				}
			}
			if exclude != "" {
				break
			}
		}
		if exclude == "" {
			break
		}
		if requested[exclude] {
			return nil, fmt.Errorf("excluding explicitly included feature %s, unsatisfiable condition", exclude)
		}
		delete(live, exclude)
	}

	key := func(n string) string { return typePrefix[t.features[n].Type] + "-" + n }
	res := &Resolution{Features: t.topoSort(live, true, key)}
	for _, f := range res.Features {
		switch t.features[f].Type {
		case Platform:
			res.Platforms = append(res.Platforms, f)
		case Element:
			res.Elements = append(res.Elements, f)
		case Flag:
			res.Flags = append(res.Flags, f)
		}
	}
	if len(res.Platforms) != 1 {
		ferr := &FrankensteinError{Count: len(res.Platforms)}
		if !allowFrankenstein {
			return nil, ferr
		}
		res.Warnings = append(res.Warnings, "warning: number of platforms is "+fmt.Sprint(len(res.Platforms))+", but should be 1")
	}

	// The cname is the minimal feature set (in-degree zero over the include
	// edges of the final graph), in forward lexicographic-topological order.
	indeg := make(map[string]int)
	for n := range live {
		for _, s := range t.features[n].Include {
			if live[s] {
				indeg[s]++
			}
		}
	}
	var b strings.Builder
	for _, n := range t.topoSort(live, false, key) {
		if indeg[n] != 0 {
			continue
		}
		if b.Len() > 0 && !strings.HasPrefix(n, "_") {
			b.WriteByte('-')
		}
		b.WriteString(n)
	}
	res.CName = b.String()
	return res, nil
}

// topoSort is networkx's lexicographical_topological_sort over the subgraph
// induced by live: Kahn's algorithm always taking the ready node with the
// smallest key. Edges are include and exclude edges; reverse flips them.
func (t *Tree) topoSort(live map[string]bool, reverse bool, key func(string) string) []string {
	succ := make(map[string][]string)
	indeg := make(map[string]int)
	for n := range live {
		indeg[n] += 0
		f := t.features[n]
		for _, s := range append(append([]string{}, f.Include...), f.Exclude...) {
			if !live[s] {
				continue
			}
			from, to := n, s
			if reverse {
				from, to = s, n
			}
			succ[from] = append(succ[from], to)
			indeg[to]++
		}
	}
	// Duplicate edges (a feature listing the same target twice, or in both
	// lists) are a single edge in networkx.
	for n, ss := range succ {
		sort.Strings(ss)
		var uniq []string
		for i, s := range ss {
			if i == 0 || ss[i-1] != s {
				uniq = append(uniq, s)
			} else {
				indeg[s]--
			}
		}
		succ[n] = uniq
	}
	h := &keyHeap{key: key}
	for n, d := range indeg {
		if d == 0 {
			heap.Push(h, n)
		}
	}
	var out []string
	for h.Len() > 0 {
		n := heap.Pop(h).(string)
		out = append(out, n)
		for _, s := range succ[n] {
			indeg[s]--
			if indeg[s] == 0 {
				heap.Push(h, s)
			}
		}
	}
	return out
}

type keyHeap struct {
	items []string
	key   func(string) string
}

func (h *keyHeap) Len() int           { return len(h.items) }
func (h *keyHeap) Less(i, j int) bool { return h.key(h.items[i]) < h.key(h.items[j]) }
func (h *keyHeap) Swap(i, j int)      { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *keyHeap) Push(x any)         { h.items = append(h.items, x.(string)) }
func (h *keyHeap) Pop() any {
	n := len(h.items)
	x := h.items[n-1]
	h.items = h.items[:n-1]
	return x
}

package features

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// The builder expands every pkg.include / pkg.exclude line with
// `eval "echo $line"` in a subshell with PATH="" and `set -r`, so a line is
// shell words: comments, $arch, and one command-substitution idiom are all GL
// uses. EvalPkgLine accepts exactly that grammar and rejects anything else, so
// graph construction never runs a shell on the host.
//
// Grammar, per line (after `read -r` trims surrounding blanks):
//
//	line   := { word } [ comment ]
//	comment:= "#" ... (only where a word starts)
//	word   := { literal | "$arch" | "${arch}" | ifsub }
//	ifsub  := "$(if [ $arch = X ]; then echo Y; fi)"  (also "!=")
//
// A line yields at most one package name; an empty result (blank or comment
// line, or an ifsub that does not apply) yields nothing.

var ifSubRE = regexp.MustCompile(`^\$\(\s*if\s+\[\s+\$\{?arch\}?\s+(=|!=)\s+([A-Za-z0-9._+-]+)\s+\];\s*then\s+echo\s+([A-Za-z0-9._+${}-]+);\s*fi\s*\)`)

var literalRE = regexp.MustCompile(`^[A-Za-z0-9._+:~=@%,/#-]+`)

// EvalPkgLine expands one pkg.include/pkg.exclude line for arch.
func EvalPkgLine(line, arch string) ([]string, error) {
	s := strings.Trim(line, " \t")
	var words []string
	var cur strings.Builder
	inWord := false
	flush := func() {
		if inWord {
			if w := cur.String(); w != "" {
				words = append(words, w)
			}
			cur.Reset()
			inWord = false
		}
	}
	for len(s) > 0 {
		switch {
		case s[0] == ' ' || s[0] == '\t':
			flush()
			s = s[1:]
		case s[0] == '#' && !inWord:
			s = ""
		case strings.HasPrefix(s, "$("):
			m := ifSubRE.FindStringSubmatch(s)
			if m == nil {
				return nil, fmt.Errorf("unsupported command substitution %q", s)
			}
			match := m[2] == arch
			if m[1] == "!=" {
				match = !match
			}
			if match {
				val, err := expandArch(m[3], arch)
				if err != nil {
					return nil, err
				}
				cur.WriteString(val)
			}
			inWord = true
			s = s[len(m[0]):]
		case s[0] == '$':
			switch {
			case strings.HasPrefix(s, "${arch}"):
				cur.WriteString(arch)
				s = s[len("${arch}"):]
			case strings.HasPrefix(s, "$arch") && !isIdentByte(s, len("$arch")):
				cur.WriteString(arch)
				s = s[len("$arch"):]
			default:
				return nil, fmt.Errorf("unsupported expansion %q (only $arch is defined)", s)
			}
			inWord = true
		default:
			lit := literalRE.FindString(s)
			if lit == "" {
				return nil, fmt.Errorf("unsupported shell syntax %q", s)
			}
			cur.WriteString(lit)
			inWord = true
			s = s[len(lit):]
		}
	}
	flush()
	if len(words) > 1 {
		return nil, fmt.Errorf("line expands to several words %q; one package per line", strings.Join(words, " "))
	}
	return words, nil
}

func isIdentByte(s string, i int) bool {
	if i >= len(s) {
		return false
	}
	c := s[i]
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func expandArch(s, arch string) (string, error) {
	out, err := EvalPkgLine(s, arch)
	if err != nil {
		return "", err
	}
	return strings.Join(out, ""), nil
}

// EvalPkgFile expands every line of a pkg.include/pkg.exclude file. Errors name
// file:line.
func EvalPkgFile(path, arch string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	n := 0
	for sc.Scan() {
		n++
		words, err := EvalPkgLine(sc.Text(), arch)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n, err)
		}
		out = append(out, words...)
	}
	return out, sc.Err()
}

// PackageList is the outcome of evaluating every resolved feature's
// pkg.include and pkg.exclude: the builder's `comm -2 -3` of the sorted
// include and exclude lines.
type PackageList struct {
	Include  []string // every include line, sorted (multiset)
	Exclude  []string // every exclude line, sorted (multiset)
	Packages []string // the install set, sorted and unique
}

// Packages evaluates pkg.include/pkg.exclude of every feature in r for arch.
// The difference keeps comm's multiset semantics: a name included by two
// features and excluded by one survives, exactly as it does in the builder.
func (t *Tree) Packages(r *Resolution, arch string) (*PackageList, error) {
	pl := &PackageList{}
	for _, f := range r.Features {
		for _, file := range []string{"pkg.include", "pkg.exclude"} {
			path := filepath.Join(t.Path(f), file)
			if _, err := os.Stat(path); err != nil {
				continue
			}
			names, err := EvalPkgFile(path, arch)
			if err != nil {
				return nil, err
			}
			if file == "pkg.include" {
				pl.Include = append(pl.Include, names...)
			} else {
				pl.Exclude = append(pl.Exclude, names...)
			}
		}
	}
	sort.Strings(pl.Include)
	sort.Strings(pl.Exclude)
	excl := make(map[string]int)
	for _, n := range pl.Exclude {
		excl[n]++
	}
	seen := make(map[string]bool)
	for _, n := range pl.Include {
		if excl[n] > 0 {
			excl[n]--
			continue
		}
		if !seen[n] {
			seen[n] = true
			pl.Packages = append(pl.Packages, n)
		}
	}
	return pl, nil
}

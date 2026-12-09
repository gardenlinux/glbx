package depends

import "strings"

// MatchesArch reports whether a dependency applies to the given architecture,
// based on the dependency's architecture restriction list.
func (dep *Dependency) MatchesArch(arch string) bool {
	if len(dep.ArchList) == 0 {
		return true
	}
	if dep.ArchExclude {
		for _, a := range dep.ArchList {
			if ArchMatches(a, arch) {
				return false
			}
		}
		return true
	}
	for _, a := range dep.ArchList {
		if ArchMatches(a, arch) {
			return true
		}
	}
	return false
}

// ExcludedByProfiles reports whether a dependency is excluded given the active
// build profiles. Per Debian policy: a dep with profile restrictions is included
// only when at least one restriction group is satisfied. A group is satisfied
// when ALL its terms match: "!foo" matches when foo is NOT active, "foo" matches
// when foo IS active.
func (dep *Dependency) ExcludedByProfiles(activeProfiles []string) bool {
	if len(dep.Profiles) == 0 {
		return false
	}
	profileSet := make(map[string]bool)
	for _, p := range activeProfiles {
		profileSet[p] = true
	}
	for _, group := range dep.Profiles {
		groupSatisfied := true
		for _, term := range group {
			if strings.HasPrefix(term, "!") {
				if profileSet[term[1:]] {
					groupSatisfied = false
					break
				}
			} else {
				if !profileSet[term] {
					groupSatisfied = false
					break
				}
			}
		}
		if groupSatisfied {
			return false
		}
	}
	return true
}

// ArchMatches reports whether an architecture restriction entry (pattern)
// matches the concrete Debian architecture arch, following dpkg's
// Dpkg::Arch::debarch_is semantics: both sides are mapped to a
// (abi, libc, os, cpu) tuple and compared component-wise, where a pattern
// containing "any" is a wildcard over the missing/"any" components.
//
// Examples (arch=amd64): "amd64", "linux-amd64", "any", "linux-any",
// "any-amd64", "gnu-linux-amd64" match; "i386", "any-i386", "hurd-any",
// "kfreebsd-amd64" do not.
func ArchMatches(pattern, arch string) bool {
	if pattern == arch || pattern == "any" {
		return true
	}
	at, ok := archTuple(arch)
	if !ok {
		return false
	}
	var pt [4]string
	if strings.Contains(pattern, "any") {
		pt, ok = wildcardTuple(pattern)
	} else {
		pt, ok = archTuple(pattern)
	}
	if !ok {
		return false
	}
	for i := range pt {
		if pt[i] != "any" && pt[i] != at[i] {
			return false
		}
	}
	return true
}

// irregularArches are Debian arch names whose tuple is not the default
// base-gnu-linux-<name> (subset of dpkg's tupletable relevant on Linux).
var irregularArches = map[string][4]string{
	"armhf":      {"eabihf", "gnu", "linux", "arm"},
	"armel":      {"eabi", "gnu", "linux", "arm"},
	"x32":        {"base", "gnux32", "linux", "amd64"},
	"powerpcspe": {"spe", "gnu", "linux", "powerpc"},
}

// archTuple maps a concrete Debian architecture name to its
// (abi, libc, os, cpu) tuple, mirroring dpkg's debarch_to_debtuple including
// its "linux-<cpu>" -> "<cpu>" normalisation.
func archTuple(name string) ([4]string, bool) {
	if name == "" || name == "all" || name == "source" {
		return [4]string{}, false
	}
	if cpu, ok := strings.CutPrefix(name, "linux-"); ok && !strings.Contains(cpu, "-") {
		name = cpu
	}
	if t, ok := irregularArches[name]; ok {
		return t, true
	}
	parts := strings.Split(name, "-")
	switch len(parts) {
	case 1: // <cpu>
		return [4]string{"base", "gnu", "linux", parts[0]}, true
	case 2: // <os>-<cpu>, e.g. kfreebsd-amd64, hurd-i386
		return [4]string{"base", "gnu", parts[0], parts[1]}, true
	case 3: // <libc>-<os>-<cpu>, e.g. musl-linux-amd64
		return [4]string{"base", parts[0], parts[1], parts[2]}, true
	case 4: // <abi>-<libc>-<os>-<cpu>
		return [4]string{parts[0], parts[1], parts[2], parts[3]}, true
	}
	return [4]string{}, false
}

// wildcardTuple maps an arch wildcard to a tuple, mirroring dpkg's
// debwildcard_to_debtuple: missing leading components are "any".
func wildcardTuple(pattern string) ([4]string, bool) {
	parts := strings.Split(pattern, "-")
	switch len(parts) {
	case 1:
		if parts[0] == "any" {
			return [4]string{"any", "any", "any", "any"}, true
		}
	case 2: // <os>-<cpu>, e.g. linux-any, any-amd64
		return [4]string{"any", "any", parts[0], parts[1]}, true
	case 3: // <libc>-<os>-<cpu>
		return [4]string{"any", parts[0], parts[1], parts[2]}, true
	case 4:
		return [4]string{parts[0], parts[1], parts[2], parts[3]}, true
	}
	return [4]string{}, false
}

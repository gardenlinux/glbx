package buildcfg

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

// HostArch returns the Debian architecture name for the host machine.
//
// The Debian architecture vocabulary (amd64, arm64, …) does not match Go's
// GOARCH in general (386 vs i386, arm vs armhf, ppc64le vs ppc64el). When
// available, dpkg --print-architecture is authoritative; otherwise GOARCH is
// mapped. The result is the default target architecture for a build; callers
// that accept --arch pass this as the default rather than hard-coding one, so
// the native architecture is never silently emulated.
func HostArch() string {
	hostArchOnce.Do(func() {
		hostArch = detectHostArch()
	})
	return hostArch
}

var (
	hostArchOnce sync.Once
	hostArch     string
)

func detectHostArch() string {
	if out, err := exec.Command("dpkg", "--print-architecture").Output(); err == nil {
		if a := strings.TrimSpace(string(out)); a != "" {
			return a
		}
	}
	return goArchToDebian(runtime.GOARCH)
}

func goArchToDebian(goarch string) string {
	switch goarch {
	case "amd64":
		return "amd64"
	case "arm64":
		return "arm64"
	case "386":
		return "i386"
	case "arm":
		return "armhf"
	case "ppc64le":
		return "ppc64el"
	case "s390x":
		return "s390x"
	case "riscv64":
		return "riscv64"
	default:
		return goarch
	}
}

// ArchRef parses one hand-authored list entry that may carry a Debian-style
// architecture qualifier, the same syntax debian/control uses on a dependency:
//
//	glibc:libc6                         every architecture
//	syslinux:syslinux [amd64]           only amd64
//	linux:linux-image-x [amd64 arm64]   only the listed architectures
//	qemu:qemu-guest-agent [!riscv64]    every architecture but the listed ones
//
// It returns the entry with the qualifier stripped and whether it applies to
// arch. The qualifier is the only way configuration branches on the target
// architecture: an arch-specific binary name is written out literally, once
// per architecture, each entry qualified for its own architecture. Mixing
// positive and negated names in one qualifier is an error, as in Debian.
func ArchRef(spec, arch string) (string, bool, error) {
	open := strings.IndexByte(spec, '[')
	if open < 0 {
		if strings.ContainsRune(spec, ']') {
			return "", false, fmt.Errorf("buildcfg: %q: unbalanced architecture qualifier", spec)
		}
		return strings.TrimSpace(spec), true, nil
	}
	ref := strings.TrimSpace(spec[:open])
	rest := spec[open+1:]
	close := strings.IndexByte(rest, ']')
	if ref == "" || close < 0 || strings.TrimSpace(rest[close+1:]) != "" || strings.ContainsAny(rest[:close], "[") {
		return "", false, fmt.Errorf("buildcfg: %q: malformed architecture qualifier (want \"<ref> [arch ...]\")", spec)
	}
	names := strings.Fields(rest[:close])
	if len(names) == 0 {
		return "", false, fmt.Errorf("buildcfg: %q: empty architecture qualifier", spec)
	}
	negated := strings.HasPrefix(names[0], "!")
	match := false
	for _, n := range names {
		if strings.HasPrefix(n, "!") != negated {
			return "", false, fmt.Errorf("buildcfg: %q: architecture qualifier mixes negated and plain names", spec)
		}
		n = strings.TrimPrefix(n, "!")
		if n == "" {
			return "", false, fmt.Errorf("buildcfg: %q: empty architecture name in qualifier", spec)
		}
		if n == arch {
			match = true
		}
	}
	return ref, match != negated, nil
}

// FilterArch applies ArchRef to every entry of specs and returns, in order,
// the stripped entries that apply to arch.
func FilterArch(specs []string, arch string) ([]string, error) {
	if specs == nil {
		return nil, nil
	}
	out := make([]string, 0, len(specs))
	for _, s := range specs {
		ref, ok, err := ArchRef(s, arch)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, ref)
		}
	}
	return out, nil
}

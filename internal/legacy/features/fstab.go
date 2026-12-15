package features

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// StripFstab removes comments and blank lines, as the builder's
// `sed 's/#.*$//;/^[[:space:]]*$/d'` does.
func StripFstab(text string) string {
	var b strings.Builder
	for _, line := range strings.Split(text, "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// RootTypeGUID is the Discoverable Partitions Spec root type per arch.
var RootTypeGUID = map[string]string{
	"amd64": "4f68bce3-e8cd-4db1-96e7-fbcaf984b709",
	"arm64": "b921b045-1df0-41c3-af44-4c6f280d3fae",
}

// Partition is one fstab entry turned into a partition by the makepart port.
type Partition struct {
	Source, Target, FS, Options string
	Depth                       int
	Type                        string // sfdisk type: swap, linux, uefi, a GUID …
	Size                        string // explicit size= value ("" = computed)
	Resize                      bool   // minimize (no explicit size)
	Syslinux                    bool
	Final                       bool
	UUID, Label                 string // from UUID=/LABEL= sources
	// Dump and Pass are the fifth and sixth /etc/fstab columns.
	Dump, Pass string
}

// MountPoint reports whether the target is a real path (not e.g. swap's none).
func (p Partition) MountPoint() bool { return strings.HasPrefix(p.Target, "/") }

// GrowFS reports whether the root got x-systemd.growfs (it always does).
func (p Partition) GrowFS() bool { return strings.Contains(p.Options, "x-systemd.growfs") }

var (
	uuidSrcRE  = regexp.MustCompile(`^UUID=([a-fA-F0-9-]*)$`)
	labelSrcRE = regexp.MustCompile(`^LABEL=([[:graph:]]*)$`)
)

// fstabDepth is makepart's mount-depth: the number of path components of the
// target (0 for "/").
func fstabDepth(target string) int {
	t := strings.Trim(target, "/")
	if t == "" {
		return 0
	}
	return len(strings.Split(t, "/"))
}

// PlanPartitions ports makepart's planning: entries ordered deepest first
// (ties by whole line, descending — `sort -k 1 -n -r`), partition type
// (swap/linux, the arch's DPS root GUID for "/", type= overrides), size=
// (explicit, no resize), syslinux (implicit for /boot*, /efi when the rootfs
// has /usr/bin/syslinux, or explicit), final_partition, and the dump/pass
// columns. The root gets x-systemd.growfs. Unknown args are an error.
func PlanPartitions(fstab, arch string, rootfsHasSyslinux bool) ([]Partition, error) {
	type line struct {
		depth int
		text  string
	}
	var lines []line
	for _, l := range strings.Split(StripFstab(fstab), "\n") {
		if l == "" {
			continue
		}
		f := strings.Fields(l)
		target := ""
		if len(f) > 1 {
			target = f[1]
		}
		lines = append(lines, line{fstabDepth(target), l})
	}
	sort.SliceStable(lines, func(i, j int) bool {
		if lines[i].depth != lines[j].depth {
			return lines[i].depth > lines[j].depth
		}
		return fmt.Sprintf("%d %s", lines[i].depth, lines[i].text) > fmt.Sprintf("%d %s", lines[j].depth, lines[j].text)
	})

	var parts []Partition
	dump, pass := "", ""
	for _, l := range lines {
		// read -r depth source target fs options args: args is the remainder.
		f := strings.Fields(l.text)
		get := func(i int) string {
			if i < len(f) {
				return f[i]
			}
			return ""
		}
		p := Partition{Source: get(0), Target: get(1), FS: get(2), Options: get(3), Depth: l.depth}
		args := ""
		if len(f) > 4 {
			args = strings.Join(f[4:], " ")
		}
		p.Type = "linux"
		if p.FS == "swap" {
			p.Type = "swap"
		}
		if p.Target == "/" {
			if g, ok := RootTypeGUID[arch]; ok {
				p.Type = g
			}
		}
		p.Resize = true
		t := strings.Join(strings.Fields(p.Target), "")
		p.Syslinux = (strings.HasPrefix(p.Target, "/boot") || t == "/efi") && rootfsHasSyslinux
		for _, kv := range strings.Split(args, ",") {
			key, value, _ := strings.Cut(kv, "=")
			switch key {
			case "type":
				p.Type = value
			case "size":
				p.Size = value
				p.Resize = false
			case "syslinux":
				p.Syslinux = true
			case "final_partition":
				p.Final = true
			case "":
			default:
				return nil, fmt.Errorf("unsupported or deprecated arg %s", key)
			}
		}
		if m := uuidSrcRE.FindStringSubmatch(p.Source); m != nil {
			p.UUID = m[1]
		}
		if m := labelSrcRE.FindStringSubmatch(p.Source); m != nil {
			p.Label = m[1]
		}
		if l.depth == 0 {
			p.Options += ",x-systemd.growfs"
			// makepart writes the root's fstab line before it computes the
			// root's own dump/pass, so the line carries the previous entry's.
			p.Dump, p.Pass = dump, pass
			if dump == "" {
				p.Dump, p.Pass = "0", "1"
			}
		}
		dump = "0"
		switch {
		case !strings.HasPrefix(p.Target, "/"):
			pass = "0"
		case p.Target == "/":
			pass = "1"
		default:
			pass = "2"
		}
		if l.depth != 0 {
			p.Dump, p.Pass = dump, pass
		}
		parts = append(parts, p)
	}
	finals := 0
	for _, p := range parts {
		if p.Final {
			finals++
		}
	}
	if finals > 1 {
		return nil, fmt.Errorf("more than one final_partition")
	}
	return parts, nil
}

// HasRoot reports whether the plan has a depth-0 (root) entry, i.e. whether
// makepart writes /etc/fstab at all.
func HasRoot(parts []Partition) bool {
	for _, p := range parts {
		if p.Depth == 0 {
			return true
		}
	}
	return false
}

// RenderFstab renders /etc/fstab as makepart writes it: the processed entries
// up to and including the root, `column -t` aligned, in reverse order.
func RenderFstab(parts []Partition) string {
	var rows [][]string
	for _, p := range parts {
		// echo joins the six words; empty ones collapse under column -t.
		rows = append(rows, strings.Fields(strings.Join([]string{p.Source, p.Target, p.FS, p.Options, p.Dump, p.Pass}, " ")))
		if p.Depth == 0 {
			break
		}
	}
	lines := columnT(rows)
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// columnT aligns rows like util-linux `column -t`: every column but the last
// is padded to its widest cell, columns are separated by two spaces.
func columnT(rows [][]string) []string {
	var width []int
	for _, r := range rows {
		for i, c := range r {
			if i >= len(width) {
				width = append(width, 0)
			}
			if n := len([]rune(c)); n > width[i] {
				width[i] = n
			}
		}
	}
	var out []string
	for _, r := range rows {
		var b strings.Builder
		for i, c := range r {
			b.WriteString(c)
			if i < len(r)-1 {
				b.WriteString(strings.Repeat(" ", width[i]-len([]rune(c))+2))
			}
		}
		out = append(out, b.String())
	}
	return out
}

// ComputedSizeMiB is makepart's default partition size for du bytes: 1.5×,
// rounded up to the next MiB boundary (a full MiB is added even when already
// aligned, as its awk does), at least 64 MiB.
func ComputedSizeMiB(du int64) int64 {
	const mb = 1 << 20
	size := float64(du) * 1.5
	padded := (float64(int64(size/mb)) + 1) * mb
	if padded < 64*mb {
		padded = 64 * mb
	}
	return int64(padded / mb)
}

// PaddedMiB is makepart's/make_reproducible_ext4's "round up to MiB" over a
// byte size: floor(size/MiB)+1, i.e. one extra MiB when already aligned.
func PaddedMiB(size int64) int64 {
	const mb = 1 << 20
	return size/mb + 1
}

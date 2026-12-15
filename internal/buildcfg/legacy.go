package buildcfg

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// LegacyDir is the config-repo directory holding the legacy-builder compat
// mode: a Garden Linux feature tree plus the glbx-side configuration.
const LegacyDir = "legacy-builder"

// LegacyConfig is legacy-builder/config.yml.
type LegacyConfig struct {
	// Bootstrap names the packages of the builder's bootstrap (mmdebstrap's
	// required set), in Garden Linux names. They are mapped to local binaries
	// like pkg.include names and installed as the first dpkg pass. Entries may
	// carry an architecture qualifier.
	Bootstrap []string `yaml:"bootstrap"`
	Packages  struct {
		// Alias maps a Garden Linux package name to the local binary that
		// stands in for it.
		Alias map[string]string `yaml:"alias"`
		// Skip lists Garden Linux names deliberately not installed, each
		// "<name> [arch qualifier] # reason".
		Skip []string `yaml:"skip"`
	} `yaml:"packages"`
	// Signing lists the out-of-container signing keys the disk phase serves,
	// in build.yml's schema (paths relative to legacy-builder/).
	Signing []SigningKey `yaml:"signing"`
	// TempfsSize is the builder's TEMPFS_SIZE, also the size of the configure
	// workspace tmpfs. Default 4G.
	TempfsSize string `yaml:"tempfs_size"`
}

// LegacySkip is one parsed skip-list entry.
type LegacySkip struct {
	Name   string
	Reason string
}

var tempfsSizeRE = regexp.MustCompile(`^[0-9]+[kmgKMG]?$`)

// LoadLegacyConfig reads legacy-builder/config.yml under confDir.
func LoadLegacyConfig(confDir string) (LegacyConfig, error) {
	var c LegacyConfig
	p := filepath.Join(confDir, LegacyDir, "config.yml")
	data, err := os.ReadFile(p)
	if err != nil {
		return c, err
	}
	if err := yaml.Unmarshal(data, &c); err != nil {
		return c, fmt.Errorf("buildcfg: parse %s: %w", p, err)
	}
	if c.TempfsSize == "" {
		c.TempfsSize = "4G"
	}
	if !tempfsSizeRE.MatchString(c.TempfsSize) {
		return c, fmt.Errorf("buildcfg: %s: tempfs_size %q is not a size", p, c.TempfsSize)
	}
	if _, err := FilterArch(c.Bootstrap, ""); err != nil {
		return c, fmt.Errorf("buildcfg: %s bootstrap: %w", p, err)
	}
	if _, err := c.SkipsForArch(""); err != nil {
		return c, fmt.Errorf("buildcfg: %s: %w", p, err)
	}
	for _, k := range c.Signing {
		if k.KeyName == "" || k.PrivateKeyFile == "" || k.CertFile == "" {
			return c, fmt.Errorf("buildcfg: %s: signing entries need key_name, private_key_file and cert_file", p)
		}
	}
	return c, nil
}

// SkipsForArch resolves the skip list for arch: entries qualified away are
// dropped, and each remaining entry is split into name and reason.
func (c LegacyConfig) SkipsForArch(arch string) (map[string]LegacySkip, error) {
	out := make(map[string]LegacySkip)
	for _, raw := range c.Packages.Skip {
		spec, reason, _ := strings.Cut(raw, "#")
		spec = strings.TrimSpace(spec)
		name, ok, err := ArchRef(spec, arch)
		if err != nil {
			return nil, fmt.Errorf("skip %q: %w", raw, err)
		}
		if name == "" || strings.ContainsAny(name, " \t") {
			return nil, fmt.Errorf("skip %q: want \"<name> [arch] # reason\"", raw)
		}
		if !ok {
			continue
		}
		out[name] = LegacySkip{Name: name, Reason: strings.TrimSpace(reason)}
	}
	return out, nil
}

// LoadLegacyFlavors reads legacy-builder/flavors.yml: a plain list of builder
// flavors (<cname>-<arch>), the default `glbx build` set. A missing file is an
// empty list.
func LoadLegacyFlavors(confDir string) ([]string, error) {
	p := filepath.Join(confDir, LegacyDir, "flavors.yml")
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	if err := yaml.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("buildcfg: parse %s: want a plain list of <cname>-<arch> strings: %w", p, err)
	}
	return out, nil
}

// LegacyToolingConf is a legacy-builder/tooling/<phase>/conf.yml: the image
// type conf schema plus local_pkgs, shipped-universe binaries extracted into
// the container with no closure.
type LegacyToolingConf struct {
	ImageTypeConf `yaml:",inline"`
	// LocalPkgs names "<source>:<binary>" binaries from pkgs/ used as tools.
	// Their dependencies must be satisfied by the Debian lock. Entries may
	// carry an architecture qualifier.
	LocalPkgs []string `yaml:"local_pkgs"`
}

// LoadLegacyToolingConf reads tooling/<phase>/conf.yml and validates its
// <source>:<binary> lists.
func LoadLegacyToolingConf(dir string) (LegacyToolingConf, error) {
	var c LegacyToolingConf
	data, err := os.ReadFile(filepath.Join(dir, "conf.yml"))
	if err != nil {
		return c, err
	}
	if err := yaml.Unmarshal(data, &c); err != nil {
		return c, fmt.Errorf("buildcfg: parse %s/conf.yml: %w", dir, err)
	}
	for field, list := range map[string][]string{"local_tooling": c.LocalTooling, "local_pkgs": c.LocalPkgs} {
		for _, entry := range list {
			spec, _, err := ArchRef(entry, "")
			if err != nil {
				return c, fmt.Errorf("buildcfg: %s/conf.yml %s: %w", dir, field, err)
			}
			src, bin, ok := strings.Cut(spec, ":")
			if !ok || src == "" || bin == "" {
				return c, fmt.Errorf("buildcfg: %s/conf.yml %s %q must be in <source>:<binary> form", dir, field, spec)
			}
		}
	}
	if _, err := FilterArch(c.DebianTooling, ""); err != nil {
		return c, fmt.Errorf("buildcfg: %s/conf.yml debian_tooling: %w", dir, err)
	}
	return c, nil
}

// ForArch resolves every list's architecture qualifiers for arch.
func (c LegacyToolingConf) ForArch(arch string) (LegacyToolingConf, error) {
	var out LegacyToolingConf
	var err error
	if out.ImageTypeConf, err = c.ImageTypeConf.ForArch(arch); err != nil {
		return out, err
	}
	if out.LocalPkgs, err = FilterArch(c.LocalPkgs, arch); err != nil {
		return out, fmt.Errorf("conf.yml local_pkgs: %w", err)
	}
	return out, nil
}

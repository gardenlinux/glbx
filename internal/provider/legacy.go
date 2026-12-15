package provider

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/gardenlinux/glbx/internal/buildcfg"
	"github.com/gardenlinux/glbx/internal/lockfile"
	"github.com/gardenlinux/glbx/internal/log"
)

func init() {
	RegisterLockGenerator(legacyBuilderLock{})
}

// legacyBuilderLock generates a legacy-builder tooling lock:
// legacy-builder/tooling/<phase>/tooling-deps.yml for phase configure (the
// rootfs Layer 1) or image (the disk assembly container). It is the image-type
// lock writer pointed at a different directory: the essential floor plus the
// runtime closure of the phase conf.yml's debian_tooling.
type legacyBuilderLock struct{}

func (legacyBuilderLock) Namespace() string  { return "legacy-builder" }
func (legacyBuilderLock) ParamsHelp() string { return debianLockParamsHelp }

func (legacyBuilderLock) Generate(op OpContext, arg string) error {
	if arg != "configure" && arg != "image" {
		return fmt.Errorf("legacy-builder:%s: want legacy-builder:configure or legacy-builder:image", arg)
	}
	cfg, err := debianRepoConfig(op.Params)
	if err != nil {
		return err
	}
	dir := filepath.Join(op.OutputDir, buildcfg.LegacyDir, "tooling", arg)
	conf, err := buildcfg.LoadLegacyToolingConf(dir)
	if err != nil {
		return err
	}
	result, err := lockfile.GenerateImageType(lockfile.ImageTypeConfig{
		Ctx:          op.Ctx,
		Store:        op.Store,
		RepoURL:      cfg.Repo,
		SnapshotBase: cfg.Snapshot,
		Dist:         cfg.Dist,
		Arches:       op.Arches,
		OutputDir:    op.OutputDir,
		Cookie:       cfg.Cookie,
		TypeName:     "legacy-builder-" + arg,
		ExtraRoots:   conf.DebianTooling,
		DepsPath:     filepath.Join(dir, "tooling-deps.yml"),
	})
	if err != nil {
		return err
	}
	log.From(op.Ctx, log.Lockfile).Info("generated %s (%s): %d packages", result.Path, strings.Join(result.Arches, ","), result.Packages)
	return nil
}

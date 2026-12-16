package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/gardenlinux/glbx/internal/build"
	"github.com/gardenlinux/glbx/internal/buildcfg"
	"github.com/gardenlinux/glbx/internal/legacy/features"
)

func cmdLegacy(args []string) error {
	if len(args) < 1 || args[0] != "resolve" {
		fmt.Fprintln(os.Stderr, "usage: glbx legacy resolve [--arch A] <cname>")
		return fmt.Errorf("unknown legacy subcommand")
	}
	return cmdLegacyResolve(args[1:])
}

// cmdLegacyResolve prints what graph construction derives for a cname: the
// feature resolution, the mapped package sets (with skips), the image plan and
// both phases' staged file lists.
func cmdLegacyResolve(args []string) error {
	fs := flag.NewFlagSet("legacy resolve", flag.ExitOnError)
	arch := fs.String("arch", buildcfg.HostArch(), "target architecture")
	confDir := fs.String("conf-dir", "", "configuration directory")
	fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: glbx legacy resolve [--arch A] <cname>")
	}
	confRoot := *confDir
	if confRoot == "" {
		confRoot = findConfDir()
	}
	if confRoot == "" {
		return fmt.Errorf("cannot find configuration directory; use --conf-dir")
	}
	store, err := openStore("")
	if err != nil {
		return err
	}
	ls, err := build.OpenLegacySet(build.GraphConfig{ConfDir: confRoot, Arch: *arch, Store: store})
	if err != nil {
		return err
	}
	p, err := ls.Plan(fs.Arg(0))
	if err != nil {
		return err
	}
	r := p.Resolution
	fmt.Printf("cname:     %s\n", r.CName)
	fmt.Printf("features:  %s\n", strings.Join(r.Features, ","))
	fmt.Printf("platforms: %s\n", strings.Join(r.Platforms, ","))
	fmt.Printf("elements:  %s\n", strings.Join(r.Elements, ","))
	fmt.Printf("flags:     %s\n", strings.Join(r.Flags, ","))
	for _, w := range r.Warnings {
		fmt.Printf("warning:   %s\n", w)
	}
	fmt.Printf("\nbootstrap (pass 1):\n")
	for _, m := range p.Bootstrap {
		fmt.Printf("  %-40s %s (%s)\n", m.Name, m.Key(), m.How)
	}
	fmt.Printf("\npackages (pass 2 roots):\n")
	for _, m := range p.Pkgs {
		fmt.Printf("  %-40s %s (%s)\n", m.Name, m.Key(), m.How)
	}
	fmt.Printf("\nskipped:\n")
	for _, s := range p.Skipped {
		fmt.Printf("  %-40s %s\n", s.Name, s.Reason)
	}
	fmt.Printf("\nimage plan (requested %s):\n", strings.Join(p.ImagePlan.Requested, " "))
	for _, s := range p.ImagePlan.Steps {
		by := "built-in default image"
		if !s.Builtin() {
			by = s.Feature + "/" + s.Script
		}
		fmt.Printf("  %s -> %s  (%s)\n", s.In, s.Ext, by)
	}
	for _, st := range []struct {
		name string
		tree *features.StagedTree
	}{{"configure", p.Configure}, {"image", p.Image}} {
		fmt.Printf("\nstaged /builder/features (%s phase, %s):\n", st.name, st.tree.Hash())
		for _, path := range st.tree.Paths() {
			fmt.Printf("  %s\n", path)
		}
	}
	return nil
}

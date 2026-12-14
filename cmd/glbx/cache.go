package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/gardenlinux/glbx/internal/artifact"
	"github.com/gardenlinux/glbx/internal/build"
	"github.com/gardenlinux/glbx/internal/buildcfg"
	"github.com/gardenlinux/glbx/internal/log"
	"github.com/gardenlinux/glbx/internal/objstore"
	"github.com/gardenlinux/glbx/internal/restore"
)

func cmdCache(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: glbx cache <status|gc|blobs|map>")
	}
	sub, subArgs := args[0], args[1:]
	switch sub {
	case "status":
		return cacheStatus(subArgs)
	case "gc":
		return cacheGC(subArgs)
	case "blobs":
		return cacheBlobs(subArgs)
	case "map":
		return cacheMap(subArgs)
	default:
		return fmt.Errorf("unknown cache subcommand %q", sub)
	}
}

func cacheStatus(args []string) error {
	store, err := openStore("")
	if err != nil {
		return err
	}

	var blobCount, mapCount int
	store.Blobs.Iterate(func(objstore.Hash) error { blobCount++; return nil })
	store.Map.Iterate(func(objstore.Hash) error { mapCount++; return nil })

	_, l := rootContext(log.Engine)
	l.Info("cache: %s", resolveCacheDir(""))
	l.Info("blobs: %d, map entries: %d", blobCount, mapCount)
	return nil
}

// cacheGC computes the keep-set from the current checkout's build graph —
// every built, reachable artifact's manifest and leaf blobs — then reclaims
// everything else, keeping the checkout's pinned inputs as well. A reclaimed
// output rebuilds.
func cacheGC(args []string) error {
	fs := flag.NewFlagSet("gc", flag.ExitOnError)
	dryRun := fs.Bool("dry-run", false, "show what would be deleted")
	arch := fs.String("arch", buildcfg.HostArch(), "target architecture for the build graph")
	confDir := fs.String("conf-dir", "", "configuration directory")
	stubPath := fs.String("stub", "", "path to exec_env_stub binary")
	fs.Parse(args)

	store, err := openStore("")
	if err != nil {
		return err
	}
	_, l := rootContext(log.Engine)

	keep := make(map[objstore.Hash]struct{})

	confRoot := *confDir
	if confRoot == "" {
		confRoot = findConfDir()
	}
	if confRoot == "" {
		l.Warn("no conf-dir found; GC keep-set is empty (all build outputs collectible)")
	} else {
		graphResult, err := build.BuildGraph(build.GraphConfig{
			ConfDir:    confRoot,
			Arch:       *arch,
			Store:      store,
			StubPath:   *stubPath,
			ScratchDir: scratchDir(""),
		})
		if err != nil {
			return fmt.Errorf("build graph: %w", err)
		}
		blobs, _, manifests := graphResult.BuiltOutputs(store)
		for _, h := range blobs {
			keep[h] = struct{}{}
		}
		// Keep each built artifact's SBOM closure blobs too, so GC never reclaims a
		// locally generated SBOM that is still reachable from the current graph.
		for _, m := range manifests {
			if refs, found, err := artifact.SBOMClosure(store, artifact.SBOMNamespace(), m); err == nil && found {
				for _, r := range refs {
					keep[r.Doc] = struct{}{}
				}
			}
		}
		l.Info("graph: %d nodes, %d kept blobs", graphResult.Graph.Len(), len(keep))

		// Keep every input the checkout pins (sources, build-deps, rootfs and
		// image tooling) — the set restore-cache fetches. Not every consumer
		// re-fetches a missing pin.
		inputs, err := restore.InputHashes(confRoot, *arch)
		if err != nil {
			return fmt.Errorf("collect pinned inputs: %w", err)
		}
		for _, h := range inputs {
			keep[h] = struct{}{}
		}
		l.Info("pinned inputs: %d blobs", len(inputs))
	}
	l.Info("keep-set: %d blobs", len(keep))

	if *dryRun {
		var wouldDelete int
		store.Blobs.Iterate(func(h objstore.Hash) error {
			if _, ok := keep[h]; !ok {
				wouldDelete++
			}
			return nil
		})
		l.Info("would delete %d unreachable blobs", wouldDelete)
		return nil
	}

	blobs, entries, err := store.GC(keep)
	if err != nil {
		return fmt.Errorf("gc: %w", err)
	}
	l.Info("deleted %d blobs, %d map entries", blobs, entries)
	return nil
}

func cacheBlobs(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: glbx cache blobs <get|store|list|delete|check|path>")
	}
	store, err := openStore("")
	if err != nil {
		return err
	}

	switch args[0] {
	case "list":
		return store.Blobs.Iterate(func(h objstore.Hash) error {
			fmt.Println(h)
			return nil
		})
	case "check":
		h, err := blobArg(args)
		if err != nil {
			return err
		}
		if store.Blobs.Has(h) {
			fmt.Println("exists")
		} else {
			fmt.Println("not found")
		}
		return nil
	case "path":
		h, err := blobArg(args)
		if err != nil {
			return err
		}
		p, err := store.Blobs.Path(h)
		if err != nil {
			return err
		}
		fmt.Println(p)
		return nil
	case "store":
		if len(args) < 2 {
			return fmt.Errorf("usage: glbx cache blobs store <file>")
		}
		f, err := os.Open(args[1])
		if err != nil {
			return err
		}
		defer f.Close()
		hash, err := store.Blobs.Store(f)
		if err != nil {
			return err
		}
		fmt.Println(hash)
		return nil
	case "get":
		h, err := blobArg(args)
		if err != nil {
			return err
		}
		r, err := store.Blobs.Open(h)
		if err != nil {
			return err
		}
		defer r.Close()
		if _, err := io.Copy(os.Stdout, r); err != nil {
			return fmt.Errorf("write blob to stdout: %w", err)
		}
		return nil
	case "delete":
		h, err := blobArg(args)
		if err != nil {
			return err
		}
		return store.Blobs.Delete(h)
	default:
		return fmt.Errorf("unknown blobs subcommand %q", args[0])
	}
}

func blobArg(args []string) (objstore.Hash, error) {
	if len(args) < 2 {
		return objstore.Hash{}, fmt.Errorf("usage: glbx cache blobs %s <hash>", args[0])
	}
	return objstore.NewHash(args[1])
}

func cacheMap(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: glbx cache map <get|set|list|delete|check>")
	}
	store, err := openStore("")
	if err != nil {
		return err
	}

	switch args[0] {
	case "list":
		return store.Map.Iterate(func(k objstore.Hash) error {
			v, _ := store.Map.Get(k)
			fmt.Printf("%s -> %s\n", k, v)
			return nil
		})
	case "get":
		if len(args) < 2 {
			return fmt.Errorf("usage: glbx cache map get <key>")
		}
		k, err := objstore.NewHash(args[1])
		if err != nil {
			return err
		}
		v, err := store.Map.Get(k)
		if err != nil {
			return err
		}
		fmt.Println(v)
		return nil
	case "set":
		// --from reads a JSON alias array (written by publish --aliases-to) and
		// sets each entry in the local map, so a cold reprod runner can seed the
		// originals it compares against. Validation is off: the value blobs live
		// only on the registry at this point, so the later pull-through build
		// fetches them lazily rather than requiring them present now.
		if len(args) >= 2 && args[1] == "--from" {
			if len(args) < 3 {
				return fmt.Errorf("usage: glbx cache map set --from <file>")
			}
			aliases, err := readAliasFile(args[2])
			if err != nil {
				return err
			}
			for _, a := range aliases {
				if err := store.Map.Set(a.Key, a.Value, false); err != nil {
					return fmt.Errorf("set %s -> %s: %w", a.Key, a.Value, err)
				}
			}
			_, l := rootContext(log.Engine)
			l.Info("set %d local map entries from %s", len(aliases), args[2])
			return nil
		}
		if len(args) < 3 {
			return fmt.Errorf("usage: glbx cache map set <key> <value> | glbx cache map set --from <file>")
		}
		k, err := objstore.NewHash(args[1])
		if err != nil {
			return err
		}
		v, err := objstore.NewHash(args[2])
		if err != nil {
			return err
		}
		return store.Map.Set(k, v, false)
	case "check":
		if len(args) < 2 {
			return fmt.Errorf("usage: glbx cache map check <key>")
		}
		k, err := objstore.NewHash(args[1])
		if err != nil {
			return err
		}
		if store.Map.Has(k) {
			fmt.Println("exists")
		} else {
			fmt.Println("not found")
		}
		return nil
	case "delete":
		if len(args) < 2 {
			return fmt.Errorf("usage: glbx cache map delete <key>")
		}
		k, err := objstore.NewHash(args[1])
		if err != nil {
			return err
		}
		return store.Map.Delete(k)
	default:
		return fmt.Errorf("unknown map subcommand %q", args[0])
	}
}

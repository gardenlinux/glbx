package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/gardenlinux/glbx/internal/artifact"
	"github.com/gardenlinux/glbx/internal/build"
	"github.com/gardenlinux/glbx/internal/buildcfg"
	"github.com/gardenlinux/glbx/internal/log"
	"github.com/gardenlinux/glbx/internal/objstore"
)

func cmdGraph(args []string) error {
	fs := flag.NewFlagSet("graph", flag.ExitOnError)
	arch := fs.String("arch", buildcfg.HostArch(), "target architecture")
	cacheDir := fs.String("cache", "", "cache directory")
	confDir := fs.String("conf-dir", "", "configuration directory")
	stubPath := fs.String("stub", "", "path to exec_env_stub binary")
	outputFile := fs.String("output", "", "output file (default: stdout)")
	format := fs.String("format", "mermaid", "output format: mermaid or json")
	checkBuilt := fs.Bool("check-built", false, "with --format=json, add a per-node built map (true = the node's identity is present in $GLBX_REGISTRY)")
	gantt := fs.String("gantt", "", "render a mermaid gantt chart of the build run with this id (skips graph build)")
	inputs := fs.String("inputs", "", "print the exact set of object-store blobs a no-recurse build of the node with this Key reads, as JSON; \"-\" reads one Key per stdin line and answers each with one JSON line (every dependency must already be built)")
	fs.Parse(args)

	if *gantt != "" {
		return cmdGraphGantt(*cacheDir, *gantt, *outputFile)
	}

	var err error
	if *format != "mermaid" && *format != "json" {
		return fmt.Errorf("unknown format %q (want mermaid or json)", *format)
	}
	if *checkBuilt && *format != "json" {
		return fmt.Errorf("--check-built requires --format=json")
	}

	storeDir := *cacheDir
	if storeDir == "" {
		storeDir = objstore.DefaultRoot()
	}
	// The graph itself needs only the local store. Resolving input sets reads
	// dependency manifests, which on a cold cache live only on the registry, so
	// --inputs composes the pull-through store like build does.
	var store *objstore.Store
	if *inputs != "" {
		store, err = openStore(*cacheDir)
	} else {
		store, err = objstore.NewLocal(storeDir)
	}
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}

	confRoot := *confDir
	if confRoot == "" {
		confRoot = findConfDir()
	}
	if confRoot == "" {
		return fmt.Errorf("cannot find configuration directory; use --conf-dir")
	}

	graphResult, err := build.BuildGraph(build.GraphConfig{
		ConfDir:    confRoot,
		Arch:       *arch,
		Store:      store,
		StubPath:   *stubPath,
		ScratchDir: scratchDir(*cacheDir),
		ExtraKeys:  flagKeys(inputs),
	})
	if err != nil {
		return fmt.Errorf("build graph: %w", err)
	}
	canonicalizeKeys(graphResult, inputs)

	if *inputs != "" {
		return printInputBlobs(graphResult, store, *inputs)
	}

	var content string
	if *format == "json" {
		var builtStatus map[string]bool
		if *checkBuilt {
			builtStatus, err = checkBuiltStatus(graphResult.Graph)
			if err != nil {
				return err
			}
		}
		content, err = graphJSON(graphResult.Graph, *arch, builtStatus)
		if err != nil {
			return err
		}
	} else {
		content = "# Build Dependency Graph\n\n"
		content += fmt.Sprintf("Nodes: %d\n\n", graphResult.Graph.Len())
		content += "```mermaid\n"
		content += graphResult.Graph.Mermaid()
		content += "```\n"
	}

	if *outputFile != "" {
		if err := os.WriteFile(*outputFile, []byte(content), 0644); err != nil {
			return fmt.Errorf("write output file: %w", err)
		}
		_, l := rootContext(log.Engine)
		l.Info("graph written to %s", *outputFile)
	} else {
		fmt.Print(content)
	}

	return nil
}

// graphExport is the canonical serialized form of the dependency graph: nodes in
// stable topological order and built-from edges sorted deterministically. It
// records structure only (no identities), so it changes when the graph's shape
// changes, not on every source edit. Each node carries its Key (the unique build
// handle, used by edges and BuiltStatus), its ShortName (a display label) and its
// GroupKey (a coarser label grouping related nodes, e.g. all binaries of a source
// package — used for human-facing collation such as CI job names) and its Arch
// (the target architecture the node builds for).
// BuiltStatus is populated only by --check-built and is omitted otherwise,
// keeping the plain export stable.
type graphExport struct {
	Nodes       []graphExportNode `json:"nodes"`
	Edges       []graphExportEdge `json:"edges"`
	BuiltStatus map[string]bool   `json:"builtStatus,omitempty"`
}

type graphExportNode struct {
	Key       string `json:"key"`
	ShortName string `json:"shortName"`
	GroupKey  string `json:"groupKey"`
	Arch      string `json:"arch"`
}

type graphExportEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// graphJSON renders the graph as deterministic, machine-readable JSON with a
// trailing newline. builtStatus, when non-nil, is attached as the per-node
// built map keyed by node Key.
func graphJSON(g *artifact.Graph, arch string, builtStatus map[string]bool) (string, error) {
	order := g.StableTopologicalOrder()
	nodes := make([]graphExportNode, len(order))
	for i, a := range order {
		nodes[i] = graphExportNode{Key: a.Key(), ShortName: a.ShortName(), GroupKey: a.GroupKey(), Arch: arch}
	}
	edges := g.Edges()
	exp := graphExport{Nodes: nodes, Edges: make([]graphExportEdge, len(edges)), BuiltStatus: builtStatus}
	for i, e := range edges {
		exp.Edges[i] = graphExportEdge{From: e.From, To: e.To}
	}
	b, err := json.MarshalIndent(exp, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal graph: %w", err)
	}
	return string(b) + "\n", nil
}

// checkBuiltStatus reports, per node Key, whether that node's identity is
// already present in the configured registry (a map/<identity> tag exists). It
// probes the registry directly — not a pull-through — so it is a pure set of
// existence checks that fetches nothing. With no registry configured every node
// is reported not-built.
func checkBuiltStatus(g *artifact.Graph) (map[string]bool, error) {
	status := make(map[string]bool, g.Len())

	ref, insecure := registryFromEnv()
	if ref == "" {
		for _, key := range g.Keys() {
			status[key] = false
		}
		return status, nil
	}

	registry, err := objstore.NewRegistry(ref, insecure)
	if err != nil {
		return nil, fmt.Errorf("open registry: %w", err)
	}

	for _, key := range g.Keys() {
		a := g.Find(key)
		identity, err := a.Identity()
		if err != nil {
			return nil, fmt.Errorf("identity for %s: %w", key, err)
		}
		// Probe, not Has: a registry that fails to answer (throttling, 5xx)
		// must fail the check loudly, not report the node unbuilt and
		// trigger a silent rebuild.
		built, err := objstore.Probe(registry.Map, identity)
		if err != nil {
			return nil, fmt.Errorf("check built %s: %w", key, err)
		}
		status[key] = built
	}
	return status, nil
}

func cmdGraphGantt(cacheDir, runID, outputFile string) error {
	store, err := openStore(cacheDir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	rec, err := artifact.LoadRunRecord(store, runID)
	if err != nil {
		return err
	}
	tracker := artifact.TrackerFromRun(store, rec)

	mermaid := tracker.Gantt()

	content := "# Build Timeline\n\n"
	content += "```mermaid\n"
	content += mermaid
	content += "```\n"

	if outputFile != "" {
		if err := os.WriteFile(outputFile, []byte(content), 0644); err != nil {
			return fmt.Errorf("write output file: %w", err)
		}
		_, l := rootContext(log.Engine)
		l.Info("gantt written to %s", outputFile)
	} else {
		fmt.Print(content)
	}

	return nil
}

// inputBlobsJSON is one answer of `graph --inputs`: the node Key and either its
// sorted input blob hashes or the error that prevented resolving them.
type inputBlobsJSON struct {
	Key   string   `json:"key"`
	Blobs []string `json:"blobs"`
	Error string   `json:"error,omitempty"`
}

// printInputBlobs answers `graph --inputs`. With a Key it prints that node's
// input set as one JSON object and fails if it cannot be resolved. With "-" it
// serves a stream: one Key per stdin line, one JSON line per Key on stdout
// (flushed immediately), resolution errors reported in-band, until EOF. The
// stream form lets a long-lived caller reuse one graph construction.
func printInputBlobs(gr *build.GraphResult, store *objstore.Store, keyArg string) error {
	answer := func(key string) inputBlobsJSON {
		res := inputBlobsJSON{Key: key, Blobs: []string{}}
		blobs, err := gr.InputBlobs(store, key)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		for _, h := range blobs {
			res.Blobs = append(res.Blobs, h.String())
		}
		return res
	}
	enc := json.NewEncoder(os.Stdout)
	if keyArg != "-" {
		res := answer(keyArg)
		if res.Error != "" {
			return fmt.Errorf("inputs of %s: %s", keyArg, res.Error)
		}
		return enc.Encode(res)
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		key := strings.TrimSpace(scanner.Text())
		if key == "" {
			continue
		}
		if err := enc.Encode(answer(key)); err != nil {
			return err
		}
	}
	return scanner.Err()
}

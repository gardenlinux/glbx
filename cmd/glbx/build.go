package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"

	"github.com/gardenlinux/glbx/internal/artifact"
	"github.com/gardenlinux/glbx/internal/build"
	"github.com/gardenlinux/glbx/internal/buildcfg"
	"github.com/gardenlinux/glbx/internal/log"
	"github.com/gardenlinux/glbx/internal/objstore"
	"github.com/gardenlinux/glbx/internal/taskui"
	"golang.org/x/term"
)

func cmdBuild(args []string) error {
	if len(args) >= 1 && args[0] == "--view-logs" {
		return cmdBuildViewLogs(args[1:])
	}
	if len(args) >= 1 && args[0] == "--check-reproducible" {
		return cmdBuildCheckReproducible(args[1:])
	}

	defaultJobs := int(math.Sqrt(float64(runtime.NumCPU())))

	fs := flag.NewFlagSet("build", flag.ExitOnError)
	arch := fs.String("arch", buildcfg.HostArch(), "target architecture")
	jobs := fs.Int("jobs", defaultJobs, "parallel jobs")
	cacheDir := fs.String("cache", "", "cache directory")
	confDir := fs.String("conf-dir", "", "configuration directory")
	stubPath := fs.String("stub", "", "path to exec_env_stub binary")
	invalidate := fs.String("invalidate", "", "delete the map entry for the target with this Key (e.g. rootfs:base:amd64 or image:base-ext4:amd64) and exit")
	printID := fs.String("print-id", "", "print the identity (map key) of the target with this Key (e.g. rootfs:base:amd64 or image:base-ext4:amd64) and exit")
	listOutputs := fs.String("list-outputs", "", "print the output names of the already-built target with this Key (e.g. rootfs:base:amd64 or image:base-ext4:amd64) and exit")
	outputPath := fs.String("output-path", "", "print the cache path of one named output of the already-built target with this Key; the output name is a positional argument")
	target := fs.String("target", "", "build only the node with this Key (e.g. rootfs:base:amd64 or image:base-ext4:amd64); other nodes must resolve from cache")
	noRecurse := fs.Bool("no-recurse", false, "require every non-target node to resolve from cache; a miss is a hard error")
	stream := fs.Bool("stream", false, "forward the target's logs live to the console instead of the task UI (requires --target and --no-recurse)")
	resultPath := fs.String("result", "", "with --target, write the target's machine-readable outcome (state, identity, manifest, log blob) as JSON to this file")
	// --check-reproducible and --view-logs are modes dispatched above, before this
	// flagset parses; they are registered here only so `build --help` lists them.
	fs.Bool("check-reproducible", false, "rebuild already-built targets and check each reproduces its cached output; writes a JSON report to --report (honors --target, --jobs)")
	fs.Bool("view-logs", false, "review stored build logs instead of building; see --view-logs --help")
	fs.Parse(args)

	if *jobs <= 0 {
		*jobs = defaultJobs
	}

	storeDir := *cacheDir
	store, err := openStore(storeDir)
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

	ctx, l := rootContext(log.Engine)

	keyFlags := []*string{printID, invalidate, listOutputs, outputPath, target}
	graphResult, err := build.BuildGraph(build.GraphConfig{
		ConfDir:    confRoot,
		Arch:       *arch,
		Store:      store,
		StubPath:   *stubPath,
		ScratchDir: scratchDir(storeDir),
		ExtraKeys:  flagKeys(keyFlags...),
	})
	if err != nil {
		return fmt.Errorf("build graph: %w", err)
	}
	canonicalizeKeys(graphResult, keyFlags...)

	if *printID != "" {
		a := graphResult.Graph.Find(*printID)
		if a == nil {
			return fmt.Errorf("no artifact with Key %q in graph", *printID)
		}
		identity, err := a.Identity()
		if err != nil {
			return fmt.Errorf("compute identity for %s: %w", *printID, err)
		}
		fmt.Println(identity)
		return nil
	}

	if *invalidate != "" {
		a := graphResult.Graph.Find(*invalidate)
		if a == nil {
			return fmt.Errorf("no artifact with Key %q in graph", *invalidate)
		}
		identity, err := a.Identity()
		if err != nil {
			return fmt.Errorf("compute identity for %s: %w", *invalidate, err)
		}
		if !store.Map.Has(identity) {
			l.Info("no map entry for %s (identity %s) — nothing to invalidate", *invalidate, identity)
			return nil
		}
		if err := store.Map.Delete(identity); err != nil {
			return fmt.Errorf("delete map entry %s: %w", identity, err)
		}
		l.Info("invalidated %s (identity %s)", *invalidate, identity)
		return nil
	}

	if *listOutputs != "" {
		a := graphResult.Graph.Find(*listOutputs)
		if a == nil {
			return fmt.Errorf("no artifact with Key %q in graph", *listOutputs)
		}
		outputs, err := artifact.ResolveOutputs(a, store)
		if err != nil {
			return err
		}
		for _, o := range outputs {
			fmt.Println(o.Name)
		}
		return nil
	}

	if *outputPath != "" {
		if len(fs.Args()) != 1 {
			return fmt.Errorf("--output-path requires exactly one output name as a positional argument")
		}
		name := fs.Args()[0]
		a := graphResult.Graph.Find(*outputPath)
		if a == nil {
			return fmt.Errorf("no artifact with Key %q in graph", *outputPath)
		}
		outputs, err := artifact.ResolveOutputs(a, store)
		if err != nil {
			return err
		}
		for _, o := range outputs {
			if o.Name == name {
				path, err := store.Blobs.Path(o.Hash)
				if err != nil {
					return fmt.Errorf("resolve path for output %q of %s: %w", name, *outputPath, err)
				}
				fmt.Println(path)
				return nil
			}
		}
		return fmt.Errorf("%s has no output named %q", *outputPath, name)
	}

	l.Info("graph: %d nodes", graphResult.Graph.Len())

	if *target != "" {
		if graphResult.Graph.Find(*target) == nil {
			return fmt.Errorf("no artifact with Key %q in graph", *target)
		}
	} else if *noRecurse {
		return fmt.Errorf("--no-recurse requires --target")
	}

	if *stream && (*target == "" || !*noRecurse) {
		return fmt.Errorf("--stream requires --target and --no-recurse")
	}
	if *resultPath != "" && *target == "" {
		return fmt.Errorf("--result requires --target")
	}

	engine := artifact.NewEngine(graphResult.Graph, store, *jobs)
	if *target != "" {
		engine.SetScope(*target, *noRecurse)
	}
	engine.SetStream(*stream)
	results, err := engine.RunWithUI(ctx)
	if err != nil {
		return fmt.Errorf("run engine: %w", err)
	}

	// With a single target, only the target's own result decides success: the
	// engine still walks the whole graph, so unrelated nodes that cannot resolve
	// from cache under --no-recurse report errors that are not this job's
	// concern. A real missing dependency still fails the target, because the
	// engine skips a node whose dependency was absent.
	if *target != "" {
		var targetResult *artifact.BuildResult
		for i := range results {
			if results[i].Artifact.Key() == *target {
				targetResult = &results[i]
				break
			}
		}
		if targetResult == nil {
			return fmt.Errorf("target %s produced no result", *target)
		}
		if *resultPath != "" {
			if err := writeBuildResult(*resultPath, store, engine, targetResult); err != nil {
				return fmt.Errorf("write result: %w", err)
			}
		}
		if targetResult.Err != nil {
			return fmt.Errorf("%s: %w", *target, targetResult.Err)
		}
		return nil
	}

	var failed int
	for _, r := range results {
		if r.Err != nil {
			failed++
		}
	}

	// Print each rootfs variant's identity — the handle exec-chroot consumes —
	// then each image's identity.
	for _, rootfs := range graphResult.Rootfs {
		id, idErr := rootfs.Identity()
		if idErr != nil {
			continue
		}
		l.Info("%s identity: %s", rootfs.ShortName(), id)
	}
	for _, img := range graphResult.Images {
		id, idErr := img.Identity()
		if idErr != nil {
			continue
		}
		l.Info("%s identity: %s", img.ShortName(), id)
	}

	if failed > 0 {
		return fmt.Errorf("%d artifact(s) failed", failed)
	}
	return nil
}

// cmdBuildViewLogs renders stored build logs. Without --run or --report it works
// from the current configuration tree: each node's state comes from whether its
// output manifest exists (built → green, log-but-no-manifest → failed, neither →
// pending) and its log is loaded from the cache by identity. With --run <id> the
// node list, states, and logs all come from a recorded run instead; with --report
// <file> they come from a reproducibility report (match → green, mismatch or
// error → red), its per-node log loaded by the blob hash the report records. A
// positional <target> prints that one node's log and exits; --engine-logs (only
// with --run) prints the run's engine narrative.
func cmdBuildViewLogs(args []string) error {
	fs := flag.NewFlagSet("build --view-logs", flag.ExitOnError)
	arch := fs.String("arch", buildcfg.HostArch(), "target architecture")
	cacheDir := fs.String("cache", "", "cache directory")
	confDir := fs.String("conf-dir", "", "configuration directory")
	stubPath := fs.String("stub", "", "path to exec_env_stub binary")
	runID := fs.String("run", "", "view logs recorded under this build run id")
	reportPath := fs.String("report", "", "view logs recorded in this reproducibility report (from build --check-reproducible)")
	engineLogs := fs.Bool("engine-logs", false, "print the run's engine scheduling log (requires --run)")
	fs.Parse(args)

	var target string
	if rest := fs.Args(); len(rest) == 1 {
		target = rest[0]
	} else if len(rest) > 1 {
		return fmt.Errorf("--view-logs takes at most one target name")
	}

	if *runID != "" && *reportPath != "" {
		return fmt.Errorf("--run and --report are mutually exclusive")
	}

	store, err := openStore(*cacheDir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}

	if *engineLogs && *runID == "" {
		return fmt.Errorf("--engine-logs requires --run")
	}

	if *reportPath != "" {
		return viewReportLogs(store, *reportPath, target)
	}
	if *runID != "" {
		return viewRunLogs(store, *runID, target, *engineLogs)
	}
	return viewTreeLogs(store, *confDir, *arch, *stubPath, target)
}

// viewTreeLogs renders logs for the current tree. With a target it prints that
// node's log; otherwise it shows the interactive overview over every node.
func viewTreeLogs(store *objstore.Store, confDir, arch, stubPath, target string) error {
	confRoot := confDir
	if confRoot == "" {
		confRoot = findConfDir()
	}
	if confRoot == "" {
		return fmt.Errorf("cannot find configuration directory; use --conf-dir")
	}

	graphResult, err := build.BuildGraph(build.GraphConfig{
		ConfDir:    confRoot,
		Arch:       arch,
		Store:      store,
		StubPath:   stubPath,
		ScratchDir: scratchDir(""),
		ExtraKeys:  flagKeys(&target),
	})
	if err != nil {
		return fmt.Errorf("build graph: %w", err)
	}
	canonicalizeKeys(graphResult, &target)
	graph := graphResult.Graph

	if target != "" {
		a := graph.Find(target)
		if a == nil {
			return fmt.Errorf("no artifact with Key %q in graph", target)
		}
		buf := log.NewBufferTarget()
		if err := artifact.LoadNodeLog(store, a, buf); err != nil {
			return fmt.Errorf("no log for %s: %w", target, err)
		}
		log.PrintBuffer(buf)
		return nil
	}

	tracker := taskui.NewTaskTracker()
	for _, key := range graph.Keys() {
		a := graph.Find(key)
		t := tracker.Add(key)
		// A present output manifest means the node is built (success). Otherwise
		// a stored log means a failed attempt, and no log means the node was
		// never built on this tree. In every case load whatever log exists so a
		// selected node shows its output; a success node whose log was never
		// recorded stays empty.
		built := false
		if _, err := artifact.ResolveOutputs(a, store); err == nil {
			built = true
		}
		hasLog := artifact.LoadNodeLog(store, a, t.Log) == nil
		switch {
		case built:
			t.SetState(taskui.Success)
		case hasLog:
			t.SetState(taskui.Failed)
		}
	}
	return showLogOverview(tracker)
}

// viewRunLogs renders logs from a recorded run. With a target it prints that
// node's log; with engineLogs it prints the run's engine narrative; otherwise it
// shows the interactive overview over the run's nodes.
func viewRunLogs(store *objstore.Store, runID, target string, engineLogs bool) error {
	rec, err := artifact.LoadRunRecord(store, runID)
	if err != nil {
		return err
	}

	if engineLogs {
		buf := log.NewBufferTarget()
		if rec.EngineLog.IsZero() {
			return fmt.Errorf("run %s recorded no engine log", runID)
		}
		if err := artifact.LoadLogBlob(store, rec.EngineLog, buf); err != nil {
			return fmt.Errorf("load engine log for run %s: %w", runID, err)
		}
		log.PrintBuffer(buf)
		return nil
	}

	if target != "" {
		for _, n := range rec.Nodes {
			if n.Key != target {
				continue
			}
			if n.Log.IsZero() {
				return fmt.Errorf("run %s recorded no log for %s", runID, target)
			}
			buf := log.NewBufferTarget()
			if err := artifact.LoadLogBlob(store, n.Log, buf); err != nil {
				return fmt.Errorf("load log for %s: %w", target, err)
			}
			log.PrintBuffer(buf)
			return nil
		}
		return fmt.Errorf("run %s has no node %q", runID, target)
	}

	tracker := artifact.TrackerFromRun(store, rec)
	return showLogOverview(tracker)
}

// viewReportLogs renders logs from a reproducibility report. With a target it
// prints that node's log; otherwise it shows the interactive overview over the
// report's nodes, green for a reproduced node and red for a mismatch or rebuild
// failure — the same view the check produced live.
func viewReportLogs(store *objstore.Store, reportPath, target string) error {
	rep, err := loadReproReport(reportPath)
	if err != nil {
		return err
	}

	if target != "" {
		for _, n := range rep.Nodes {
			if n.Key != target {
				continue
			}
			if n.Log == "" {
				return fmt.Errorf("report %s recorded no log for %s", reportPath, target)
			}
			h, err := objstore.NewHash(n.Log)
			if err != nil {
				return fmt.Errorf("node %s: invalid log hash %q: %w", target, n.Log, err)
			}
			buf := log.NewBufferTarget()
			if err := artifact.LoadLogBlob(store, h, buf); err != nil {
				return fmt.Errorf("load log for %s: %w", target, err)
			}
			log.PrintBuffer(buf)
			return nil
		}
		return fmt.Errorf("report %s has no node %q", reportPath, target)
	}

	tracker, err := trackerFromReport(store, rep)
	if err != nil {
		return err
	}
	return showLogOverview(tracker)
}

// showLogOverview runs the interactive overview over a populated tracker: a list
// of nodes whose per-node log prints on selection. Non-interactive callers get
// the plain one-shot list.
func showLogOverview(tracker *taskui.TaskTracker) error {
	if !term.IsTerminal(int(os.Stderr.Fd())) {
		tracker.PrintPlain()
		return nil
	}

	overview := taskui.NewTaskOverview(tracker)
	overview.OnEnter = func(task *taskui.Task, stop <-chan struct{}) {
		fmt.Fprintf(os.Stderr, "--- logs: %s (press q to return) ---\n", task.Name)
		printer := log.NewLogPrinter(task.Log)
		printer.Run()

		done := make(chan struct{})
		go func() {
			buf := make([]byte, 1)
			for {
				n, err := os.Stdin.Read(buf)
				if err != nil {
					break
				}
				if n == 1 && buf[0] == 'q' {
					break
				}
			}
			close(done)
		}()

		select {
		case <-done:
		case <-stop:
		}
		printer.Stop()
		fmt.Fprintf(os.Stderr, "--- end logs ---\n")
	}
	overview.Show()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	<-sig

	overview.Hide()
	return nil
}

// buildResultJSON is the machine-readable outcome of a single-target build
// (`build --target K --result FILE`). State is "success" (built now), "cached"
// (already built, nothing ran) or "failed". Manifest is the output manifest of a
// successful or cached build. Log is the hash of the build-log blob recorded
// for this attempt (also for a failure); it is omitted when none was stored.
type buildResultJSON struct {
	Key      string `json:"key"`
	Identity string `json:"identity,omitempty"`
	State    string `json:"state"`
	Manifest string `json:"manifest,omitempty"`
	Log      string `json:"log,omitempty"`
	Error    string `json:"error,omitempty"`
}

func writeBuildResult(path string, store *objstore.Store, engine *artifact.Engine, r *artifact.BuildResult) error {
	key := r.Artifact.Key()
	res := buildResultJSON{Key: key}
	if id, err := r.Artifact.Identity(); err == nil {
		res.Identity = id.String()
	}
	switch {
	case r.Err != nil:
		res.State = "failed"
		res.Error = r.Err.Error()
	case r.Cached:
		res.State = "cached"
	default:
		res.State = "success"
	}
	if r.Err == nil {
		if m, _, err := r.Artifact.OutputRefs(store); err == nil {
			res.Manifest = m.String()
		}
	}
	if rec := engine.LastRun(); rec != nil {
		for _, n := range rec.Nodes {
			if n.Key == key && !n.Log.IsZero() {
				res.Log = n.Log.String()
			}
		}
	}
	data, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'))
}

// writeFileAtomic writes data to path via a temp file in the same directory and
// a rename, so a reader never observes a partial file.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".glbx-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

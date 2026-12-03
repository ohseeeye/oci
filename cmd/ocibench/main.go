package main

import (
	"context"
	"errors"
	"expvar"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/ociclient"
	"github.com/ohseeeye/oci/ocimem"
	"github.com/ohseeeye/oci/ociserver"
	"github.com/ohseeeye/oci/pkg/ocibench"
)

func main() {
	if err := main1(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "ocibench: %v\n", err)
		os.Exit(1)
	}
}

func main1(args []string) error {
	if len(args) == 0 {
		printUsage()
		return errors.New("missing subcommand")
	}

	switch args[0] {
	case "run":
		return runCmd(args[1:])
	case "list":
		return listCmd()
	case "compare":
		return compareCmd(args[1:])
	case "-h", "--help", "help":
		printUsage()
		return nil
	default:
		printUsage()
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func printUsage() {
	fmt.Fprint(os.Stderr, `usage: ocibench <command> [flags]

Commands:
  run       Run benchmark scenarios against an OCI registry
  list      List available built-in benchmark scenarios
  compare   Compare two summary.json benchmark reports
`)
}

func listCmd() error {
	for _, sc := range ocibench.BuiltinScenarios(ocibench.ScenarioOptions{}) {
		fmt.Printf("%-20s %s\n", sc.Name(), sc.Description())
	}
	return nil
}

func runCmd(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	target := fs.String("target", "builtin", `registry target ("http://localhost:5000", "localhost:5000", or "builtin" for in-process ociserver+ocimem)`)
	pprofURL := fs.String("pprof", "", `optional pprof/metrics base URL (e.g. "http://localhost:5001")`)
	scenariosFlag := fs.String("scenarios", "all", `comma-separated scenario names or "all"`)
	concurrency := fs.Int("concurrency", 8, "number of concurrent workers")
	duration := fs.Duration("duration", 10*time.Second, "measurement duration per scenario")
	warmup := fs.Duration("warmup", 2*time.Second, "warmup duration per scenario (negative to disable)")
	blobSize := fs.Int("blob-size", 1024*1024, "blob size in bytes for large/chunked blob push scenarios")
	tagCount := fs.Int("tag-count", 200, "number of tags to seed for tag-list scenario")
	referrerCount := fs.Int("referrer-count", 16, "number of referrer manifests to seed for referrers scenario")
	outDir := fs.String("out", "", "output directory for summary.json and captured profiles")
	repoPrefix := fs.String("repo-prefix", "ocibench", "repository prefix for benchmark data")
	seed := fs.Int64("seed", 42, "deterministic PRNG seed")
	insecure := fs.Bool("insecure", false, "use HTTP instead of HTTPS (auto-enabled for http:// or localhost)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if *target == "" {
		*target = "builtin"
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var (
		reg        oci.Registry
		targetName string
		debugURL   = *pprofURL
		cleanup    = func() {}
	)

	if *target == "builtin" {
		srvReg, addr, dbgURL, closeFn, err := startBuiltinRegistry(ctx, *concurrency)
		if err != nil {
			return err
		}
		cleanup = closeFn
		reg = srvReg
		targetName = fmt.Sprintf("builtin(ociserver+ocimem@%s)", addr)
		if debugURL == "" {
			debugURL = dbgURL
		}
		fmt.Fprintf(os.Stderr, "started builtin ociserver on %s (pprof on %s)\n", addr, dbgURL)
	} else {
		client, display, err := newClient(*target, *insecure, *concurrency)
		if err != nil {
			return err
		}
		reg = client
		targetName = display
	}
	defer cleanup()

	var profiler ocibench.Profiler
	if debugURL != "" {
		profiler = ocibench.NewPprofProfiler(debugURL)
	}

	scOpts := ocibench.ScenarioOptions{
		LargeBlobSize: *blobSize,
		TagCount:      *tagCount,
		ReferrerCount: *referrerCount,
	}
	scenarios, err := ocibench.ScenariosByName(scOpts, strings.Split(*scenariosFlag, ","))
	if err != nil {
		return err
	}

	runner, err := ocibench.NewRunner(ocibench.Config{
		Target:      reg,
		TargetName:  targetName,
		RepoPrefix:  *repoPrefix,
		Concurrency: *concurrency,
		Duration:    *duration,
		Warmup:      *warmup,
		Seed:        *seed,
		Profiler:    profiler,
		OutDir:      *outDir,
		Progress:    os.Stderr,
	})
	if err != nil {
		return err
	}

	report, err := runner.Run(ctx, scenarios...)
	if err != nil {
		return err
	}

	fmt.Println()
	if err := ocibench.FormatTable(os.Stdout, report); err != nil {
		return err
	}
	if *outDir != "" {
		fmt.Printf("\nSaved report to %s\n", filepath.Join(*outDir, "summary.json"))
	}
	return nil
}

func compareCmd(args []string) error {
	if len(args) != 2 {
		return errors.New("usage: ocibench compare <baseline-summary.json> <candidate-summary.json>")
	}
	base, err := ocibench.LoadReport(args[0])
	if err != nil {
		return fmt.Errorf("load baseline: %w", err)
	}
	cand, err := ocibench.LoadReport(args[1])
	if err != nil {
		return fmt.Errorf("load candidate: %w", err)
	}
	comps := ocibench.Compare(base, cand)
	if len(comps) == 0 {
		return errors.New("no matching scenarios found between baseline and candidate reports")
	}
	if err := ocibench.FormatComparison(os.Stdout, base.Target, cand.Target, comps); err != nil {
		return err
	}

	baseDir := filepath.Dir(args[0])
	candDir := filepath.Dir(args[1])
	var diffHints []string
	for _, c := range comps {
		bp := filepath.Join(baseDir, "profiles", c.Scenario, "cpu.pprof")
		cp := filepath.Join(candDir, "profiles", c.Scenario, "cpu.pprof")
		if fileExists(bp) && fileExists(cp) {
			diffHints = append(diffHints, fmt.Sprintf("  go tool pprof -top -diff_base %s %s", bp, cp))
		}
	}
	if len(diffHints) > 0 {
		fmt.Println("\nProfile diffs:")
		for _, h := range diffHints {
			fmt.Println(h)
		}
	}
	return nil
}

func newClient(rawTarget string, insecure bool, concurrency int) (*ociclient.Client, string, error) {
	host := rawTarget
	display := rawTarget
	if strings.Contains(rawTarget, "://") {
		u, err := url.Parse(rawTarget)
		if err != nil {
			return nil, "", fmt.Errorf("parse target %q: %w", rawTarget, err)
		}
		if u.Host == "" {
			return nil, "", fmt.Errorf("target %q has empty host", rawTarget)
		}
		host = u.Host
		if u.Scheme == "http" {
			insecure = true
		}
	} else if strings.HasPrefix(host, "localhost:") || host == "localhost" || strings.HasPrefix(host, "127.0.0.1:") {
		insecure = true
	}

	var transport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	} else {
		transport = &http.Transport{}
	}
	poolSize := max(concurrency*2, 64)
	transport.MaxIdleConns = max(poolSize*2, 128)
	transport.MaxIdleConnsPerHost = poolSize

	client, err := ociclient.New(host, &ociclient.Options{
		Insecure:  insecure,
		Transport: transport,
		UserAgent: "ohseeeye/ocibench",
	})
	if err != nil {
		return nil, "", err
	}
	return client, display, nil
}

func startBuiltinRegistry(ctx context.Context, concurrency int) (oci.Registry, string, string, func(), error) {
	regSrv, err := ociserver.New(ocimem.New(), nil)
	if err != nil {
		return nil, "", "", nil, err
	}
	var lc net.ListenConfig
	regLn, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", "", nil, err
	}
	httpSrv := &http.Server{
		Handler:           regSrv,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = httpSrv.Serve(regLn)
	}()

	debugMux := newDebugMux()

	dbgLn, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		_ = httpSrv.Close()
		return nil, "", "", nil, err
	}
	dbgSrv := &http.Server{
		Handler:           debugMux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = dbgSrv.Serve(dbgLn)
	}()

	client, _, err := newClient("http://"+regLn.Addr().String(), true, concurrency)
	if err != nil {
		_ = httpSrv.Close()
		_ = dbgSrv.Close()
		return nil, "", "", nil, err
	}

	cleanup := func() {
		_ = httpSrv.Close()
		_ = dbgSrv.Close()
	}
	return client, regLn.Addr().String(), "http://" + dbgLn.Addr().String(), cleanup, nil
}

func newDebugMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	mux.Handle("/debug/vars", expvar.Handler())
	return mux
}

func fileExists(path string) bool {
	info, err := os.Stat(filepath.Clean(path)) // #nosec G703 -- path is derived from user-supplied CLI report path
	return err == nil && !info.IsDir()
}

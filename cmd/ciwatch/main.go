package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Dvorinka/ciwatch/internal"
)

// version is stamped at release: -ldflags "-X main.version=v0.1.0".
var version = "dev"

const usage = `ciwatch — CI companion for coding agents

usage:
  ciwatch wait      [--run <id>] [--ref <name>] [--pr <n>] [--job <name>]
                [--backend github|kern] [--kern-url <url>] [--kern-token-file <path>] [--project <slug>]
                [--timeout 45m] [--rerun-flaky] [--notify]
                [--artifact <path>]... [--json]
  ciwatch push      [--tag <v> | HEAD] [--cancel-superseded] [wait flags]
  ciwatch status    [--ref <name> | --pr <n>] [--backend github|kern] [--json]
  ciwatch preflight [--base <ref>] [--files a.go,b.ts] [--all] [--json]
  ciwatch history   [--job <name>] [--failures] [--json]
  ciwatch version
  ciwatch completion <bash|zsh|fish>

exit codes: 0 ok · 1 non-gating warnings · 2 gating failure/blocked ·
            3 verify/artifact gate failed · 4 timeout · 5 operational error
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(5)
	}
	if os.Args[1] == "version" || os.Args[1] == "--version" || os.Args[1] == "-version" {
		fmt.Println("ciwatch", version)
		return
	}
	if os.Args[1] == "completion" {
		if len(os.Args) < 3 {
			fmt.Fprint(os.Stderr, usage)
			os.Exit(5)
		}
		if os.Args[2] == "--help" || os.Args[2] == "-h" {
			fmt.Print(usage)
			return
		}
		s, err := internal.Completion(os.Args[2])
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(5)
		}
		fmt.Print(s)
		return
	}
	args := os.Args[2:]
	var code int
	switch os.Args[1] {
	case "wait":
		code = cmdWait(args)
	case "push":
		code = cmdPush(args)
	case "status":
		code = cmdStatus(args)
	case "preflight":
		code = cmdPreflight(args)
	case "history":
		code = cmdHistory(args)
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n%s", os.Args[1], usage)
		code = 5
	}
	os.Exit(code)
}

func waitFlags(fs *flag.FlagSet, w *internal.WaitOpts) {
	fs.Int64Var(&w.RunID, "run", 0, "run id (default: newest for ref/HEAD)")
	fs.StringVar(&w.Ref, "ref", "", "branch or tag (default: HEAD)")
	fs.IntVar(&w.PR, "pr", 0, "resolve run for this PR's head commit")
	fs.StringVar(&w.Job, "job", "", "wait on a single job")
	fs.StringVar(&w.Gate, "gate", "", "deploy-path gate job override")
	fs.DurationVar(&w.Timeout, "timeout", 45*time.Minute, "max wait")
	fs.BoolVar(&w.RerunFlaky, "rerun-flaky", false, "rerun once on transient failure")
	fs.BoolVar(&w.Notify, "notify", false, "desktop notification on finish")
	fs.BoolVar(&w.JSON, "json", false, "structured output")
	fs.Var((*strList)(&w.Artifacts), "artifact", "artifact file to verify (repeatable)")
}

type strList []string

func (s *strList) String() string     { return strings.Join(*s, ",") }
func (s *strList) Set(v string) error { *s = append(*s, v); return nil }

func parseFlags(fs *flag.FlagSet, args []string) (int, bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, false
		}
		return 5, false
	}
	return 0, true
}

func cmdWait(args []string) int {
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	var w internal.WaitOpts
	var b backendOpts
	waitFlags(fs, &w)
	backendFlags(fs, &b)
	if code, ok := parseFlags(fs, args); !ok {
		return code
	}
	api, cfg, err := setup(b)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 5
	}
	return internal.Wait(api, cfg, w, os.Stdout)
}

func cmdStatus(args []string) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	var w internal.WaitOpts
	var b backendOpts
	fs.StringVar(&w.Ref, "ref", "", "branch or tag")
	fs.Int64Var(&w.RunID, "run", 0, "run id")
	fs.IntVar(&w.PR, "pr", 0, "resolve run for this PR's head commit")
	fs.StringVar(&w.Gate, "gate", "", "gate job override")
	fs.BoolVar(&w.JSON, "json", false, "structured output")
	backendFlags(fs, &b)
	if code, ok := parseFlags(fs, args); !ok {
		return code
	}
	api, cfg, err := setup(b)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 5
	}
	return internal.Status(api, cfg, w, os.Stdout)
}

func cmdPush(args []string) int {
	fs := flag.NewFlagSet("push", flag.ContinueOnError)
	var p internal.PushOpts
	var b backendOpts
	fs.StringVar(&p.Tag, "tag", "", "push a tag instead of HEAD")
	fs.BoolVar(&p.CancelSuperseded, "cancel-superseded", false,
		"cancel older in-progress runs for this sha")
	waitFlags(fs, &p.Wait)
	backendFlags(fs, &b)
	if code, ok := parseFlags(fs, args); !ok {
		return code
	}
	api, cfg, err := setup(b)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 5
	}
	return internal.Push(api, cfg, p, os.Stdout)
}

func cmdPreflight(args []string) int {
	fs := flag.NewFlagSet("preflight", flag.ContinueOnError)
	var p internal.PreflightOpts
	var files string
	fs.StringVar(&p.Base, "base", "", "diff base (default: origin/HEAD)")
	fs.StringVar(&files, "files", "", "comma-separated changed files (overrides git diff)")
	fs.BoolVar(&p.All, "all", false, "run all checks even after a failure")
	fs.BoolVar(&p.JSON, "json", false, "structured output")
	if code, ok := parseFlags(fs, args); !ok {
		return code
	}
	if files != "" {
		p.Files = strings.Split(files, ",")
	}
	cfg, err := internal.LoadConfig(".")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 5
	}
	return internal.Preflight(cfg, p, os.Stdout)
}

func cmdHistory(args []string) int {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	var h internal.HistoryOpts
	fs.StringVar(&h.Job, "job", "", "filter to one job")
	fs.BoolVar(&h.Failures, "failures", false, "list failures only")
	fs.BoolVar(&h.JSON, "json", false, "structured output")
	if code, ok := parseFlags(fs, args); !ok {
		return code
	}
	return internal.History(h, os.Stdout)
}

type backendOpts struct {
	Backend       string
	KernURL       string
	KernTokenFile string
	Project       string
}

func backendFlags(fs *flag.FlagSet, b *backendOpts) {
	fs.StringVar(&b.Backend, "backend", "", "CI backend override (github or kern)")
	fs.StringVar(&b.KernURL, "kern-url", "", "KERN control-plane URL override")
	fs.StringVar(&b.KernTokenFile, "kern-token-file", "", "file containing KERN token")
	fs.StringVar(&b.Project, "project", "", "KERN project slug override")
}

// setup wires the configured CI backend API (GitHub Actions or KERN) and .ciwatch.yml config.
func setup(b backendOpts) (internal.API, internal.Config, error) {
	cfg, err := internal.LoadConfig(".")
	if err != nil {
		return nil, cfg, err
	}
	backend := strings.ToLower(strings.TrimSpace(b.Backend))
	if backend == "" {
		backend = cfg.Backend
	}
	if backend == "" {
		backend = strings.ToLower(strings.TrimSpace(os.Getenv("CIWATCH_BACKEND")))
	}
	if backend == "" {
		backend = "github"
	}
	switch backend {
	case "github":
		api, err := internal.NewGH()
		if err != nil {
			return nil, cfg, err
		}
		return api, cfg, nil
	case "kern":
		kernURL := firstNonEmpty(b.KernURL, cfg.KernURL)
		tokenFile := firstNonEmpty(b.KernTokenFile, cfg.KernTokenFile)
		project := firstNonEmpty(b.Project, cfg.Project)
		api, err := internal.NewKernWithTokenFile(kernURL, "", project, tokenFile)
		if err != nil {
			return nil, cfg, err
		}
		return api, cfg, nil
	default:
		return nil, cfg, fmt.Errorf("unsupported backend %q (expected github or kern)", backend)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

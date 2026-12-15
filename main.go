package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/vogo/vage/tool"
	"github.com/vogo/vage/tool/askuser"
	"github.com/vogo/vv/cli"
	"github.com/vogo/vv/configs"
	"github.com/vogo/vv/debugs"
	vveval "github.com/vogo/vv/eval"
	"github.com/vogo/vv/httpapis"
	"github.com/vogo/vv/mcps"
	"github.com/vogo/vv/setup"
)

func main() {
	// Parse flags.
	configPath := flag.String("config", configs.DefaultPath(), "config file path")
	listenAddr := flag.String("addr", "", "listen address (overrides config)")
	modeFlag := flag.String("mode", "", "run mode: cli, http, or mcp (default: cli)")
	promptFlag := flag.String("p", "", "run a single prompt non-interactively and exit")
	evalFlag := flag.String("eval", "", "run evaluation on the given JSONL dataset file and exit")
	evalOutFlag := flag.String("eval-out", "", "write full eval report JSON to this path (requires -eval)")
	evalConcurrencyFlag := flag.Int("eval-concurrency", 0, "override eval.concurrency (>0)")
	evalTimeoutMsFlag := flag.Int("eval-timeout-ms", 0, "override eval.timeout_ms per case (>0)")
	permissionModeFlag := flag.String("permission-mode", "", "tool permission mode: default, accept-edits, auto, plan")
	sessionFlag := flag.String("session", "", "session id to resume; 'list' shows recent sessions and exits, 'new' forces a fresh session (CLI only)")
	resumeFlag := flag.String("resume", "", "resume the latest unfinished iteration of <session-id> (CLI only; requires session.enabled and an existing non-final checkpoint)")
	goalFlag := flag.String("goal", "", "goal command for --session ID: list, show ID, add TITLE, select ID, pause ID, resume ID, cancel ID, complete ID, upgrade, apply JSON")
	treeFlag := flag.String("tree", "", "session id whose SessionTree to print and exit (CLI only; requires session_tree.enabled)")
	treeAllFlag := flag.Bool("tree-all", false, "include promoted (folded) nodes in --tree output")
	debugFlag := flag.Bool("debug", false, "enable detailed LLM and tool I/O debug records (env: VV_DEBUG)")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s [options]\n\nOptions:\n", os.Args[0])
		flag.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\nEnvironment variables:\n")
		fmt.Fprintf(os.Stderr, "  VV_LLM_API_KEY      LLM API key (required if not in config file)\n")
		fmt.Fprintf(os.Stderr, "  VV_LLM_BASE_URL     LLM base URL\n")
		fmt.Fprintf(os.Stderr, "  VV_LLM_MODEL        LLM model name\n")
		fmt.Fprintf(os.Stderr, "  VV_LLM_PROVIDER     LLM provider (openai, anthropic)\n")
		fmt.Fprintf(os.Stderr, "  VV_SERVER_ADDR      Server listen address\n")
		fmt.Fprintf(os.Stderr, "  VV_MODE             Run mode (cli, http, or mcp)\n")
		fmt.Fprintf(os.Stderr, "  VV_DEBUG            Enable debug records (true/false). Equivalent to --debug.\n")
		fmt.Fprintf(os.Stderr, "  VV_DEBUG_FILE       Override debug log file path (interactive CLI only).\n")
		fmt.Fprintf(os.Stderr, "  VV_TRACE_ENABLED    Enable structured JSONL conversation trace logging (true/false).\n")
		fmt.Fprintf(os.Stderr, "  VV_TRACE_DIR        Override trace file directory (default ~/.vv/traces).\n")
		fmt.Fprintf(os.Stderr, "  VV_SESSION_ENABLED  Enable persistent session subsystem (default true).\n")
		fmt.Fprintf(os.Stderr, "  VV_SESSION_DIR      Override session root directory (default ~/.vv/sessions).\n")
		fmt.Fprintf(os.Stderr, "\nExamples:\n")
		fmt.Fprintf(os.Stderr, "  vv                                          # interactive TUI mode\n")
		fmt.Fprintf(os.Stderr, "  vv -p \"explain the main.go file\"             # single prompt, exit after response\n")
		fmt.Fprintf(os.Stderr, "  vv -p \"fix the bug in auth.go\" 2>/dev/null   # suppress diagnostics\n")
		fmt.Fprintf(os.Stderr, "  vv --resume <session-id>                    # continue an interrupted run from its latest checkpoint\n")
		fmt.Fprintf(os.Stderr, "\nConfig file: %s\n", configs.DefaultPath())
	}
	flag.Parse()

	// Determine whether flags were explicitly set by the user.
	explicit := false
	promptSet := false
	debugSet := false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "config":
			explicit = true
		case "p":
			promptSet = true
		case "debug":
			debugSet = true
		}
	})

	// Load configs.
	cfg, err := configs.Load(*configPath, explicit)
	if err != nil {
		slog.Error("vv: load config", "error", err)
		flag.Usage()
		os.Exit(1)
	}

	if *goalFlag != "" {
		mode := cfg.Mode
		if *modeFlag != "" {
			mode = *modeFlag
		}
		if mode != "cli" && mode != "" || !cfg.Session.IsEnabled() || !cfg.SessionTree.IsEnabled() || !cfg.SessionTree.Goals.Enabled || promptSet || *treeFlag != "" || *resumeFlag != "" || *evalFlag != "" {
			fmt.Fprintln(os.Stderr, "--goal requires CLI mode, session.enabled, session_tree.enabled and session_tree.goals.enabled, without other actions")
			os.Exit(1)
		}
		store, err := setup.OpenGoalStore(cfg)
		if err == nil {
			err = cli.Goals(context.Background(), store, strings.TrimSpace(*sessionFlag), *goalFlag, os.Stdout)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	// If required config is missing, prompt the user interactively or fail fast for -p mode.
	// The message names every source that was consulted: the usual cause is not
	// an unset key but a key that some other setting voided (see
	// applyAnthropicEnvOverride).
	if configs.NeedsSetup(cfg) {
		if promptSet {
			fmt.Fprintf(os.Stderr, "vv: configuration incomplete (no LLM API key in %s, "+
				"VV_LLM_API_KEY or ANTHROPIC_API_KEY); run `vv` interactively to set up\n", *configPath)
			os.Exit(1)
		}

		fmt.Printf("No LLM API key found (checked %s, VV_LLM_API_KEY, ANTHROPIC_API_KEY).\n", *configPath)
		fmt.Println("Please provide the following values:")
		fmt.Println()

		if err := configs.Prompt(cfg, *configPath, os.Stdin, os.Stdout); err != nil {
			slog.Error("vv: save config", "error", err)
			os.Exit(1)
		}

		fmt.Printf("\nConfiguration saved to %s\n\n", *configPath)
	}

	// Record the endpoint actually selected. A wrong base_url otherwise only
	// shows up as an opaque 401/403 from the provider.
	slog.Info("vv: llm configured",
		"provider", cfg.LLM.Provider, "model", cfg.LLM.Model, "endpoint", cfg.LLM.EndpointLabel())

	// Debug precedence: CLI > env (already in cfg.Debug from configs.Load) > YAML > false.
	if debugSet {
		cfg.Debug = *debugFlag
	}

	// Construct the debug sink (only when enabled). Sink mode is decided here:
	// HTTP -> slog, CLI -p -> stderr, CLI interactive -> file.
	var debugSink *debugs.Sink
	if cfg.Debug {
		switch {
		case (*modeFlag == "http") || (cfg.Mode == "http" && *modeFlag == ""),
			(*modeFlag == "mcp") || (cfg.Mode == "mcp" && *modeFlag == ""):
			debugSink = debugs.NewSlogSink(slog.Default())
		case promptSet:
			debugSink = debugs.NewWriterSink(os.Stderr)
		default:
			path := debugs.DefaultFilePath()
			s, derr := debugs.NewFileSink(path)
			if derr != nil {
				slog.Error("vv: open debug file", "error", derr)
				os.Exit(1)
			}
			fmt.Fprintf(os.Stderr, "vv: debug enabled, log file: %s\n", path)
			debugSink = s
		}
	}
	if debugSink != nil {
		defer func() { _ = debugSink.Close() }()
	}

	if *modeFlag != "" {
		cfg.Mode = *modeFlag
	}

	if *listenAddr != "" {
		cfg.Server.Addr = *listenAddr
	}

	// Single-prompt mode: run the prompt non-interactively and exit.
	if promptSet {
		if *evalFlag != "" {
			fmt.Fprintf(os.Stderr, "vv: -p and -eval are mutually exclusive\n")
			os.Exit(1)
		}

		trimmed := strings.TrimSpace(*promptFlag)
		if trimmed == "" {
			fmt.Fprintf(os.Stderr, "vv: -p flag requires a non-empty prompt\n")
			os.Exit(1)
		}

		if cfg.Mode == "http" {
			fmt.Fprintf(os.Stderr, "vv: -p flag is incompatible with HTTP mode\n")
			os.Exit(1)
		}

		if cfg.Mode == "mcp" {
			fmt.Fprintf(os.Stderr, "vv: -p flag is incompatible with MCP mode\n")
			os.Exit(1)
		}

		initResult, initErr := setup.Init(cfg, &setup.Options{
			UserInteractor: askuser.NonInteractiveInteractor{},
			AskUserTimeout: time.Duration(cfg.Agents.AskUserTimeout) * time.Second,
			DebugSink:      debugSink,
		})
		if initErr != nil {
			slog.Error("vv: init", "error", initErr)
			os.Exit(1)
		}

		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()

		var runErr error
		if sid := strings.TrimSpace(*sessionFlag); cfg.SessionTree.Goals.Enabled && sid != "" && sid != "new" {
			runErr = cli.RunSessionPrompt(ctx, initResult.SetupResult.Dispatcher, sid, trimmed, os.Stdout, os.Stderr)
		} else {
			runErr = cli.RunPrompt(ctx, initResult.SetupResult.Dispatcher, trimmed, os.Stdout, os.Stderr)
		}
		if runErr != nil {
			fmt.Fprintf(os.Stderr, "vv: %s\n", runErr)
			shutdownInit(initResult)
			os.Exit(1)
		}

		shutdownInit(initResult)
		os.Exit(0)
	}

	// Eval mode: load a JSONL dataset, run the dispatcher over each case,
	// emit a report, and exit. Mutually exclusive with -p / HTTP / MCP.
	if *evalFlag != "" {
		if cfg.Mode == "http" || cfg.Mode == "mcp" {
			fmt.Fprintf(os.Stderr, "vv: -eval is incompatible with --mode %s\n", cfg.Mode)
			os.Exit(1)
		}

		if *evalConcurrencyFlag > 0 {
			cfg.Eval.Concurrency = *evalConcurrencyFlag
		}

		if *evalTimeoutMsFlag > 0 {
			cfg.Eval.TimeoutMs = *evalTimeoutMsFlag
		}

		initResult, initErr := setup.Init(cfg, &setup.Options{
			UserInteractor: askuser.NonInteractiveInteractor{},
			AskUserTimeout: time.Duration(cfg.Agents.AskUserTimeout) * time.Second,
			DebugSink:      debugSink,
		})
		if initErr != nil {
			slog.Error("vv: init", "error", initErr)
			os.Exit(1)
		}

		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()

		exitCode, evalErr := vveval.RunCLI(ctx, initResult, cfg, *evalFlag, *evalOutFlag, os.Stdout, os.Stderr)
		if evalErr != nil {
			fmt.Fprintf(os.Stderr, "vv: %s\n", evalErr)
		}

		shutdownInit(initResult)
		os.Exit(exitCode)
	}

	// Resume mode: replay the latest unfinished ReAct iteration of a
	// previous run from its checkpoint. Mutually exclusive with everything
	// that would drive a fresh request — checkpoint resume continues a
	// stream of work that already had its inputs decided. CLI-only by
	// design (HTTP exposes the same capability via POST .../resume).
	if resumeArg := strings.TrimSpace(*resumeFlag); resumeArg != "" {
		if cfg.SessionTree.Goals.Enabled {
			fmt.Fprintln(os.Stderr, "--resume unavailable in session goal mode")
			os.Exit(1)
		}
		switch {
		case promptSet:
			fmt.Fprintln(os.Stderr, "vv: --resume cannot be combined with -p")
			os.Exit(1)
		case *evalFlag != "":
			fmt.Fprintln(os.Stderr, "vv: --resume cannot be combined with -eval")
			os.Exit(1)
		case strings.TrimSpace(*sessionFlag) != "":
			fmt.Fprintln(os.Stderr, "vv: --resume cannot be combined with --session "+
				"(--session is for UI history replay; --resume is for checkpoint continuation)")
			os.Exit(1)
		case strings.TrimSpace(*treeFlag) != "":
			fmt.Fprintln(os.Stderr, "vv: --resume cannot be combined with --tree")
			os.Exit(1)
		case cfg.Mode == "http" || cfg.Mode == "mcp":
			fmt.Fprintf(os.Stderr, "vv: --resume is only available in CLI mode "+
				"(use POST /v1/sessions/{id}/resume in HTTP mode); got --mode=%s\n", cfg.Mode)
			os.Exit(1)
		}

		initResult, initErr := setup.Init(cfg, &setup.Options{
			UserInteractor: askuser.NonInteractiveInteractor{},
			AskUserTimeout: time.Duration(cfg.Agents.AskUserTimeout) * time.Second,
			DebugSink:      debugSink,
		})
		if initErr != nil {
			slog.Error("vv: init", "error", initErr)
			os.Exit(1)
		}

		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()

		if runErr := cli.RunResume(ctx, initResult, resumeArg, os.Stdout, os.Stderr); runErr != nil {
			fmt.Fprintf(os.Stderr, "vv: %s\n", runErr)
			shutdownInit(initResult)
			os.Exit(1)
		}

		shutdownInit(initResult)
		os.Exit(0)
	}

	// Initialize LLM client, memory, and agents via setup package.
	askUserTimeout := time.Duration(cfg.Agents.AskUserTimeout) * time.Second
	cliInteractor := cli.NewCLIInteractor()

	// Determine interactor based on run mode.
	var interactor askuser.UserInteractor = cliInteractor

	if cfg.Mode == "http" || cfg.Mode == "mcp" {
		interactor = askuser.NonInteractiveInteractor{}
	}

	// Permission mode: flag > env > yaml > default.
	permissionMode := cfg.CLI.PermissionMode
	if *permissionModeFlag != "" {
		permissionMode = configs.PermissionMode(*permissionModeFlag)
		if !configs.IsValidPermissionMode(permissionMode) {
			slog.Error("vv: invalid --permission-mode", "value", *permissionModeFlag)
			os.Exit(1)
		}
	}

	permissionState := cli.NewPermissionState(permissionMode)
	permissionState.SetClassifier(configs.BuildBashClassifier(cfg.Tools.BashRules))
	permissionState.SetNonInteractive(cfg.Mode == "http" || cfg.Mode == "mcp")

	setupOpts := &setup.Options{
		UserInteractor: interactor,
		AskUserTimeout: askUserTimeout,
		DebugSink:      debugSink,
	}
	// CLI permission wrapping applies only when running a real terminal loop.
	if cfg.Mode != "mcp" {
		setupOpts.WrapToolRegistry = func(r *tool.Registry) tool.ToolRegistry {
			return cli.WrapRegistryWithPermission(r, permissionState)
		}
	}

	initResult, err := setup.Init(cfg, setupOpts)
	if err != nil {
		slog.Error("vv: init", "error", err)
		os.Exit(1)
	}

	permissionState.SetPathGuardian(initResult.SetupResult.PathGuardian)

	// Graceful shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Resolve --session before building the run mode so list/new short-circuit
	// before any TUI/HTTP server boots.
	sessionArg := strings.TrimSpace(*sessionFlag)
	switch sessionArg {
	case "":
		// default — mint a fresh id (or persist a random label when subsystem is off)
	case "list":
		if cfg.Mode != "cli" {
			fmt.Fprintln(os.Stderr, "vv: --session list is only available in CLI mode")
			shutdownInit(initResult)
			os.Exit(1)
		}
		if initResult.SessionStore == nil {
			fmt.Fprintln(os.Stderr, "vv: session subsystem is disabled; cannot list (set session.enabled: true)")
			shutdownInit(initResult)
			os.Exit(1)
		}
		if err := cli.PrintSessionList(ctx, initResult.SessionStore, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "vv: %s\n", err)
			shutdownInit(initResult)
			os.Exit(1)
		}
		shutdownInit(initResult)
		os.Exit(0)
	case "new":
		// Equivalent to omitting --session; let CLI mint a fresh id.
		sessionArg = ""
	default:
		if cfg.Mode != "cli" {
			fmt.Fprintln(os.Stderr, "vv: --session <id> is only available in CLI mode (use HTTP /v1/sessions for inspection)")
			shutdownInit(initResult)
			os.Exit(1)
		}
		if initResult.SessionStore == nil {
			fmt.Fprintln(os.Stderr, "vv: session subsystem is disabled; cannot resume (set session.enabled: true)")
			shutdownInit(initResult)
			os.Exit(1)
		}
	}

	// --tree <id>: print the SessionTree and exit. Honoured only in CLI
	// mode; HTTP / MCP users hit /v1/sessions/{id}/tree directly.
	if treeArg := strings.TrimSpace(*treeFlag); treeArg != "" {
		if cfg.Mode != "cli" {
			fmt.Fprintln(os.Stderr, "vv: --tree is only available in CLI mode (use HTTP /v1/sessions/{id}/tree instead)")
			shutdownInit(initResult)
			os.Exit(1)
		}
		if initResult.TreeStore == nil {
			fmt.Fprintln(os.Stderr, "vv: session tree subsystem is disabled (set session_tree.enabled: true)")
			shutdownInit(initResult)
			os.Exit(1)
		}
		if err := cli.PrintTree(ctx, initResult.TreeStore, treeArg, *treeAllFlag, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "vv: %s\n", err)
			shutdownInit(initResult)
			os.Exit(1)
		}
		shutdownInit(initResult)
		os.Exit(0)
	}

	exitCode := 0

	switch cfg.Mode {
	case "http":
		interactionStore := httpapis.NewInteractionStore(ctx, askUserTimeout)
		if err := httpapis.Serve(ctx, cfg, initResult.LLMClient, initResult.SetupResult.Dispatcher, initResult.SetupResult.Agents(), initResult.PersistentMem, interactionStore, initResult.Compactor, initResult.SessionBudget, initResult.DailyBudget, initResult.SessionStore, initResult.Workspace, initResult.TreeStore, initResult.VectorStore, initResult.VectorEmb, initResult); err != nil {
			slog.Error("vv: HTTP server error", "error", err)
			exitCode = 1
		}

	case "mcp":
		if err := mcps.Serve(ctx, cfg, initResult); err != nil {
			slog.Error("vv: MCP server error", "error", err)
			exitCode = 1
		}

	default: // "cli" or any other value defaults to CLI mode.
		appOpts := []func(*cli.App){
			cli.WithPermissionState(permissionState),
			cli.WithBudgetTrackers(initResult.SessionBudget, initResult.DailyBudget),
		}
		if initResult.SessionStore != nil {
			appOpts = append(appOpts, cli.WithSessionResume(initResult.SessionStore, sessionArg))
		}
		if transcripts := initResult.TranscriptStore(); transcripts != nil {
			appOpts = append(appOpts, cli.WithTranscriptStore(transcripts))
		}
		if initResult.SkillEvolve != nil {
			appOpts = append(appOpts, cli.WithSkillEvolve(initResult.SkillEvolve))
		}
		app := cli.New(initResult.SetupResult.Dispatcher, cfg, initResult.PersistentMem, cliInteractor, initResult.Compactor, appOpts...)
		if err := app.Run(ctx); err != nil {
			slog.Error("vv: CLI error", "error", err)
			exitCode = 1
		}
	}

	shutdownInit(initResult)

	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

// shutdownInit releases process-level resources owned by setup.Init (the
// hook.Manager that drives trace logging). It uses an independent context
// because the caller's main context is typically already cancelled by the
// time we reach shutdown.
func shutdownInit(initResult *setup.InitResult) {
	if initResult == nil || initResult.Shutdown == nil {
		return
	}

	sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	initResult.Shutdown(sctx)
}

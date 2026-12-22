// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/NVIDIA/NOCA/internal/config"
	"github.com/NVIDIA/NOCA/internal/credentials"
	"github.com/NVIDIA/NOCA/internal/inferenceendpoint"
	"github.com/NVIDIA/NOCA/internal/router"
	"github.com/NVIDIA/NOCA/internal/sandbox"
	"github.com/NVIDIA/NOCA/internal/sandboxcfg"
	"github.com/NVIDIA/NOCA/internal/sandboxpkg"
)

const (
	apiKeyEnvFlagName           = "api-key-env"
	apiKeyStdinFlagName         = "api-key-stdin"
	baseURLFlagName             = "base-url"
	loadRouterConfigErrorFormat = "load router config: %w"
	responseOutputFormat        = "Response: %s\n"
	saveRouterConfigErrorFormat = "save router config: %w"
)

var routerCmd = &cobra.Command{
	Use:   "router",
	Short: "Manage the NOCA Model Router",
}

var routerStartCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the NOCA Model Router",
	RunE: func(cmd *cobra.Command, args []string) error {
		fg, _ := cmd.Flags().GetBool("foreground")
		cfgPath := config.RouterConfigPath()
		if fg {
			return runRouterForeground(cmd.Context(), cfgPath)
		}
		sup, err := newSupervisor(cfgPath)
		if err != nil {
			return err
		}
		alreadyRunning := sup.IsRunning()
		if err := sup.EnsureRunning(); err != nil {
			return fmt.Errorf("start router: %w", err)
		}
		if alreadyRunning {
			_, _ = fmt.Println("Router already running.")
		} else {
			_, _ = fmt.Println("Router started.")
		}
		return nil
	},
}

var routerStopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop the NOCA Model Router",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfgPath := config.RouterConfigPath()
		sup, err := newSupervisor(cfgPath)
		if err != nil {
			return err
		}
		wasRunning := sup.IsRunning()
		if err := sup.Stop(); err != nil {
			return fmt.Errorf("stop router: %w", err)
		}
		if wasRunning && !sup.IsRunning() {
			_, _ = fmt.Println("Router stopped.")
		} else if !wasRunning {
			_, _ = fmt.Println("Router is not running.")
		} else {
			_, _ = fmt.Println("Router may still be running — check with: lsof -ti :" + inferenceendpoint.Port)
		}
		return nil
	},
}

var routerStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show router health and active route table",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfgPath := config.RouterConfigPath()
		sup, err := newSupervisor(cfgPath)
		if err != nil {
			return err
		}
		info, err := sup.Status()
		if err != nil {
			return fmt.Errorf("router status: %w", err)
		}

		if wantJSON() {
			return writeJSON(cmd.OutOrStdout(), newRouterStatusJSON(info))
		}

		// Text output.
		if info.Healthy {
			_, _ = fmt.Printf("Status:  running (PID %d)\n", info.PID)
			_, _ = fmt.Printf("Listen:  %s\n", info.ListenAddr)
			_, _ = fmt.Printf("Uptime:  %s\n", info.Uptime)
			_, _ = fmt.Printf("Routes:  %d\n", info.RouteCount)
			_, _ = fmt.Printf("Providers: %d\n", info.Providers)
		} else {
			_, _ = fmt.Println("Status:  stopped")
		}

		// Print route and provider tables from config (always useful for debugging).
		cfg, err := router.LoadConfig(cfgPath)
		if err != nil {
			return fmt.Errorf(loadRouterConfigErrorFormat, err)
		}

		_, _ = fmt.Println()
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ALIAS\tPROVIDER\tMODEL\tCAPABILITY\tTIMEOUT")
		for alias, r := range cfg.Routes {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\n", alias, r.Provider, r.Model, r.Capability, r.Timeout)
		}
		if err := tw.Flush(); err != nil {
			return err
		}

		_, _ = fmt.Println()
		tw2 := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw2, "NAME\tTYPE\tKEY ENV")
		for name, p := range cfg.Providers {
			_, _ = fmt.Fprintf(tw2, "%s\t%s\t%s\n", name, p.Type, p.APIKeyEnv)
		}
		return tw2.Flush()
	},
}

// --- route subgroup ---

var routerRouteCmd = &cobra.Command{
	Use:   "route",
	Short: "Manage model alias routes",
}

var routerRouteAddCmd = &cobra.Command{
	Use:   "add",
	Short: "Add a model alias route",
	RunE: func(cmd *cobra.Command, args []string) error {
		alias, _ := cmd.Flags().GetString("alias")
		providerName, _ := cmd.Flags().GetString("provider")
		model, _ := cmd.Flags().GetString("model")
		capability, _ := cmd.Flags().GetString("capability")
		timeout, _ := cmd.Flags().GetInt("timeout")

		if alias == "" || providerName == "" || model == "" {
			return fmt.Errorf("--alias, --provider, and --model are required")
		}

		cfgPath := config.RouterConfigPath()
		cfg, err := router.LoadConfig(cfgPath)
		if err != nil {
			return fmt.Errorf(loadRouterConfigErrorFormat, err)
		}

		if err := cfg.AddRouteWithOptions(alias, providerName, model, capability, timeout); err != nil {
			return fmt.Errorf("add route: %w", err)
		}

		if err := router.SaveConfig(cfgPath, cfg); err != nil {
			return fmt.Errorf(saveRouterConfigErrorFormat, err)
		}

		effectiveTimeout := timeout
		if effectiveTimeout == 0 {
			effectiveTimeout = 60
		}
		if capability == "" {
			capability = router.CapabilityChat
		}
		_, _ = fmt.Printf("Route %q added (provider=%s, model=%s, capability=%s, timeout=%ds).\n", alias, providerName, model, capability, effectiveTimeout)
		return nil
	},
}

var routerRouteUpdateCmd = &cobra.Command{
	Use:   "update <alias>",
	Short: "Update an existing model alias route",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		oldAlias := args[0]
		alias, _ := cmd.Flags().GetString("alias")
		providerName, _ := cmd.Flags().GetString("provider")
		model, _ := cmd.Flags().GetString("model")
		capability, _ := cmd.Flags().GetString("capability")
		timeout, _ := cmd.Flags().GetInt("timeout")

		cfgPath := config.RouterConfigPath()
		cfg, err := router.LoadConfig(cfgPath)
		if err != nil {
			return fmt.Errorf(loadRouterConfigErrorFormat, err)
		}

		existing, ok := cfg.Routes[oldAlias]
		if !ok {
			return fmt.Errorf("route %q not found", oldAlias)
		}

		// Unspecified flags leave the corresponding field unchanged.
		if alias == "" {
			alias = oldAlias
		}
		if providerName == "" {
			providerName = existing.Provider
		}
		if model == "" {
			model = existing.Model
		}
		if capability == "" {
			capability = existing.Capability
		}
		if timeout == 0 {
			timeout = existing.Timeout
		}

		// Renaming to a different alias must not clobber an existing route.
		if alias != oldAlias {
			if _, exists := cfg.Routes[alias]; exists {
				return fmt.Errorf("route %q already exists", alias)
			}
		}

		// Apply the update by removing the old alias and re-adding the route
		// under the (possibly new) alias, mirroring how `route add` builds it.
		if err := cfg.RemoveRoute(oldAlias); err != nil {
			return fmt.Errorf("update route: %w", err)
		}
		if err := cfg.AddRouteWithOptions(alias, providerName, model, capability, timeout); err != nil {
			return fmt.Errorf("update route: %w", err)
		}

		if err := router.SaveConfig(cfgPath, cfg); err != nil {
			return fmt.Errorf(saveRouterConfigErrorFormat, err)
		}

		_, _ = fmt.Printf("Route %q updated (provider=%s, model=%s, capability=%s, timeout=%ds).\n", alias, providerName, model, capability, timeout)
		return nil
	},
}

var routerRouteListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all alias-to-model mappings",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfgPath := config.RouterConfigPath()
		cfg, err := router.LoadConfig(cfgPath)
		if err != nil {
			return fmt.Errorf(loadRouterConfigErrorFormat, err)
		}

		if wantJSON() {
			return writeJSON(cmd.OutOrStdout(), newRouteListJSON(cfg))
		}

		if len(cfg.Routes) == 0 {
			_, _ = fmt.Println("No routes configured.")
			return nil
		}

		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ALIAS\tPROVIDER\tMODEL\tCAPABILITY\tTIMEOUT")
		for alias, r := range cfg.Routes {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\n", alias, r.Provider, r.Model, r.Capability, r.Timeout)
		}
		return tw.Flush()
	},
}

var routerRouteRemoveCmd = &cobra.Command{
	Use:   "remove <alias>",
	Short: "Remove a model alias route",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cfgPath := config.RouterConfigPath()
		cfg, err := router.LoadConfig(cfgPath)
		if err != nil {
			return fmt.Errorf(loadRouterConfigErrorFormat, err)
		}

		if err := cfg.RemoveRoute(args[0]); err != nil {
			return fmt.Errorf("remove route: %w", err)
		}

		if err := router.SaveConfig(cfgPath, cfg); err != nil {
			return fmt.Errorf(saveRouterConfigErrorFormat, err)
		}

		_, _ = fmt.Printf("Route %q removed.\n", args[0])
		return nil
	},
}

// --- provider subgroup ---

var routerProviderCmd = &cobra.Command{
	Use:   "provider",
	Short: "Manage upstream provider credentials",
}

// defaultAPIKeyEnv maps provider types to their default env var names.
func defaultAPIKeyEnv(providerType string) string {
	switch providerType {
	case "nvidia":
		return "NVIDIA_API_KEY"
	case "nvcf":
		return "NVCF_API_KEY"
	case "openai":
		return "OPENAI_API_KEY"
	case "anthropic":
		return "ANTHROPIC_API_KEY"
	default:
		return ""
	}
}

var routerProviderCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create upstream provider credentials",
	RunE: func(cmd *cobra.Command, args []string) error {
		name, _ := cmd.Flags().GetString("name")
		providerType, _ := cmd.Flags().GetString("type")
		baseURL, _ := cmd.Flags().GetString(baseURLFlagName)
		apiKeyEnv, _ := cmd.Flags().GetString(apiKeyEnvFlagName)
		apiKeyRef, _ := cmd.Flags().GetString("api-key-ref")
		if apiKeyRef != "" && (cmd.Flags().Changed(apiKeyEnvFlagName) || cmd.Flags().Changed(apiKeyStdinFlagName)) {
			return fmt.Errorf("choose one credential source: --api-key-ref, --api-key-env, or --api-key-stdin")
		}
		keyFromStdin, _ := cmd.Flags().GetBool(apiKeyStdinFlagName)
		fromExisting, _ := cmd.Flags().GetBool("from-existing")

		if name == "" || providerType == "" {
			return fmt.Errorf("--name and --type are required")
		}

		// Default api-key-env from provider type if not explicitly set.
		if apiKeyEnv == "" {
			apiKeyEnv = defaultAPIKeyEnv(providerType)
		}

		if keyFromStdin {
			if err := setRouterAPIKeyFromStdin(cmd, apiKeyEnv); err != nil {
				return err
			}
		}

		// Default base-url from provider type if not explicitly set.
		if baseURL == "" {
			baseURL = router.DefaultBaseURL(providerType)
		}

		// Validate --from-existing: check the env var is set.
		if fromExisting {
			if apiKeyEnv == "" {
				return fmt.Errorf("--from-existing requires an API key env var (use --api-key-env or a type with a default)")
			}
			if os.Getenv(apiKeyEnv) == "" {
				return fmt.Errorf("environment variable %q is not set", apiKeyEnv)
			}
		}

		// Local providers must have a base URL.
		if providerType == "local" && baseURL == "" {
			return fmt.Errorf("--base-url is required for provider type \"local\"")
		}

		cfgPath := config.RouterConfigPath()
		cfg, err := router.LoadConfig(cfgPath)
		if err != nil {
			return fmt.Errorf(loadRouterConfigErrorFormat, err)
		}

		if err := cfg.AddProvider(name, providerType, baseURL, apiKeyEnv); err != nil {
			return fmt.Errorf("add provider: %w", err)
		}

		if apiKeyRef != "" {
			p := cfg.Providers[name]
			p.APIKeyRef = apiKeyRef
			p.APIKeyEnv = ""
			cfg.Providers[name] = p
			if err := cfg.Validate(); err != nil {
				return err
			}
		}
		if err := router.SaveConfig(cfgPath, cfg); err != nil {
			return fmt.Errorf(saveRouterConfigErrorFormat, err)
		}

		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Provider %q created (type=%s, base_url=%s, key_env=%s).\n", name, providerType, baseURL, apiKeyEnv)
		return nil
	},
}

var routerProviderListCmd = &cobra.Command{
	Use:   "list",
	Short: "List configured providers",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfgPath := config.RouterConfigPath()
		cfg, err := router.LoadConfig(cfgPath)
		if err != nil {
			return fmt.Errorf(loadRouterConfigErrorFormat, err)
		}

		if wantJSON() {
			return writeJSON(cmd.OutOrStdout(), newProviderListJSON(cfg))
		}

		if len(cfg.Providers) == 0 {
			_, _ = fmt.Println("No providers configured.")
			return nil
		}

		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "NAME\tTYPE\tKEY SOURCE\tCREDENTIALS")
		for name, p := range cfg.Providers {
			creds := providerJSONStatus(p)
			if providerKeyLabel(p) == "" {
				creds = "n/a"
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", name, p.Type, providerKeyLabel(p), creds)
		}
		return tw.Flush()
	},
}

var routerProviderDeleteCmd = &cobra.Command{
	Use:   "delete <name>",
	Short: "Remove provider credentials",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cfgPath := config.RouterConfigPath()
		cfg, err := router.LoadConfig(cfgPath)
		if err != nil {
			return fmt.Errorf(loadRouterConfigErrorFormat, err)
		}

		if err := cfg.RemoveProvider(args[0]); err != nil {
			return fmt.Errorf("remove provider: %w", err)
		}

		if err := router.SaveConfig(cfgPath, cfg); err != nil {
			return fmt.Errorf(saveRouterConfigErrorFormat, err)
		}

		_, _ = fmt.Printf("Provider %q deleted.\n", args[0])
		return nil
	},
}

var routerProviderUpdateCmd = &cobra.Command{
	Use:   "update <name>",
	Short: "Update an existing provider's configuration",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		providerType, _ := cmd.Flags().GetString("type")
		baseURL, _ := cmd.Flags().GetString(baseURLFlagName)
		apiKeyEnv, _ := cmd.Flags().GetString(apiKeyEnvFlagName)
		apiKeyRef, _ := cmd.Flags().GetString("api-key-ref")
		if apiKeyRef != "" && (cmd.Flags().Changed(apiKeyEnvFlagName) || cmd.Flags().Changed(apiKeyStdinFlagName)) {
			return fmt.Errorf("choose one credential source: --api-key-ref, --api-key-env, or --api-key-stdin")
		}
		keyFromStdin, _ := cmd.Flags().GetBool(apiKeyStdinFlagName)

		if providerType == "" && baseURL == "" && apiKeyEnv == "" && apiKeyRef == "" && !keyFromStdin {
			return fmt.Errorf("at least one of --type, --base-url, --api-key-ref, --api-key-env, or --api-key-stdin is required")
		}

		// If --api-key-stdin is provided, inject it into the process env so the
		// restarted router inherits it. The key is never written to disk —
		// only the env var name goes in router.yaml.
		if keyFromStdin {
			if apiKeyEnv == "" {
				// Look up the existing env var name from config.
				cfgPath := config.RouterConfigPath()
				cfg, err := router.LoadConfig(cfgPath)
				if err != nil {
					return fmt.Errorf(loadRouterConfigErrorFormat, err)
				}
				if p, ok := cfg.Providers[name]; ok && p.APIKeyEnv != "" {
					apiKeyEnv = p.APIKeyEnv
				} else {
					return fmt.Errorf("--api-key-stdin requires --api-key-env (or an existing provider with api_key_env set)")
				}
			}
			if err := setRouterAPIKeyFromStdin(cmd, apiKeyEnv); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Set %s in process environment.\n", apiKeyEnv)
		}

		cfgPath := config.RouterConfigPath()
		cfg, err := router.LoadConfig(cfgPath)
		if err != nil {
			return fmt.Errorf(loadRouterConfigErrorFormat, err)
		}

		if err := cfg.UpdateProvider(name, providerType, baseURL, apiKeyEnv); err != nil {
			return fmt.Errorf("update provider: %w", err)
		}

		if apiKeyRef != "" {
			p := cfg.Providers[name]
			p.APIKeyRef = apiKeyRef
			p.APIKeyEnv = ""
			cfg.Providers[name] = p
			if err := cfg.Validate(); err != nil {
				return err
			}
		}
		if err := router.SaveConfig(cfgPath, cfg); err != nil {
			return fmt.Errorf(saveRouterConfigErrorFormat, err)
		}

		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Provider %q updated.\n", name)

		// If the router is running, restart it so the new config and env
		// vars take effect. The spawned process inherits this CLI's
		// environment (including any key read from stdin).
		sup, supErr := newSupervisor(cfgPath)
		if supErr == nil && sup.IsOwnedRunning() {
			_, _ = fmt.Println("Router is running — restarting to apply changes...")
			if err := sup.Stop(); err != nil {
				_, _ = fmt.Fprintf(os.Stderr, "warning: stop failed: %v\n", err)
			}
			if err := sup.EnsureRunning(); err != nil {
				return fmt.Errorf("restart router: %w", err)
			}
			_, _ = fmt.Println("Router restarted.")
		}

		return nil
	},
}

// --- probe ---

var routerProbeCmd = &cobra.Command{
	Use:   "probe <sandbox-id>",
	Short: "Verify host-local router reachability from a sandbox",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		sandboxID := args[0]
		cfgPath := config.RouterConfigPath()

		// 1. Resolve the sandbox's managed gateway scope before mutating the
		// router lifecycle.
		record, err := sandbox.NewStore(config.SandboxesPath()).GetSandbox(sandboxID)
		if err != nil {
			return err
		}
		rt, err := resolveRuntimeForSandboxRecord(record, io.Discard)
		if err != nil {
			return fmt.Errorf("resolve managed OpenShell runtime: %w", err)
		}

		// 2. Ensure router is running.
		if err := reconcileRouterPolicyForProbe(cmd.Context(), rt, sandboxID); err != nil {
			return fmt.Errorf("repair sandbox router access: %w", err)
		}
		if err := reconcileRouterURLsForProbe(cmd.Context(), rt, sandboxID, record.AgentRuntime == sandboxpkg.RuntimeCodex); err != nil {
			return fmt.Errorf("repair sandbox inference URLs: %w", err)
		}
		if err := ensureRouterRunningForProbe(cfgPath); err != nil {
			return fmt.Errorf("ensure router running: %w", err)
		}

		// 3. Exec curl inside sandbox to test sandbox access to the host-local router.
		_, _ = fmt.Printf("Probing host-local router from sandbox %s...\n", sandboxID)

		probeArgs := []string{
			"sandbox", "exec",
			"--name", sandboxID,
			"--no-tty",
			"--timeout", "15",
			"--",
			"curl", "-s", "--max-time", "10",
			inferenceendpoint.BaseURL + "/chat/completions",
			"-H", "Content-Type: application/json",
			"-H", "X-Model-Id: " + router.ProbeModelID,
			"-d", `{"model":"` + router.ProbeModelID + `","messages":[{"role":"user","content":"ping"}],"max_tokens":5}`,
		}
		probeCtx := cmd.Context()
		if probeCtx == nil {
			probeCtx = context.Background()
		}
		result, err := rt.Run(probeCtx, probeArgs...)
		if err != nil {
			_, _ = fmt.Printf("FAIL: %v\n", err)
			if result.Stdout != "" {
				_, _ = fmt.Printf(responseOutputFormat, strings.TrimSpace(result.Stdout))
			}
			return fmt.Errorf("probe failed")
		}

		// 4. Check response.
		response := strings.TrimSpace(result.Stdout)
		if strings.Contains(response, "pong") {
			_, _ = fmt.Printf("OK: sandbox -> host-local router -> probe response received\n")
			_, _ = fmt.Printf(responseOutputFormat, response)
			return nil
		}

		// If we got a valid JSON response (even not pong), the route works.
		if strings.HasPrefix(response, "{") && strings.Contains(response, "choices") {
			_, _ = fmt.Printf("OK: sandbox -> host-local router -> upstream response received\n")
			_, _ = fmt.Printf(responseOutputFormat, response)
			return nil
		}

		// Something unexpected.
		_, _ = fmt.Printf("UNEXPECTED: got response but couldn't verify\n")
		_, _ = fmt.Printf(responseOutputFormat, response)
		return fmt.Errorf("unexpected probe response")
	},
}

var reconcileRouterPolicyForProbe = sandbox.ReconcileRouterPolicy
var reconcileRouterURLsForProbe = sandboxcfg.ReconcileInferenceURLs

var ensureRouterRunningForProbe = func(cfgPath string) error {
	sup, err := newSupervisor(cfgPath)
	if err != nil {
		return err
	}
	return sup.EnsureRunning()
}

// --- hidden _router-serve command ---

var routerServeCmd = &cobra.Command{
	Use:    "_router-serve",
	Hidden: true,
	Short:  "Run the router in the foreground (internal use)",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfgPath, _ := cmd.Flags().GetString("router-config")
		if cfgPath == "" {
			cfgPath = config.RouterConfigPath()
		}
		return runRouterDaemon(cmd.Context(), cfgPath)
	},
}

// runRouterForeground serves the host-local router independently of a gateway.
func runRouterForeground(ctx context.Context, cfgPath string) error {
	return runRouterServer(ctx, cfgPath)
}

// runRouterDaemon is the hidden child spawned by Supervisor.EnsureRunning.
func runRouterDaemon(ctx context.Context, cfgPath string) error {
	return runRouterServer(ctx, cfgPath)
}

func runRouterServer(ctx context.Context, cfgPath string) error {
	cfg, err := router.LoadConfig(cfgPath)
	if err != nil {
		return fmt.Errorf(loadRouterConfigErrorFormat, err)
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid router config: %w", err)
	}

	proxy := router.NewProxy(cfg)

	// Start config watcher in background.
	watcher := &router.ConfigWatcher{
		Path:     cfgPath,
		OnChange: proxy.ReloadConfig,
		OnError: func(err error) {
			_, _ = fmt.Fprintf(os.Stderr, "config watcher error: %v\n", err)
		},
	}
	watchCtx, cancelWatch := context.WithCancel(ctx)
	defer cancelWatch()
	go func() {
		if err := watcher.Start(watchCtx); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "config watcher stopped: %v\n", err)
		}
	}()

	// Bind listener.
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.Listen, err)
	}
	defer func() { _ = ln.Close() }()
	// Foreground routers also publish ownership so probe/start/stop can verify
	// this listener without adopting an arbitrary process on the fixed port.
	pidPath := config.RouterPIDPath()
	if err := os.MkdirAll(filepath.Dir(pidPath), 0o700); err != nil {
		return err
	}
	pid := strconv.Itoa(os.Getpid())
	if err := os.WriteFile(pidPath, []byte(pid), 0o600); err != nil {
		return err
	}
	defer func() {
		if data, err := os.ReadFile(pidPath); err == nil && strings.TrimSpace(string(data)) == pid {
			_ = os.Remove(pidPath)
		}
	}()

	srv := &http.Server{Handler: proxy}

	// Signal handling.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)
	serveCtx, stopServing := context.WithCancel(ctx)
	defer stopServing()
	go func() {
		select {
		case <-sigCh:
		case <-serveCtx.Done():
		}
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	_, _ = fmt.Fprintf(os.Stderr, "router listening on %s\n", cfg.Listen)

	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

// newSupervisor creates a router process supervisor. Sandbox access is granted
// by the policy supplied at sandbox creation, independently of router startup.
func newSupervisor(cfgPath string) (*router.Supervisor, error) {
	cfg, err := router.LoadConfig(cfgPath)
	if err != nil {
		return nil, fmt.Errorf(loadRouterConfigErrorFormat, err)
	}
	return &router.Supervisor{ConfigPath: cfgPath, PIDPath: config.RouterPIDPath(), LogPath: config.RouterLogPath(), ListenAddr: cfg.Listen}, nil
}

func init() {
	routerRouteAddCmd.Flags().String("alias", "", "Model alias (e.g. noca/planning)")
	routerRouteAddCmd.Flags().String("provider", "", "Upstream provider name")
	routerRouteAddCmd.Flags().String("model", "", "Upstream model ID")
	routerRouteAddCmd.Flags().String("capability", router.CapabilityChat, "Route capability (chat|parser)")
	routerRouteAddCmd.Flags().Int("timeout", 60, "Per-request timeout in seconds")

	routerRouteUpdateCmd.Flags().String("alias", "", "New model alias (defaults to the current alias)")
	routerRouteUpdateCmd.Flags().String("provider", "", "Upstream provider name")
	routerRouteUpdateCmd.Flags().String("model", "", "Upstream model ID")
	routerRouteUpdateCmd.Flags().String("capability", "", "Route capability (chat|parser)")
	routerRouteUpdateCmd.Flags().Int("timeout", 0, "Per-request timeout in seconds")

	routerProviderCreateCmd.Flags().String("name", "", "Provider name")
	routerProviderCreateCmd.Flags().String("type", "", "Provider type (nvidia|nvcf|openai|anthropic|local)")
	routerProviderCreateCmd.Flags().String(baseURLFlagName, "", "Base URL override (default derived from type; required for local)")
	routerProviderCreateCmd.Flags().String("api-key-ref", "", "Saved credential reference")
	routerProviderCreateCmd.Flags().String(apiKeyEnvFlagName, "", "Environment variable name for API key (default derived from type)")
	routerProviderCreateCmd.Flags().Bool("from-existing", false, "Validate that the API key env var is already set")
	routerProviderCreateCmd.Flags().Bool(apiKeyStdinFlagName, false, "Read API key from stdin (process environment only; never written to disk)")

	routerStartCmd.Flags().Bool("foreground", false, "Run router in the foreground")

	routerServeCmd.Flags().String("router-config", "", "Path to router.yaml")

	routerCmd.AddCommand(routerStartCmd)
	routerCmd.AddCommand(routerStopCmd)
	routerCmd.AddCommand(routerStatusCmd)

	routerRouteCmd.AddCommand(routerRouteAddCmd)
	routerRouteCmd.AddCommand(routerRouteUpdateCmd)
	routerRouteCmd.AddCommand(routerRouteListCmd)
	routerRouteCmd.AddCommand(routerRouteRemoveCmd)

	routerProviderUpdateCmd.Flags().String("type", "", "Provider type (nvidia|nvcf|openai|anthropic|local)")
	routerProviderUpdateCmd.Flags().String(baseURLFlagName, "", "Base URL override")
	routerProviderUpdateCmd.Flags().String("api-key-ref", "", "Saved credential reference")
	routerProviderUpdateCmd.Flags().String(apiKeyEnvFlagName, "", "Environment variable name for API key")
	routerProviderUpdateCmd.Flags().Bool(apiKeyStdinFlagName, false, "Read API key from stdin (process environment only; never written to disk)")

	routerProviderCmd.AddCommand(routerProviderCreateCmd)
	routerProviderCmd.AddCommand(routerProviderListCmd)
	routerProviderCmd.AddCommand(routerProviderUpdateCmd)
	routerProviderCmd.AddCommand(routerProviderDeleteCmd)

	routerCmd.AddCommand(routerRouteCmd)
	routerCmd.AddCommand(routerProviderCmd)
	routerCmd.AddCommand(routerProbeCmd)

	rootCmd.AddCommand(routerCmd)
	rootCmd.AddCommand(routerServeCmd)
}

// ─── JSON output (consumed by the TUI runtime) ──────────────────────────────
//
// Field names intentionally mirror cliRouterStatus / cliRouterRouteListResponse /
// cliRouterProviderListResponse in internal/tui/state. Telemetry fields are
// emitted as empty collections because router.StatusInfo does not yet track
// them — the TUI decode succeeds either way.

type routerStatusJSON struct {
	Healthy       bool                               `json:"healthy"`
	PID           int                                `json:"pid"`
	ListenAddr    string                             `json:"listen"`
	RouteCount    int                                `json:"routes"`
	Providers     int                                `json:"providers"`
	Uptime        string                             `json:"uptime"`
	Metrics       []routerMetricJSON                 `json:"metrics"`
	Recent        []routerRecentRequestJSON          `json:"recent"`
	ProviderStats map[string]routerProviderStatsJSON `json:"provider_stats"`
	RouteMetrics  map[string][]routerMetricJSON      `json:"route_metrics"`
}

type routerMetricJSON struct {
	Time   time.Time `json:"time"`
	ReqS   float64   `json:"req_s"`
	P50MS  float64   `json:"p50_ms"`
	ErrPct float64   `json:"err_pct"`
}

type routerRecentRequestJSON struct {
	Time   time.Time `json:"time"`
	Method string    `json:"method"`
	Path   string    `json:"path"`
	Alias  string    `json:"alias"`
	Model  string    `json:"model"`
	LatMS  int       `json:"lat_ms"`
	Status string    `json:"status"`
}

type routerProviderStatsJSON struct {
	ReqS   float64 `json:"req_s"`
	P50MS  float64 `json:"p50_ms"`
	ErrPct float64 `json:"err_pct"`
}

type routerRouteJSON struct {
	Alias      string `json:"alias"`
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	Capability string `json:"capability,omitempty"`
	Timeout    int    `json:"timeout"`
}

type routeListJSON struct {
	Routes []routerRouteJSON `json:"routes"`
}

type routerProviderJSON struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Endpoint string   `json:"endpoint,omitempty"`
	KeyLabel string   `json:"key_label"`
	Status   string   `json:"status"`
	Models   []string `json:"models"`
}

type providerListJSON struct {
	Providers []routerProviderJSON `json:"providers"`
}

func newRouterStatusJSON(info router.StatusInfo) routerStatusJSON {
	out := routerStatusJSON{
		Healthy:       info.Healthy,
		PID:           info.PID,
		ListenAddr:    info.ListenAddr,
		RouteCount:    info.RouteCount,
		Providers:     info.Providers,
		Uptime:        info.Uptime,
		Metrics:       metricSamplesToJSON(info.Metrics),
		Recent:        []routerRecentRequestJSON{},
		ProviderStats: map[string]routerProviderStatsJSON{},
		RouteMetrics:  map[string][]routerMetricJSON{},
	}
	for _, rec := range info.Recent {
		out.Recent = append(out.Recent, routerRecentRequestJSON{
			Time:   rec.Time,
			Method: rec.Method,
			Path:   rec.Path,
			Alias:  rec.Alias,
			Model:  rec.Model,
			LatMS:  rec.LatMS,
			Status: rec.Status,
		})
	}
	for alias, samples := range info.RouteMetrics {
		out.RouteMetrics[alias] = metricSamplesToJSON(samples)
	}
	for provider, stat := range info.ProviderStats {
		out.ProviderStats[provider] = routerProviderStatsJSON{ReqS: stat.ReqS, P50MS: stat.P50MS, ErrPct: stat.ErrPct}
	}
	return out
}

func metricSamplesToJSON(samples []router.MetricSample) []routerMetricJSON {
	out := make([]routerMetricJSON, 0, len(samples))
	for _, s := range samples {
		out = append(out, routerMetricJSON{Time: s.Time, ReqS: s.ReqS, P50MS: s.P50MS, ErrPct: s.ErrPct})
	}
	return out
}

func newRouteListJSON(cfg router.Config) routeListJSON {
	out := routeListJSON{Routes: make([]routerRouteJSON, 0, len(cfg.Routes))}
	for alias, r := range cfg.Routes {
		out.Routes = append(out.Routes, routerRouteJSON{
			Alias:      alias,
			Provider:   r.Provider,
			Model:      r.Model,
			Capability: r.Capability,
			Timeout:    r.Timeout,
		})
	}
	sort.SliceStable(out.Routes, func(i, j int) bool { return out.Routes[i].Alias < out.Routes[j].Alias })
	return out
}

func newProviderListJSON(cfg router.Config) providerListJSON {
	out := providerListJSON{Providers: make([]routerProviderJSON, 0, len(cfg.Providers))}
	for name, p := range cfg.Providers {
		out.Providers = append(out.Providers, routerProviderJSON{
			Name:     name,
			Type:     p.Type,
			Endpoint: p.BaseURL,
			KeyLabel: providerKeyLabel(p),
			Status:   providerJSONStatus(p),
			Models:   []string{},
		})
	}
	sort.SliceStable(out.Providers, func(i, j int) bool { return out.Providers[i].Name < out.Providers[j].Name })
	return out
}

func providerKeyLabel(p router.Provider) string {
	if p.APIKeyRef != "" {
		return p.APIKeyRef
	}
	return p.APIKeyEnv
}

func providerJSONStatus(p router.Provider) string {
	if p.APIKeyEnv == "" && p.APIKeyRef == "" {
		return "ok"
	}
	if _, err := router.ResolveAPIKey(p); err != nil {
		var missing *router.ErrCredentialsMissing
		if errors.As(err, &missing) || errors.Is(err, credentials.ErrMissing) {
			return "missing"
		}
		return "error"
	}
	return "ok"
}

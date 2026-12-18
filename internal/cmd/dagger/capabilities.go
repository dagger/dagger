package daggercmd

import (
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/dagger/dagger/internal/cobradocs"
)

type commandCapability string

const (
	mayCallEngine           commandCapability = "MayCallEngine"
	maySelectProviders      commandCapability = "MaySelectProviders"
	maySelectWorkspace      commandCapability = "MaySelectWorkspace"
	mayReadWorkspaceConfig  commandCapability = "MayReadWorkspaceConfig"
	mayWriteWorkspaceConfig commandCapability = "MayWriteWorkspaceConfig"
	mayRenderPipeline       commandCapability = "MayRenderPipeline"
	mayProduceOutput        commandCapability = "MayProduceOutput"

	commandCapabilitiesAnnotation      = "dagger.io/command-capabilities"
	localCommandCapabilitiesAnnotation = "dagger.io/local-command-capabilities"
	flagCapabilitiesAnnotation         = "dagger.io/flag-capabilities"
	flagAnyCapabilitiesAnnotation      = "dagger.io/flag-any-capabilities"
)

// setCommandCapabilities declares behavior that a command can expose. A
// capability declared by a parent applies to its subcommands.
func setCommandCapabilities(cmd *cobra.Command, capabilities ...commandCapability) {
	addCommandCapabilities(cmd, commandCapabilitiesAnnotation, capabilities...)
}

// setLocalCommandCapabilities declares behavior for only cmd, without making
// the capability available to its subcommands.
func setLocalCommandCapabilities(cmd *cobra.Command, capabilities ...commandCapability) {
	addCommandCapabilities(cmd, localCommandCapabilitiesAnnotation, capabilities...)
}

func addCommandCapabilities(cmd *cobra.Command, annotation string, capabilities ...commandCapability) {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}

	declared := strings.Fields(cmd.Annotations[annotation])
	for _, capability := range capabilities {
		name := string(capability)
		if !slices.Contains(declared, name) {
			declared = append(declared, name)
		}
	}
	cmd.Annotations[annotation] = strings.Join(declared, " ")
}

func commandHasCapability(cmd *cobra.Command, capability commandCapability) bool {
	name := string(capability)
	if slices.Contains(strings.Fields(cmd.Annotations[localCommandCapabilitiesAnnotation]), name) {
		return true
	}
	for current := cmd; current != nil; current = current.Parent() {
		if slices.Contains(strings.Fields(current.Annotations[commandCapabilitiesAnnotation]), name) {
			return true
		}
	}
	return false
}

func setFlagSetCapabilities(flags *pflag.FlagSet, capabilities ...commandCapability) {
	flags.VisitAll(func(flag *pflag.Flag) {
		setFlagCapabilities(flag, capabilities...)
	})
}

// setFlagCapabilities declares the capabilities a command must all have for
// the flag to be available on it.
func setFlagCapabilities(flag *pflag.Flag, capabilities ...commandCapability) {
	addFlagCapabilities(flag, flagCapabilitiesAnnotation, capabilities...)
}

// setFlagAnyCapabilities declares the capabilities of which a command must
// have at least one for the flag to be available on it.
func setFlagAnyCapabilities(flag *pflag.Flag, capabilities ...commandCapability) {
	addFlagCapabilities(flag, flagAnyCapabilitiesAnnotation, capabilities...)
}

func addFlagCapabilities(flag *pflag.Flag, annotation string, capabilities ...commandCapability) {
	if flag.Annotations == nil {
		flag.Annotations = map[string][]string{}
	}
	for _, capability := range capabilities {
		value := string(capability)
		if !slices.Contains(flag.Annotations[annotation], value) {
			flag.Annotations[annotation] = append(flag.Annotations[annotation], value)
		}
	}
}

// FlagAvailableForCommand reports whether a flag's required capabilities are
// available on cmd. It is exported for CLI reference generation.
func FlagAvailableForCommand(cmd *cobra.Command, flag *pflag.Flag) bool {
	for _, required := range flag.Annotations[flagCapabilitiesAnnotation] {
		if !commandHasCapability(cmd, commandCapability(required)) {
			return false
		}
	}
	if any := flag.Annotations[flagAnyCapabilitiesAnnotation]; len(any) > 0 {
		for _, required := range any {
			if commandHasCapability(cmd, commandCapability(required)) {
				return true
			}
		}
		return false
	}
	return true
}

func availableFlagsForCommand(cmd *cobra.Command, flags *pflag.FlagSet) *pflag.FlagSet {
	available := pflag.NewFlagSet(flags.Name(), pflag.ContinueOnError)
	available.SortFlags = flags.SortFlags
	flags.VisitAll(func(flag *pflag.Flag) {
		if FlagAvailableForCommand(cmd, flag) {
			available.AddFlag(flag)
		}
	})
	return available
}

type ignoredFlagValue struct {
	pflag.Value
}

func (ignoredFlagValue) Set(string) error {
	return nil
}

func resolveCommand(root *cobra.Command, args []string) (*cobra.Command, []string) {
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd(args...)
	// Cobra reports resolution errors during Execute. Policy checks use the
	// best command match available here.
	cmd, commandArgs, _ := root.Find(args)
	return cmd, commandArgs
}

func copyCommandFlags(cmd *cobra.Command, name string) *pflag.FlagSet {
	flags := pflag.NewFlagSet(name, pflag.ContinueOnError)
	flags.ParseErrorsAllowlist.UnknownFlags = true
	// These are early passes over the same arguments Cobra parses later. Keep
	// them quiet, or a deprecated flag prints its warning once per pass; the
	// callers report their own errors.
	flags.SetOutput(io.Discard)
	if cmd.DisableFlagParsing || commandName(cmd) == "module init" {
		// Dynamic commands parse their own arguments after loading a schema.
		// Stop the early global pass at the first schema-owned token.
		flags.SetInterspersed(false)
	}
	cmd.Flags().VisitAll(func(flag *pflag.Flag) {
		clone := *flag
		clone.Changed = false
		flags.AddFlag(&clone)
	})
	return flags
}

// validateFlagCapabilities resolves the selected command and its flags without
// changing flag values. It must run before parseGlobalFlags, because those
// values configure the frontend and can terminate the process.
func validateFlagCapabilities(root *cobra.Command, args []string) error {
	if isShellCompletionRequest(args) {
		// A completion request carries the flags of the command being
		// completed, not of the command that runs. hideUnavailableCompletionFlags
		// filters what completion offers.
		return nil
	}

	cmd, commandArgs := resolveCommand(root, args)
	if cmd == nil {
		return nil
	}

	parsed := copyCommandFlags(cmd, "capabilities")
	parsed.VisitAll(func(flag *pflag.Flag) {
		flag.Value = ignoredFlagValue{Value: flag.Value}
	})
	// The real parser reports syntax and value errors. This pass only records
	// the flags that it can parse without changing their values.
	_ = parsed.Parse(commandArgs)

	// Bare `dagger` prints usage, but shell-style root invocations run the
	// script command, so they get the script command's capabilities.
	effective := rootShellFallbackCommand(cmd, parsed)

	var unsupported []string
	parsed.Visit(func(flag *pflag.Flag) {
		if !FlagAvailableForCommand(effective, flag) {
			unsupported = append(unsupported, "--"+flag.Name)
		}
	})
	if len(unsupported) == 0 {
		return nil
	}
	sort.Strings(unsupported)
	if len(unsupported) == 1 {
		return fmt.Errorf("flag %s is not supported by command %q", unsupported[0], cmd.CommandPath())
	}
	return fmt.Errorf("flags %s are not supported by command %q", strings.Join(unsupported, ", "), cmd.CommandPath())
}

// rootShellFallbackCommand reports the command that a root invocation runs.
// `dagger -c ...` and `dagger file.dsh` fall back to `dagger script`, so their
// flags are checked against the script command instead of the root command.
func rootShellFallbackCommand(cmd *cobra.Command, parsed *pflag.FlagSet) *cobra.Command {
	if cmd != rootCmd {
		return cmd
	}
	if args := parsed.Args(); len(args) > 0 && isFile(args[0]) {
		return scriptCmd
	}
	// Only root-local flags signal a shell-style invocation. Global flags are
	// persistent, and they do not select the shell.
	persistent := rootCmd.PersistentFlags()
	shellStyle := false
	parsed.Visit(func(flag *pflag.Flag) {
		if persistent.Lookup(flag.Name) == nil {
			shellStyle = true
		}
	})
	if shellStyle {
		return scriptCmd
	}
	return cmd
}

func isShellCompletionRequest(args []string) bool {
	return len(args) > 0 &&
		(args[0] == cobra.ShellCompRequestCmd || args[0] == cobra.ShellCompNoDescRequestCmd)
}

func hideUnavailableCompletionFlags(cmd *cobra.Command, args []string) func() {
	if cmd.Name() != cobra.ShellCompRequestCmd || len(args) == 0 {
		return nil
	}

	target, _, err := cmd.Root().Find(args[:len(args)-1])
	if err != nil || target == nil {
		return nil
	}
	return cobradocs.HideFlags(target, func(flag *pflag.Flag) bool {
		return FlagAvailableForCommand(target, flag)
	})
}

func init() {
	// The root command declares no capabilities. Bare `dagger` prints usage: it
	// calls no engine, selects no workspace, reads no workspace configuration,
	// and renders no pipeline, so its usage message stays free of those flags.
	// Shell-style invocations (`dagger -c ...`, `dagger FILE`) do all of that,
	// but they run `dagger script`, which declares the capabilities;
	// rootShellFallbackCommand routes the flag check there.
	setLocalCommandCapabilities(workspaceCmd, mayCallEngine, maySelectWorkspace, mayReadWorkspaceConfig, mayWriteWorkspaceConfig)

	for _, cmd := range []*cobra.Command{
		checksCmd,
		generateCmd,
		startCmd,
		shareCmd,
		agentCmd,
		apiCallCmd.Command(),
		callModCmd.Command(),
		callCoreCmd.Command(),
		apiQueryCmd,
		queryCmd,
		apiWithSessionCmd,
		runCmd,
		apiListenCmd,
		listenCmd,
		apiSessionCmd,
		sessionAliasCmd,
		scriptCmd,
		shellCmd,
		mcpCmd,
		workspaceExecCmd,
		initCmd,
		moduleInitCmd,
		moduleRecommendCmd,
		moduleClientAddCmd,
		moduleClientRemoveCmd,
		moduleClientUpdateCmd,
		workspaceDoctorCmd,
		doctorAliasCmd,
	} {
		setCommandCapabilities(cmd, mayCallEngine, maySelectWorkspace, mayReadWorkspaceConfig, mayRenderPipeline)
	}
	// Only commands that run user code or serve the API select providers.
	// In particular, VM management always targets the original host.
	for _, cmd := range []*cobra.Command{
		checksCmd, generateCmd, startCmd, agentCmd, shellCmd, scriptCmd, workspaceExecCmd,
		apiCallCmd.Command(), callModCmd.Command(), callCoreCmd.Command(),
		apiQueryCmd, queryCmd, apiWithSessionCmd, runCmd, apiListenCmd, listenCmd,
		apiSessionCmd, sessionAliasCmd, mcpCmd,
	} {
		setCommandCapabilities(cmd, maySelectProviders)
	}

	// 'dagger trace' reads the engine's retained telemetry store before
	// falling back to Cloud, without selecting a workspace. The 'dagger
	// cloud' trace commands read Cloud only and never call the engine.
	setCommandCapabilities(traceCmd, mayCallEngine, mayRenderPipeline)
	for _, cmd := range []*cobra.Command{cloudTracesViewCmd, cloudLogsCmd} {
		setCommandCapabilities(cmd, mayRenderPipeline)
	}

	for _, cmd := range []*cobra.Command{
		initCmd,
		moduleDepInstallCmd,
		moduleRecommendCmd,
		installAliasCmd,
		moduleDepUninstallCmd,
		uninstallAliasCmd,
		settingsCmd,
		settingsAliasCmd,
		workspaceConfigCmd,
		workspaceMainCmd,
		moduleInitCmd,
		moduleClientAddCmd,
		moduleClientRemoveCmd,
		moduleClientUpdateCmd,
		sdkScopeIsModuleCmd,
		sdkScopeNameCmd,
		sdkScopeSDKCmd,
	} {
		setCommandCapabilities(cmd, mayCallEngine, maySelectWorkspace, mayReadWorkspaceConfig, mayWriteWorkspaceConfig)
	}

	for _, cmd := range []*cobra.Command{
		apiFunctionsCmd,
		functionsAliasCmd,
		moduleUpdateCmd,
		moduleVersionCmd,
		installedCmd,
		moduleClientScopeCmd,
		moduleClientListCmd,
		sdkListCmd,
		sdkScopeListCmd,
	} {
		setCommandCapabilities(cmd, mayCallEngine, maySelectWorkspace, mayReadWorkspaceConfig)
	}

	for _, cmd := range []*cobra.Command{
		workspaceRootCmd,
		workspaceCwdCmd,
		workspaceFindCmd,
		workspaceLsCmd,
		workspaceCatCmd,
		workspaceExportCmd,
		workspaceGitCmd,
		workspaceGrepCmd,
		workspaceConfigFileCmd,
		workspaceRemotesCmd,
		// Accept legacy setup flags so old invocations receive the guidance.
		// The hidden command does not use the engine or selected workspace.
		setupCmd,
	} {
		setCommandCapabilities(cmd, mayCallEngine, maySelectWorkspace)
	}

	for _, cmd := range []*cobra.Command{
		activityCmd,
		cloudCheckCmd,
		workspaceRemoteCmd,
	} {
		setCommandCapabilities(cmd, maySelectWorkspace)
	}

	for _, cmd := range []*cobra.Command{
		generateCmd,
		apiCallCmd.Command(),
		callModCmd.Command(),
		callCoreCmd.Command(),
		moduleInitCmd,
		moduleClientAddCmd,
		moduleClientRemoveCmd,
		moduleClientUpdateCmd,
		initCmd,
		setupCmd,
		moduleRecommendCmd,
		workspaceExecCmd,
	} {
		setCommandCapabilities(cmd, mayProduceOutput)
	}
}

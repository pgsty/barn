package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pgsty/barn/internal/linuxvm"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/version"
	"github.com/spf13/cobra"
)

func newPSCommand(stdout, stderr io.Writer) *cobra.Command {
	var includeEmpty bool
	command := &cobra.Command{
		Use:   "ps",
		Short: "List Linux deployments and running instances across every BARN_HOME",
		Long: `Inspect every Linux deployment and live Barn Linux QEMU process belonging to
the current Unix user across all BARN_HOME directories.

It merges live kernel process discovery with the user's known BARN_HOME ledger,
so running VMs (including orphaned QEMU processes whose BARN_HOME directory was
deleted) and stopped deployments are both visible from any directory or shell.
Mac virtual machines managed by barn mac are separate and not listed here.`,
		Example: `  barn ps            # list every active, stopped, residual, or orphaned BARN_HOME
  barn ps --all      # also list registered BARN_HOME roots with no Linux VMs or disks
  barn --json ps     # structured global inventory for scripts and troubleshooting`,
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			outcome, err := runPSCommand(command.Context(), includeEmpty, stderr)
			if err != nil {
				return err
			}
			return collectCommandOutcome(command.Context(), outcome)
		},
	}
	command.Flags().BoolVarP(&includeEmpty, "all", "a", false, "also list registered BARN_HOME directories with no Linux VMs or disks")
	noFileCompletions(command, "all")
	return command
}

func newNukeCommand(stdout, stderr io.Writer) *cobra.Command {
	var ask bool
	command := &cobra.Command{
		Use:   "nuke",
		Short: "Discard all Linux deployments and orphaned VMs across every BARN_HOME",
		Long: `Power off and delete every Linux virtual machine, root disk, persistent data
disk, snapshot, SSH key, deployment state file, orphaned Barn Linux QEMU process, default
Linux SSH client configuration (~/.ssh/barn_config), and automatic clock check
timer across all BARN_HOME directories owned by the current Unix user.

Image caches, Mac virtual machines ($BARN_HOME/mac and ~/.ssh/barn-mac_config),
/etc/hosts, and the host-global Barn network remain untouched.

Like purge, nuke deletes immediately by default and powers off running Linux
virtual machines directly via QMP quit without waiting for graceful guest OS
shutdown. Use --ask to review the global deletion scope first, then confirm
with y/yes or cancel with n/no.

Nuke accepts no selectors and never reads an inventory. It is idempotent when
no Linux deployments exist, and still refuses to delete unexpected files inside
a node directory rather than removing directories blindly.`,
		Example: `  barn nuke          # discard all Linux VMs and state across every BARN_HOME
  barn nuke --ask    # review every affected BARN_HOME and confirm with y/yes
  barn --json nuke   # structured global cleanup output for automation`,
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			parallelism, err := lifecycleParallelism(command)
			if err != nil {
				return err
			}
			outcome, err := runNukeCommand(command.Context(), ask, parallelism, stderr)
			if err != nil {
				return err
			}
			return collectCommandOutcome(command.Context(), outcome)
		},
	}
	command.Flags().BoolVar(&ask, "ask", false, "show the global deletion scope and ask for y/yes before nuking")
	addLifecycleParallelFlag(command)
	noFileCompletions(command, "ask")
	return command
}

var (
	globalDiscoverTestHook func(*linuxvm.GlobalDiscoverOptions)
	globalNukeTestHook     func(*linuxvm.GlobalNukeOptions)
)

func runPSCommand(parent context.Context, includeEmpty bool, stderr io.Writer) (commandOutcome, error) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	progressItem := startOperationProgress(ctx, stderr, "Inspecting Linux deployments across BARN_HOME", "ps")
	discoverOpts := linuxvm.GlobalDiscoverOptions{
		BarnVersion:  version.Version,
		IncludeEmpty: includeEmpty,
	}
	if globalDiscoverTestHook != nil {
		globalDiscoverTestHook(&discoverOpts)
	}
	status, err := linuxvm.DiscoverGlobal(ctx, discoverOpts)
	progressItem.Stop(err)
	if errors.Is(parent.Err(), context.Canceled) {
		return commandOutcome{}, ErrCancelled
	}
	if err != nil {
		return commandOutcome{}, newRuntimeError(err)
	}
	userHome, _ := os.UserHomeDir()
	return commandOutcome{
		payload: status,
		text: func(stdout, _ io.Writer) error {
			renderGlobalPS(stdout, status, userHome)
			return nil
		},
	}, nil
}

func confirmNuke(ask bool, scope string, stdin io.Reader, stderr io.Writer) error {
	if !ask {
		return nil
	}
	if _, err := fmt.Fprintln(stderr, scope); err != nil {
		return fmt.Errorf("write nuke scope: %w", err)
	}
	return confirmPlan("Nuke all listed Linux virtual machines and persistent data? [y/N] ", false, stdin, stderr)
}

func nukeScope(status linuxvm.GlobalStatus, userHome string) string {
	var scope strings.Builder
	activeHomes := 0
	for _, home := range status.Homes {
		if home.State != "empty" {
			activeHomes++
		}
	}
	fmt.Fprintf(&scope, "nuke scope: %d Linux VM(s) (%d running, %d orphaned) across %d Barn home(s), including persistent data disks and deployment keys (image caches, Mac VMs, and host network remain installed)",
		status.Summary.TotalNodes, status.Summary.RunningNodes, status.Summary.OrphanedNodes, activeHomes)
	for _, home := range status.Homes {
		if home.State == "empty" {
			continue
		}
		display := displayHomePath(home.Root, userHome)
		extra := home.State
		if home.Snapshots > 0 {
			extra += fmt.Sprintf(", %d snapshot(s)", home.Snapshots)
		}
		if home.PersistentDisks > 0 {
			extra += fmt.Sprintf(", %d persistent data disk(s)", home.PersistentDisks)
		} else if home.State == "residual" && home.HasKeys {
			extra += ", deployment keys"
		}
		fmt.Fprintf(&scope, "\n  %s (%s)", display, extra)
		for _, node := range home.Nodes {
			addr := node.Address
			if addr == "" {
				addr = "-"
			}
			imageText := node.Image
			if imageText != "" && node.Arch != "" {
				imageText = imageText + "/" + node.Arch
			} else if imageText == "" && node.Arch != "" {
				imageText = node.Arch
			} else if imageText == "" {
				imageText = "-"
			}
			specText := "-"
			if node.CPUs > 0 && node.Memory > 0 {
				specText = fmt.Sprintf("%d vCPU  %s RAM", node.CPUs, planSize(node.Memory))
			}
			pidSuffix := ""
			if node.PID > 0 {
				pidSuffix = fmt.Sprintf("  (pid %d", node.PID)
				if node.State == "orphaned" {
					pidSuffix += ", orphaned"
				}
				pidSuffix += ")"
			}
			fmt.Fprintf(&scope, "\n    %s  %s  %s  %s%s", node.Name, addr, imageText, specText, pidSuffix)
		}
	}
	var integrationActions []string
	if status.Integrations.SSHConfig.Installed {
		integrationActions = append(integrationActions, "remove "+displayHomePath(status.Integrations.SSHConfig.Fragment, userHome))
	}
	if status.Integrations.TimeAuto.Installed || status.Integrations.TimeAuto.Active {
		integrationActions = append(integrationActions, "remove the Barn time scheduler")
	}
	if len(integrationActions) > 0 {
		fmt.Fprintf(&scope, "\n  integrations: %s", strings.Join(integrationActions, ", "))
	}
	return scope.String()
}

func runNukeCommand(parent context.Context, ask bool, parallelism *int, stderr io.Writer) (_ commandOutcome, returnErr error) {
	discoverOpts := linuxvm.GlobalDiscoverOptions{BarnVersion: version.Version, ForNuke: true}
	if globalDiscoverTestHook != nil {
		globalDiscoverTestHook(&discoverOpts)
	}
	discoverCtx, cancelDiscover := context.WithTimeout(parent, 30*time.Second)
	discovered, err := linuxvm.DiscoverGlobal(discoverCtx, discoverOpts)
	cancelDiscover()
	if errors.Is(parent.Err(), context.Canceled) {
		return commandOutcome{}, ErrCancelled
	}
	if err != nil {
		return commandOutcome{}, newRuntimeError(err)
	}
	userHome, _ := os.UserHomeDir()
	nukeOpts := linuxvm.GlobalNukeOptions{
		GlobalDiscoverOptions: discoverOpts,
		Parallelism:           parallelism,
	}
	if globalNukeTestHook != nil {
		globalNukeTestHook(&nukeOpts)
	}
	if !linuxvm.GlobalNukeHasWork(discovered) {
		result, nukeErr := linuxvm.NukeGlobal(parent, discovered, nukeOpts)
		if nukeErr != nil {
			return commandOutcome{}, newRuntimeError(nukeErr)
		}
		return commandOutcome{
			payload: result,
			text: func(stdout, _ io.Writer) error {
				renderGlobalNuke(stdout, result, userHome)
				return nil
			},
		}, nil
	}

	if err := confirmNuke(ask, nukeScope(discovered, userHome), os.Stdin, stderr); err != nil {
		return commandOutcome{}, err
	}

	ctx, cancel := context.WithTimeout(parent, 10*time.Minute)
	defer cancel()
	progressItem := startLifecycleProgress(ctx, stderr, "nuke")
	nukeOpts.Progress = progressItem.Report
	result, nukeErr := linuxvm.NukeGlobal(ctx, discovered, nukeOpts)
	returnErr = nukeErr
	progressItem.Stop(returnErr)
	if errors.Is(parent.Err(), context.Canceled) {
		return commandOutcome{}, ErrCancelled
	}
	renderText := func(stdout, _ io.Writer) error {
		renderGlobalNuke(stdout, result, userHome)
		return nil
	}
	if nukeErr != nil {
		return commandOutcome{}, newCommandError(exitRuntime, nukeErr).withPayload(result).withText(renderText)
	}
	return commandOutcome{payload: result, text: renderText}, nil
}

func displayHomePath(path, userHome string) string {
	if path == "" || userHome == "" {
		return path
	}
	cleanHome := filepath.Clean(userHome)
	cleanPath := filepath.Clean(path)
	if cleanPath == cleanHome {
		return "~"
	}
	prefix := cleanHome + string(filepath.Separator)
	if strings.HasPrefix(cleanPath, prefix) {
		return "~/" + filepath.ToSlash(strings.TrimPrefix(cleanPath, prefix))
	}
	if evaluatedHome, err := filepath.EvalSymlinks(cleanHome); err == nil {
		evaluatedPrefix := evaluatedHome + string(filepath.Separator)
		if strings.HasPrefix(cleanPath, evaluatedPrefix) {
			return "~/" + filepath.ToSlash(strings.TrimPrefix(cleanPath, evaluatedPrefix))
		}
	}
	return path
}

func homeAddressSummary(home linuxvm.GlobalHomeStatus) string {
	var addresses []string
	for _, node := range home.Nodes {
		if node.Address != "" {
			addresses = append(addresses, node.Address)
		}
	}
	switch {
	case len(addresses) == 1:
		return addresses[0]
	case len(addresses) == 2:
		return addresses[0] + ", " + addresses[1]
	case len(addresses) > 2:
		return addresses[0] + ".." + addresses[len(addresses)-1]
	case home.Snapshots > 0:
		return fmt.Sprintf("(%d snapshots, %d persistent disks)", home.Snapshots, home.PersistentDisks)
	case home.PersistentDisks > 0:
		return fmt.Sprintf("(%d persistent disk(s))", home.PersistentDisks)
	case home.CIDR != "":
		return home.CIDR
	default:
		return "-"
	}
}

func homeAggregateSpec(home linuxvm.GlobalHomeStatus) string {
	totalCPU := 0
	var totalMem int64
	for _, node := range home.Nodes {
		totalCPU += node.CPUs
		totalMem += node.Memory
	}
	if totalCPU <= 0 || totalMem <= 0 {
		return "-"
	}
	return compactSpec(totalCPU, totalMem)
}

func homeNodeListSummary(home linuxvm.GlobalHomeStatus) string {
	if len(home.Nodes) == 0 {
		return "-"
	}
	names := make([]string, 0, len(home.Nodes))
	for _, node := range home.Nodes {
		names = append(names, node.Name)
	}
	if len(names) <= 3 {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s (+%d)", strings.Join(names[:3], ", "), len(names)-3)
}

func sameCanonicalPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ca, errA := filepath.EvalSymlinks(a)
	cb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ca == cb
}

func renderGlobalPS(stdout io.Writer, status linuxvm.GlobalStatus, userHome string) {
	if len(status.Homes) == 0 {
		printResultSummary(stdout, "ps", "unchanged", "empty — no Linux deployments or running Barn QEMU instances found")
		renderGlobalIntegrations(stdout, status.Integrations, userHome)
		return
	}

	homeRows := make([][]string, 0, len(status.Homes))
	for _, home := range status.Homes {
		label := displayHomePath(home.Root, userHome)
		if home.Current {
			label += " *"
		}
		sshCell := "-"
		if status.Integrations.SSHConfig.Installed && sameCanonicalPath(status.Integrations.SSHConfig.OwnerHome, home.Root) {
			sshCell = "active"
		}
		homeRows = append(homeRows, []string{
			label,
			home.State,
			homeNodeListSummary(home),
			fmt.Sprintf("%d/%d", home.RunningNodes, home.TotalNodes),
			homeAddressSummary(home),
			homeAggregateSpec(home),
			sshCell,
		})
	}
	printTable(stdout, []string{"HOME", "STATE", "NODES", "RUNNING", "ADDRESSES", "SPEC", "SSH"}, homeRows, 1)

	var nodeRows [][]string
	for _, home := range status.Homes {
		homeLabel := displayHomePath(home.Root, userHome)
		for _, node := range home.Nodes {
			addr := node.Address
			if addr == "" {
				addr = "-"
			}
			specText := "-"
			if node.CPUs > 0 && node.Memory > 0 {
				specText = compactSpec(node.CPUs, node.Memory)
			}
			archText := node.Arch
			if archText == "" {
				archText = "-"
			}
			pidText := "-"
			if node.PID > 0 {
				pidText = strconv.Itoa(node.PID)
			}
			note := node.Note
			if note == "" {
				note = "-"
			}
			nodeRows = append(nodeRows, []string{
				node.Name,
				homeLabel,
				addr,
				node.State,
				specText,
				archText,
				pidText,
				note,
			})
		}
	}
	if len(nodeRows) > 0 {
		bestEffortln(stdout)
		printTable(stdout, []string{"NODE", "HOME", "ADDRESS", "STATE", "SPEC", "ARCH", "PID", "NOTE"}, nodeRows, 3)
	}

	summaryState := "stopped"
	switch {
	case status.Summary.OrphanedNodes > 0:
		summaryState = "orphaned"
	case status.Summary.RunningNodes > 0:
		summaryState = "running"
	case status.Summary.ResidualHomes > 0 && status.Summary.TotalNodes == 0:
		summaryState = "residual"
	}
	summaryText := fmt.Sprintf("%d home(s), %d/%d Linux node(s) running", status.Summary.Homes, status.Summary.RunningNodes, status.Summary.TotalNodes)
	if status.Summary.OrphanedNodes > 0 {
		summaryText += fmt.Sprintf(", %d orphaned", status.Summary.OrphanedNodes)
	}
	if status.Summary.ResidualHomes > 0 {
		summaryText += fmt.Sprintf(", %d residual", status.Summary.ResidualHomes)
	}
	printResultSummary(stdout, "ps", summaryState, summaryText)
	renderGlobalIntegrations(stdout, status.Integrations, userHome)
}

func renderGlobalIntegrations(stdout io.Writer, integrations linuxvm.GlobalIntegrations, userHome string) {
	if integrations.SSHConfig.Installed {
		target := displayHomePath(integrations.SSHConfig.Fragment, userHome)
		if integrations.SSHConfig.OwnerHome != "" {
			target += " -> " + displayHomePath(integrations.SSHConfig.OwnerHome, userHome)
		}
		textField(stdout, 8, "ssh", target)
	}
	if integrations.TimeAuto.Installed || integrations.TimeAuto.Active {
		stateWord := "installed"
		if integrations.TimeAuto.Active {
			stateWord = "active"
		}
		target := stateWord
		if integrations.TimeAuto.RegisteredHomes {
			target = "registered deployments (" + stateWord + ")"
		} else if integrations.TimeAuto.OwnerHome != "" {
			target = displayHomePath(integrations.TimeAuto.OwnerHome, userHome) + " (" + stateWord + ")"
		}
		textField(stdout, 8, "time", target)
	}
}

func renderGlobalNuke(stdout io.Writer, result linuxvm.GlobalNukeResult, userHome string) {
	if len(result.Homes) == 0 && result.State == "unchanged" {
		printItemResult(stdout, "deployments", "unchanged", result.Message)
		return
	}
	if len(result.Homes) > 0 && !lifecycleProgressFrozen(stdout) {
		rows := make([][]string, 0, len(result.Homes))
		for _, home := range result.Homes {
			detail := home.Error
			if detail == "" {
				var parts []string
				if home.DestroyedNodes > 0 {
					parts = append(parts, fmt.Sprintf("destroyed %d VM(s)", home.DestroyedNodes))
				}
				if home.ReapedOrphans > 0 {
					parts = append(parts, fmt.Sprintf("reaped %d orphaned VM(s)", home.ReapedOrphans))
				}
				if home.DeletedPersistentDisks > 0 {
					parts = append(parts, fmt.Sprintf("deleted %d persistent disk(s)", home.DeletedPersistentDisks))
				}
				if len(parts) == 0 {
					parts = append(parts, "purged deployment keys and state")
				}
				detail = strings.Join(parts, "; ")
			}
			rows = append(rows, []string{displayHomePath(home.Root, userHome), home.Action, detail})
		}
		printTable(stdout, []string{"ITEM", "STATE", "MESSAGE"}, rows, 1)
	}
	printResultSummary(stdout, "nuke", result.State, result.Message)
	if result.Integrations.SSHConfig != nil && result.Integrations.SSHConfig.Changed {
		textField(stdout, 8, "ssh", fmt.Sprintf("%s %s", result.Integrations.SSHConfig.Action, displayHomePath(result.Integrations.SSHConfig.Fragment, userHome)))
	}
	if result.Integrations.TimeAuto != nil && result.Integrations.TimeAuto.Changed {
		textField(stdout, 8, "time", "removed the Barn time scheduler")
	}
	for _, warning := range result.Warnings {
		warningf(stdout, "%s", warning)
	}
}

func registerCurrentBarnHome(ctx context.Context, command, source string, stderr io.Writer) {
	root, err := state.ResolveDataRoot()
	if err != nil {
		return
	}
	// A failed command pointed at an unrelated directory must not bless
	// loose keys or disks as a Barn deployment.
	if command != "destroy" {
		if _, err := (state.Store{Root: root}).ReadDeployment(); err != nil {
			return
		}
	}
	registry, err := state.DefaultHomeRegistry()
	if err != nil {
		debugf(stderr, "resolve home registry: %v", err)
		return
	}
	regCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := registry.Register(regCtx, root, command, source); err != nil {
		debugf(stderr, "register BARN_HOME in %s: %v", registry.Dir, err)
	}
}

func removeCurrentBarnHome(ctx context.Context, stderr io.Writer) {
	root, err := state.ResolveDataRoot()
	if err != nil {
		return
	}
	registry, err := state.DefaultHomeRegistry()
	if err != nil {
		return
	}
	regCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := registry.Remove(regCtx, root); err != nil {
		debugf(stderr, "remove BARN_HOME from %s: %v", registry.Dir, err)
	}
}

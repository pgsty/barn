package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/pgsty/barn/internal/linuxvm"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/timejob"
	"github.com/pgsty/barn/internal/timesync"
	"github.com/spf13/cobra"
)

type timeAutoResult struct {
	timejob.Status
	Nodes         []linuxvm.ClockStatus `json:"nodes,omitempty"`
	Enabled       bool                  `json:"enabled"`
	DisabledNodes []string              `json:"disabled_nodes,omitempty"`
	LastRun       *linuxvm.TimeRun      `json:"last_run,omitempty"`
}

func newTimeCommand(stdout, stderr io.Writer) *cobra.Command {
	command := &cobra.Command{Use: "time", Short: "Inspect and synchronize Linux guest clocks with the host", Long: `Compare Linux guest clocks with the host over VirtIO (SSH for older guests).
Automatic checks are enabled by default. Use barn time auto disable before
running experiments that change guest time.
Time sync immediately sets selected running guests to the host clock, forwards
or backwards. Automatic checks correct offsets above two seconds. After a
snapshot restore the first sync also verifies the virtual hardware clock and
corrects system clock offsets above 500 ms. Barn leaves guest NTP configuration
and host time services unchanged.`, Example: `  barn time status
  barn time sync
  barn time auto enable`}
	configureHelpOnly(command, "time requires status, sync, or auto", stdout, stderr)
	for _, name := range []string{"status", "sync"} {
		var timeout time.Duration
		var automatic, ifDue, startup, scheduled bool
		child := &cobra.Command{Use: name + " [node...]", Short: map[string]string{"status": "Measure guest offsets and report NTP state", "sync": "Set running guest clocks to the host and verify the result"}[name], Long: map[string]string{
			"status": "Measure host-relative offsets, round-trip uncertainty and guest NTP state.\nOmitted node names select the entire applied deployment; stopped nodes are skipped.",
			"sync":   "Immediately set running Linux guest clocks to the host, forwards or backwards,\nthen verify the result. Omitted node names select the entire applied deployment.\nStopped nodes are skipped; unreachable nodes fail independently. The SSH fallback\nrequires Python 3 and passwordless sudo. Explicit sync also works when auto is off.",
		}[name], Example: "  barn time " + name + "\n  barn --json time " + name + " meta", Args: cobra.ArbitraryArgs, ValidArgsFunction: nodeCompletion(false, false), RunE: func(cmd *cobra.Command, nodes []string) (returnErr error) {
			if timeout < time.Second || timeout > 10*time.Minute {
				return newUsageError(errors.New("time --timeout must be between 1s and 10m"))
			}
			if !automatic && (ifDue || startup || scheduled) || scheduled && (len(nodes) != 0 || startup || ifDue) {
				return newUsageError(errors.New("invalid automatic time check"))
			}
			if !automatic {
				resolved, resolveErr := currentDeploymentResolved()
				if resolveErr != nil {
					return deploymentReadError(resolveErr)
				}
				if selectorErr := validateNodeSelectors(resolved, nodes, "deployment"); selectorErr != nil {
					return newUsageError(selectorErr)
				}
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			if scheduled {
				return checkRegisteredClocks(ctx)
			}
			var progressItem *progress
			if !automatic {
				progressItem = startOperationProgress(ctx, stderr, "Checking guest clocks", "time "+name)
				defer func() { progressItem.Stop(returnErr) }()
			}
			var installed chan error
			if startup {
				installed = make(chan error, 1)
				go func() { installed <- ensureClockTimer(ctx) }()
			}
			manager := linuxvm.Manager{Nodes: nodes, Progress: deferredProgressReporter(&progressItem)}
			report, err := manager.Time(ctx, timesync.Options{Sync: name == "sync", Automatic: automatic, Startup: startup, SkipBusy: ifDue, IfDue: ifDue})
			if startup {
				err = errors.Join(err, <-installed)
			}
			result := linuxvm.TimeRun{TimeReport: report, At: time.Now().UTC()}
			if err != nil {
				boundary := newCommandError(exitRuntime, err)
				result.Error = boundary.failure.Error
				if linuxvm.IsolatedPartial(err) == nil {
					result.Message = err.Error()
				}
			}
			outcome := commandOutcome{payload: result, text: func(writer, _ io.Writer) error { return renderTime(writer, result, automatic) }}
			if err != nil {
				if len(report.Nodes) == 0 {
					if !automatic && errors.Is(err, os.ErrNotExist) {
						return newConflictError(errNoDeployment)
					}
					return newCommandError(exitRuntime, err)
				}
				boundary := newCommandError(exitRuntime, err)
				if partial := linuxvm.IsolatedPartial(err); partial != nil {
					boundary.failure.Message = fmt.Sprintf("%d of %d node(s) failed", len(partial.Failures), partial.Total)
				}
				return boundary.withPayload(result).withText(outcome.text)
			}
			return collectCommandOutcome(cmd.Context(), outcome)
		}}
		child.Flags().DurationVar(&timeout, "timeout", time.Minute, "maximum time for all selected nodes")
		noFileCompletions(child, "timeout")
		if name == "sync" {
			child.Flags().BoolVar(&automatic, "automatic", false, "use the automatic drift threshold and source conflict check")
			if err := child.Flags().MarkHidden("automatic"); err != nil {
				panic(err)
			}
			for flag, target := range map[string]*bool{"startup": &startup, "if-due": &ifDue, "scheduled": &scheduled} {
				child.Flags().BoolVar(target, flag, false, "internal time worker")
				if err := child.Flags().MarkHidden(flag); err != nil {
					panic(err)
				}
			}
			noFileCompletions(child, "automatic")
		}
		command.AddCommand(child)
	}
	auto := &cobra.Command{Use: "auto", Short: "Manage automatic Linux guest clock checks", Long: `Automatic time synchronization is on by default. Startup, host resume and
access commands request background checks. A per-user launchd or systemd
task checks for resume every minute and checks running guests every five
minutes. One timer covers the user's registered Linux deployments.

Without node names, enable and disable change the user-wide policy. Named
exceptions apply to this BARN_HOME and survive restart and snapshot restore.
Global disable takes precedence. Guest NTP settings are independent.
If a scheduler change fails, Barn retains the new policy and reports a
nonzero exit status. Use status to inspect the policy and scheduler separately.`,
		Example: "  barn time auto status\n  barn time auto disable meta\n  barn time auto enable meta\n  barn time auto disable"}
	configureHelpOnly(auto, "time auto requires enable, disable, or status", stdout, stderr)
	for _, action := range []string{"enable", "disable", "status"} {
		child := &cobra.Command{Use: action, Short: map[string]string{
			"enable":  "Resume automatic checks globally or clear node exceptions",
			"disable": "Stop all automatic clock writes globally or for selected nodes",
			"status":  "Show global policy, local exceptions, scheduler health and latest check",
		}[action], Long: map[string]string{
			"enable":  "Enable automatic checks for this user or remove named exceptions in this BARN_HOME.\nGlobal disable still overrides individual nodes. Running guests are checked in the background.",
			"disable": "Disable automatic writes across startup, resume, access and scheduled checks.\nWith node names only those nodes in this BARN_HOME are excluded. Manual sync,\nthe initial hardware clock at boot and guest NTP settings remain independent.",
			"status":  "Show the global preference, node exceptions for this BARN_HOME, actual scheduler\nregistration and the latest automatic check. This does not contact the guests.",
		}[action], Example: "  barn time auto " + action, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, nodes []string) error {
			return runTimeAuto(cmd, action, nodes)
		}}
		if action != "status" {
			child.Use += " [node...]"
			child.Example += "\n  barn time auto " + action + " meta"
			child.Args = cobra.ArbitraryArgs
			child.ValidArgsFunction = nodeCompletion(false, false)
		}
		auto.AddCommand(child)
	}
	command.AddCommand(auto)
	return command
}

func formatTimeOffset(node linuxvm.TimeNode) string {
	if node.Before == nil {
		return "-"
	}
	if node.After == nil {
		return fmt.Sprintf("%+.3fms ±%.3fms", node.Before.OffsetMS, node.Before.UncertaintyMS)
	}
	return fmt.Sprintf("%+.3fms -> %+.3fms ±%.3fms", node.Before.OffsetMS, node.After.OffsetMS, node.After.UncertaintyMS)
}

func formatTimeNTP(node linuxvm.TimeNode) string {
	if node.Before == nil {
		return "-"
	}
	sync := "unknown"
	if node.NTP.Synchronized != nil {
		if *node.NTP.Synchronized {
			sync = "synced"
		} else {
			sync = "unsynced"
		}
	}
	detail := node.NTP.Service
	if source := strings.TrimSpace(node.NTP.Source); source != "" {
		if detail != "" && detail != "unknown" {
			detail += ", " + source
		} else {
			detail = source
		}
	}
	if detail == "" {
		return sync
	}
	return fmt.Sprintf("%s (%s)", sync, detail)
}

func formatTimeMessage(node linuxvm.TimeNode) string {
	if node.Error != "" {
		return node.Error
	}
	switch node.Action {
	case "adjusted":
		return "synchronized to host"
	case "within-threshold":
		if node.Before != nil && node.Before.RTCUnix != 0 {
			return "within ±500ms after restore, RTC verified"
		}
		return "within ±2s threshold"
	case "disabled":
		return "automatic synchronization disabled"
	case "recent":
		return "recently checked"
	case "skipped-stopped":
		return "guest is stopped"
	case "checked":
		return "measured against host"
	default:
		return ""
	}
}

func renderTime(writer io.Writer, result linuxvm.TimeRun, quiet bool) error {
	rows := make([][]string, 0, len(result.Nodes))
	for _, node := range result.Nodes {
		if quiet && node.Action != "adjusted" && node.Error == "" {
			continue
		}
		rows = append(rows, []string{node.Name, node.Transport, node.Action, formatTimeOffset(node), formatTimeNTP(node), formatTimeMessage(node)})
	}
	if quiet {
		if len(rows) > 0 {
			printTable(writer, []string{"NAME", "TRANSPORT", "STATE", "OFFSET", "NTP", "MESSAGE"}, rows, 1)
		}
		return outputWriteError(writer)
	}
	textField(writer, 10, "reference", fmt.Sprintf("host clock at %s (positive = guest ahead)", result.At.Format(time.RFC3339)))
	if len(rows) > 0 {
		printTable(writer, []string{"NAME", "TRANSPORT", "STATE", "OFFSET", "NTP", "MESSAGE"}, rows, 1)
	}
	if result.Message != "" {
		textField(writer, 10, "note", result.Message)
	}
	return outputWriteError(writer)
}

func runTimeAuto(cmd *cobra.Command, action string, nodes []string) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
	defer cancel()
	root, err := state.ResolveDataRoot()
	if err != nil {
		return newRuntimeError(err)
	}
	if len(nodes) > 0 {
		d, e := currentDeploymentResolved()
		if e != nil {
			return newUsageError(e)
		}
		if e = validateNodeSelectors(d, nodes, "deployment"); e != nil {
			return newUsageError(e)
		}
	}
	job, err := timejob.Current(root)
	if err != nil {
		return newRuntimeError(err)
	}
	var p timejob.Policy
	if action == "status" {
		p, err = timejob.ReadPolicy()
	} else {
		p, err = timejob.SetPolicy(ctx, root, nodes, action == "enable")
	}
	if err != nil {
		return newRuntimeError(err)
	}
	var changeErr error
	switch {
	case action == "enable" && p.Enabled:
		if _, e := (state.Store{Root: root}).ReadDeployment(); e == nil {
			registry, e := state.DefaultHomeRegistry()
			if e == nil {
				e = registry.Register(ctx, root, "time auto enable", "")
			}
			changeErr = e
			changeErr = errors.Join(changeErr, launchClockWorker(append([]string{"time", "sync", "--automatic", "--timeout", "45s"}, nodes...)))
		}
		changeErr = errors.Join(changeErr, job.Ensure(ctx))
	case action == "disable" && len(nodes) == 0:
		_, changeErr = job.Change(ctx, false)
	}
	status, probeErr := job.Status(ctx)
	if probeErr == nil && status.SchedulerError != "" {
		probeErr = errors.New(status.SchedulerError)
	}
	schedulerChange := action == "enable" && p.Enabled || action == "disable" && len(nodes) == 0
	if schedulerChange && changeErr == nil && probeErr == nil {
		if action == "enable" && (!status.Installed || !status.Active) {
			changeErr = errors.New("the time scheduler did not become active")
		}
		if action == "disable" && (status.Installed || status.Active) {
			changeErr = errors.New("the time scheduler is still installed or active")
		}
	}
	if e := errors.Join(changeErr, probeErr); e != nil {
		status.SchedulerError = e.Error()
	}
	// The timer is shared. Show the requested deployment, even when it was
	// registered later than the one that installed the job.
	status.DataRoot = root
	disabled, err := p.Exceptions(root)
	if err != nil {
		return newRuntimeError(err)
	}
	result := timeAutoResult{Status: status, Enabled: p.Enabled, DisabledNodes: disabled}
	result.Nodes, err = linuxvm.ReadClockStatus(root, p)
	if err != nil {
		return newRuntimeError(err)
	}
	result.LastRun, err = linuxvm.ReadLastTimeRun(root)
	if err != nil {
		return newRuntimeError(err)
	}
	render := func(writer, _ io.Writer) error {
		mode := "disabled"
		if result.Enabled {
			mode = "enabled"
		}
		summary := status.Scheduler + " inactive"
		if status.Installed && status.Active {
			summary = fmt.Sprintf("%s active, every %ds and after resume", status.Scheduler, status.CheckSeconds)
		}
		if result.Enabled && (!status.Installed || !status.Active) {
			summary += " (periodic checks unavailable)"
		}
		printItemResult(writer, "time-auto", mode, summary)
		textField(writer, 10, "barn home", root)
		if len(result.DisabledNodes) > 0 {
			textField(writer, 10, "excluded", strings.Join(result.DisabledNodes, ", "))
		}
		if status.SchedulerError != "" {
			textField(writer, 10, "warning", status.SchedulerError)
		}
		if len(result.Nodes) > 0 {
			rows := make([][]string, 0, len(result.Nodes))
			for _, node := range result.Nodes {
				mode := "enabled"
				if !node.Enabled {
					mode = "disabled"
				}
				at, delta := "-", "-"
				if !node.CheckedAt.IsZero() {
					at = node.CheckedAt.Local().Format("2006-01-02 15:04:05")
					if node.Transport != "" {
						delta = fmt.Sprintf("%+.3fms", node.OffsetMS)
					}
				}
				rows = append(rows, []string{node.Name, mode, node.Transport, delta, at})
			}
			printTable(writer, []string{"NAME", "POLICY", "TRANSPORT", "LAST OFFSET", "LAST SUCCESS"}, rows, 1)
		}
		if result.LastRun != nil && result.LastRun.Error != "" {
			return renderTime(writer, *result.LastRun, false)
		}
		return outputWriteError(writer)
	}
	if schedulerChange && status.SchedulerError != "" {
		boundary := newCommandError(exitRuntime, fmt.Errorf("saved time policy, but could not apply or verify the scheduler change: %s", status.SchedulerError))
		return boundary.withPayload(struct {
			timeAutoResult
			Error   string `json:"error"`
			Message string `json:"message"`
		}{result, boundary.failure.Error, boundary.failure.Message}).withText(render)
	}
	return collectCommandOutcome(cmd.Context(), commandOutcome{payload: result, text: render})
}

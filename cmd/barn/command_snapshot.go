package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/linuxvm"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func newSnapshotCommand(stdout, stderr io.Writer) *cobra.Command {
	root := &cobra.Command{Use: "snapshot", GroupID: "lifecycle", Short: "Save and restore named Linux VM disk snapshots",
		Long: `Save all attached disks, the seed and UEFI variables. Running VMs keep
running during save. Barn uses SSH to flush the guest setup files before
online capture. Disk contents are crash-consistent per VM, not across
a cluster. Coordinate application writes for a shared baseline. RAM, processes
and files in host shares are excluded. Stop all selected VMs before restore.
The next boot uses current host UTC and checks both the guest system clock
and virtual hardware clock once SSH is ready. --no-wait defers this check.
Snapshots stay in this BARN_HOME and depend on the original VM identities
and base images. Purge and nuke also remove snapshots.`,
		Example: `  barn snapshot save baseline
  barn snapshot list
  barn snapshot show baseline
  barn stop
  barn snapshot restore baseline --dry-run
  barn snapshot restore baseline
  barn start`}
	for _, def := range []struct {
		use, short string
		args       cobra.PositionalArgs
	}{
		{"save NAME [node...]", "Capture selected VMs without changing their power state", cobra.MinimumNArgs(1)},
		{"list", "List snapshots in this BARN_HOME", cobra.NoArgs},
		{"show NAME", "Inspect saved disks and restore compatibility", cobra.ExactArgs(1)},
		{"restore NAME", "Overwrite the stopped VMs in a saved group and leave them stopped", cobra.ExactArgs(1)},
		{"delete NAME", "Remove this snapshot without changing active disks", cobra.ExactArgs(1)},
	} {
		var opts linuxvm.SnapshotOptions
		var yes bool
		c := &cobra.Command{Use: def.use, Short: def.short, Args: def.args, ValidArgsFunction: cobra.NoFileCompletions}
		opts.Action = c.Name()
		c.Long = map[string]string{
			"save":    "Save all attached disks and boot files for the applied deployment or named nodes. Running guests stay online and require working Barn SSH for a readiness check and flush. Coordinate cluster writes before capture. Use --dry-run to check QEMU support, disk scope and free space.",
			"list":    "List the node count, capture mode, persistent disk count, file sizes and creation time for each saved snapshot. Damaged records are reported separately.",
			"show":    "Show the saved node identities, image digests, attached disks, excluded shares and current compatibility. Run restore --dry-run for full verification.",
			"restore": "Stop every member of the saved group first. Restore overwrites all captured disks and boot files and leaves guests stopped. The next boot starts at current host time. Use --dry-run to review. Unattended restores need --yes and, for persistent disks, --restore-persistent.",
			"delete":  "Remove one saved snapshot and its files from the current Barn home. Active disks and other snapshots stay unchanged. Use --yes for unattended removal.",
		}[opts.Action]
		c.Example = map[string]string{
			"save":    "  barn snapshot save baseline --dry-run\n  barn snapshot save baseline\n  barn snapshot save before-ddl node-1 node-2",
			"list":    "  barn snapshot list\n  barn --json snapshot list",
			"show":    "  barn snapshot show baseline",
			"restore": "  barn snapshot restore baseline --dry-run\n  barn snapshot restore baseline",
			"delete":  "  barn snapshot delete baseline --dry-run\n  barn snapshot delete baseline",
		}[opts.Action]
		if opts.Action == "restore" || opts.Action == "delete" {
			c.Flags().BoolVarP(&yes, "yes", "y", false, "confirm this destructive operation without prompting")
			c.Flags().StringVar(&opts.ExpectPlan, "expect-plan", "", "require the plan hash from a previous --dry-run")
			noFileCompletions(c, "yes", "expect-plan")
		}
		if opts.Action == "restore" {
			c.Flags().BoolVar(&opts.RestorePersistent, "restore-persistent", false, "also confirm overwriting all attached persistent disks")
			noFileCompletions(c, "restore-persistent")
		}
		if opts.Action != "list" && opts.Action != "show" {
			c.Flags().BoolVar(&opts.DryRun, "dry-run", false, "check the operation without writing or stopping VMs")
			noFileCompletions(c, "dry-run")
		}
		c.RunE = func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				opts.Name = args[0]
				args = args[1:]
			}
			if cmd.Flags().Changed("expect-plan") && opts.ExpectPlan == "" {
				return newUsageError(errors.New("empty --expect-plan"))
			}
			return runSnapshot(cmd.Context(), opts, args, yes, stdout, stderr)
		}
		root.AddCommand(c)
	}
	return root
}

func runSnapshot(parent context.Context, opts linuxvm.SnapshotOptions, nodes []string, yes bool, stdout, stderr io.Writer) error {
	ctx, id, err := operationContext(parent)
	if err != nil {
		return newRuntimeError(err)
	}
	manager := linuxvm.Manager{Nodes: nodes, OperationID: id}
	if !structuredOutput(stdout) {
		manager.Progress = func(e activity.Event) { _, _ = fmt.Fprintln(stderr, e.Message) }
	}
	if !yes && !opts.DryRun && (opts.Action == "restore" || opts.Action == "delete") {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return newUsageError(fmt.Errorf("snapshot %s requires --yes when stdin is not a terminal", opts.Action))
		}
		preview := opts
		preview.DryRun = true
		result, err := manager.Snapshot(ctx, preview)
		if err != nil {
			return snapshotError(err, result)
		}
		if err := printSnapshot(stderr, result); err != nil {
			return newRuntimeError(err)
		}
		prompts := []string{opts.Action + " " + opts.Name}
		if opts.Action == "restore" && result.Persistent > 0 && !opts.RestorePersistent {
			prompts = append(prompts, "overwrite persistent disks")
			opts.RestorePersistent = true
		}
		for _, prompt := range prompts {
			if err := confirmCLIAction(false, prompt, stderr); err != nil {
				if errors.Is(err, ErrCancelled) {
					return newCommandError(exitCancelled, err)
				}
				return newUsageError(err)
			}
		}
		opts.ExpectPlan = result.PlanHash
	}
	result, err := manager.Snapshot(ctx, opts)
	if !opts.DryRun && opts.Action != "list" && opts.Action != "show" {
		recordOperationPhase(parent, id, "snapshot-"+opts.Action, "finished", err, stderr)
	}
	if err != nil {
		return snapshotError(err, result)
	}
	var payload any = result
	if opts.Action == "list" {
		payload = map[string]any{"snapshots": result.Snapshots, "operation_id": id}
	}
	return collectCommandOutcome(parent, commandOutcome{payload: payload, text: func(out, _ io.Writer) error { return printSnapshot(out, result) }})
}

func snapshotError(err error, r linuxvm.SnapshotResult) error {
	boundary := newCommandError(exitRuntime, err).withOperation(r.OperationID)
	if r.DryRun || r.Action == "list" {
		return boundary.withPayload(struct {
			linuxvm.SnapshotResult
			Error   string `json:"error"`
			Message string `json:"message"`
		}{r, boundary.failure.Error, err.Error()}).withText(func(out, _ io.Writer) error {
			if r.Action != "list" && len(r.Nodes) == 0 {
				return nil
			}
			r.Blockers = nil // The command boundary prints the failure once.
			return printSnapshot(out, r)
		})
	}
	return boundary
}

func printSnapshot(w io.Writer, r linuxvm.SnapshotResult) error {
	var b strings.Builder
	if r.Action == "list" {
		t := tabwriter.NewWriter(&b, 0, 2, 2, ' ', 0)
		_, _ = fmt.Fprintln(t, "NAME\tNODES\tMODE\tPERSISTENT\tFILES\tCREATED")
		for _, m := range r.Snapshots {
			mode := m.Nodes[0].Mode
			for _, n := range m.Nodes {
				if mode != n.Mode {
					mode = "mixed"
				}
			}
			_, _ = fmt.Fprintf(t, "%s\t%d\t%s\t%d\t%s\t%s\n", m.Name, len(m.Nodes), mode, m.Persistent, progressBytes(m.Bytes), m.Created.Local().Format(time.RFC3339))
		}
		if err := t.Flush(); err != nil {
			return err
		}
	} else if r.DryRun || r.Action == "show" {
		_, _ = fmt.Fprintf(&b, "%s %s  scope=%s  nodes=%d  persistent=%d\n", r.Action, r.Name, r.Scope, len(r.Nodes), r.Persistent)
		if r.Action != "save" && r.ID != "" {
			_, _ = fmt.Fprintf(&b, "id=%s  saved=%s  files=%s\n", r.ID, r.Created.Local().Format(time.RFC3339), progressBytes(r.Bytes))
		}
		for _, n := range r.Nodes {
			_, _ = fmt.Fprintf(&b, "  %s  %s  %s  %s@%s/%s  %s  sha256=%s\n", n.Name, n.Mode, n.UUID, n.Image.Alias, n.Image.Release, n.Arch, n.Firmware, n.Image.Digest)
			if n.Mode == "live" {
				b.WriteString("    crash-consistent within this VM only\n")
			}
			if !n.Start.IsZero() {
				_, _ = fmt.Fprintf(&b, "    captured %s to %s\n", n.Start.Format(time.RFC3339Nano), n.End.Format(time.RFC3339Nano))
			}
			for _, f := range r.Files {
				if f.Node != n.Name {
					continue
				}
				label := ""
				if f.Persistent {
					label = " (persistent)"
				}
				_, _ = fmt.Fprintf(&b, "    %s  %s  %s%s\n", f.Path, planSize(f.Size), f.Mount, label)
			}
			for _, share := range n.Shares {
				_, _ = fmt.Fprintf(&b, "    excluded share %s -> %s\n", share.Host, share.Guest)
			}
		}
		if r.RequiredBytes > 0 && r.AvailableBytes > 0 {
			_, _ = fmt.Fprintf(&b, "Estimated copy %s, headroom %s, available %s\n", progressBytes(r.RequiredBytes), progressBytes(r.ReserveBytes), progressBytes(int64(r.AvailableBytes)))
		}
		if r.Action == "show" && len(r.Blockers) == 0 {
			b.WriteString("Identity and disk mapping match. Run restore --dry-run to verify contents.\n")
		}
		if r.Action == "restore" {
			b.WriteString("Restore replaces all listed disks, including persistent disks. VMs stay stopped.\n")
		}
		if r.Action == "delete" {
			b.WriteString("Delete this snapshot only. Active disks stay unchanged.\n")
		}
		for _, reason := range r.Blockers {
			_, _ = fmt.Fprintln(&b, "Blocked:", reason)
		}
		if r.PlanHash != "" {
			_, _ = fmt.Fprintln(&b, "plan_hash:", r.PlanHash)
		}
	} else {
		message := map[string]string{"save": "Saved", "delete": "Deleted", "restore": "Restored"}[r.Action]
		_, _ = fmt.Fprintf(&b, "%s snapshot %s (%d nodes, %d persistent disks)\n", message, r.Name, len(r.Nodes), r.Persistent)
		if r.Action == "restore" {
			b.WriteString("Restored VMs remain stopped. Run barn start to boot them.\n")
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

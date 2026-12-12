package main

import (
	"fmt"
	"io"
	"strconv"

	"github.com/pgsty/barn/internal/linuxvm"
	"github.com/pgsty/barn/internal/state"
	"github.com/spf13/cobra"
)

func newDFCommand() *cobra.Command {
	var details bool
	cmd := &cobra.Command{
		Use: "df", GroupID: "lifecycle", Short: "Show Linux virtual machine disk usage in this BARN_HOME", Args: cobra.NoArgs,
		Long: `Summarize regular files in this Barn home, excluding mac/ and symlinks.
VIRTUAL is the combined capacity of qcow2 disks. FILE SIZE includes sparse
regions. ALLOCATED counts filesystem blocks once per inode. Shared blocks
in clones can be counted more than once, so deleting files may free less.
Running VMs stay online. No files are created or removed.`,
		Example: "  barn df\n  barn df --details\n  barn --json df",
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, err := state.ResolveDataRoot()
			if err != nil {
				return newRuntimeError(err)
			}
			report, err := linuxvm.InspectDiskUsage(cmd.Context(), root, details)
			if err != nil {
				return newRuntimeError(err)
			}
			return collectCommandOutcome(cmd.Context(), commandOutcome{payload: report, text: func(out, _ io.Writer) error {
				return printDiskUsage(out, report)
			}})
		},
	}
	cmd.Flags().BoolVar(&details, "details", false, "list individual files by allocated bytes, largest first")
	noFileCompletions(cmd, "details")
	return cmd
}

func printDiskUsage(out io.Writer, r linuxvm.DiskUsage) error {
	row := func(name string, d linuxvm.DiskBytes) []string {
		return []string{name, strconv.Itoa(d.Files), progressBytes(d.VirtualBytes), progressBytes(d.FileBytes), progressBytes(d.AllocatedBytes)}
	}
	_, _ = fmt.Fprintln(out, r.DataRoot)
	var rows [][]string
	for _, c := range r.Categories {
		rows = append(rows, row(c.Category, c.DiskBytes))
	}
	rows = append(rows, row("TOTAL", r.Total))
	printTable(out, []string{"CATEGORY", "FILES", "VIRTUAL", "FILE SIZE", "ALLOCATED"}, rows, 1)
	_, _ = fmt.Fprintf(out, "Available on host filesystem: %s. Clones may share allocated blocks.\n", progressBytes(int64(r.AvailableBytes)))
	if len(r.Details) > 0 {
		rows = nil
		for _, item := range r.Details {
			rows = append(rows, []string{item.Category, progressBytes(item.VirtualBytes), progressBytes(item.FileBytes), progressBytes(item.AllocatedBytes), item.Path})
		}
		printTable(out, []string{"CATEGORY", "VIRTUAL", "FILE SIZE", "ALLOCATED", "PATH"}, rows, 1)
	}
	for _, warning := range r.Warnings {
		warningf(out, "%s", warning)
	}
	return outputWriteError(out)
}

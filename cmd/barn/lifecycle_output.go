package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pgsty/barn/internal/config"
	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/fsutil"
	"github.com/pgsty/barn/internal/linuxvm"
	"github.com/pgsty/barn/internal/state"
)

type lifecycleWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Detail  string `json:"detail,omitempty"`
	Next    string `json:"next,omitempty"`
}

type lifecycleRetryOptions struct {
	vmInputs
	Action, Repository string
	NoWait, Rollback   bool
	Parallelism        *int
}

func sshIntegrationWarning(action string, err error) lifecycleWarning {
	message := "SSH aliases could not be updated; use barn ssh to connect"
	if action == "remove" {
		message = "VM data removed; the old SSH aliases could not be removed"
	}
	next := "barn ssh-config --" + action
	if _, _, hinted := failure.Classify(err); hinted != "" {
		next = hinted
	}
	return lifecycleWarning{Code: "ssh_config", Message: message, Detail: err.Error(), Next: next}
}

func startupCommand(command string) bool {
	switch command {
	case "up", "start", "restart", "reload", "recreate":
		return true
	default:
		return false
	}
}

func lifecycleCanRetry(command string) bool {
	return startupCommand(command) || command == "resize"
}

func lifecycleProgressFrozen(out io.Writer) bool {
	state := outputContextFrom(out)
	return state != nil && state.finalProgress && state.stdoutTTY && state.format == outputText && !state.verbose
}

func printLifecycleResult(out io.Writer, command string, result lifecycleResult, noWait bool) {
	for _, node := range result.Nodes {
		if node.Error == "" {
			continue
		}
		found := false
		for _, failure := range result.Failures {
			found = found || failure.Node == node.Name
		}
		if !found {
			result.Failures = append(result.Failures, linuxvm.NodeFailure{Node: node.Name, Stage: "status", Error: node.Error})
		}
	}
	// Preparation can fail before a node has committed state. Keep it in the
	// denominator and final result without pretending it reached the runtime.
	known := make(map[string]bool)
	for _, node := range result.Nodes {
		known[node.Name] = true
	}
	for _, failure := range result.Failures {
		if !known[failure.Node] {
			result.Nodes = append(result.Nodes, linuxvm.NodeStatus{Name: failure.Node, State: state.Absent, Error: failure.Error})
			known[failure.Node] = true
		}
	}
	frozen := lifecycleProgressFrozen(out)
	if !frozen && (command == "status" || !startupCommand(command) || verboseOutput(out)) {
		if len(result.Failures) > 0 {
			status := result.Status
			status.Message = ""
			printStatusTable(out, status, false)
		} else {
			printPrivateStatus(out, result.Status)
		}
		if command == "status" {
			printMacHint(out)
		}
	} else if !frozen {
		ready, limited, unchecked := 0, 0, 0
		changed := len(result.UpdatedAliases) != 0
		for _, node := range result.Nodes {
			changed = changed || len(node.Repairs) != 0
			if node.Ready && node.Error == "" {
				ready++
				if len(node.Warnings) > 0 {
					limited++
				}
			} else if node.State == state.Running && node.Error == "" {
				unchecked++
			}
		}
		summary := fmt.Sprintf("%d/%d nodes ready", ready, len(result.Nodes))
		noun := "nodes"
		if len(result.Nodes) == 1 {
			noun = "node"
		}
		summaryState := "partial"
		switch {
		case noWait && len(result.Failures) == 0:
			summary = fmt.Sprintf("%d %s started; SSH not checked (--no-wait)", len(result.Nodes), noun)
			summaryState = "started"
		case allNodesReady(result.Status):
			summary = fmt.Sprintf("%d %s ready", ready, noun)
			summaryState = "ready"
			if limited > 0 {
				summary += fmt.Sprintf(", %d with limitations", limited)
				summaryState = "limited"
			} else if result.Message == "already running" && len(result.Warnings) == 0 && !changed {
				summary += ", unchanged"
			}
		default:
			if unchecked > 0 {
				summary += fmt.Sprintf(", %d running, unchecked", unchecked)
			}
		}
		if len(result.Failures) > 0 {
			summaryState = "failed"
			rows := make([][]string, 0, len(result.Nodes))
			for _, node := range result.Nodes {
				phase := string(node.State)
				if node.Ready {
					phase = "ready"
				} else if node.Error != "" && node.State == state.Running {
					phase = "SSH pending"
					for _, failure := range result.Failures {
						if failure.Node == node.Name && failure.Stage == "bootstrap" {
							phase = "setup failed"
						}
						if failure.Node == node.Name && failure.Stage == "guest-setup" {
							phase = "setup incomplete"
						}
					}
				}
				rows = append(rows, []string{node.Name, node.Address, compactSpec(node.CPUs, node.Memory), phase})
			}
			printTable(out, []string{"NAME", "ADDRESS", "SPEC", "STATE"}, rows, 3)
		}
		printResultSummary(out, command, summaryState, summary)
		var specifications []string
		for _, node := range result.Nodes {
			if value := compactSpec(node.CPUs, node.Memory); value != "-" {
				specifications = append(specifications, node.Name+": "+value)
			}
		}
		if len(specifications) > 0 {
			textField(out, 10, "SPEC", strings.Join(specifications, "; "))
		}
	}
	if frozen && result.Note != "" {
		textField(out, 5, "note", result.Note)
	}
	if len(result.UpdatedAliases) != 0 {
		textField(out, 10, "aliases", "updated for "+strings.Join(result.UpdatedAliases, ", "))
	}
	if len(result.Failures) > 0 {
		printNodeFailures(out, result.Source, result.Failures, result.retryOptions)
	}
	printGuestLimitations(out, result.Status, result.Source, result.retryOptions)
	for _, warning := range result.Warnings {
		warningf(out, "%s", warning.Message)
		if verboseOutput(out) && warning.Detail != "" {
			textField(out, 10, "detail", warning.Detail)
		}
		if warning.Next != "" {
			textField(out, 10, "retry", warning.Next)
		}
	}
	if !frozen && startupCommand(command) && (result.Message != "already running" || len(result.Warnings) > 0 || len(result.Failures) > 0) {
		for _, node := range result.Nodes {
			if node.Ready && node.Error == "" {
				textField(out, 10, "connect", "barn ssh "+node.Name)
			}
		}
	}
}

func printGuestLimitations(out io.Writer, status linuxvm.Status, source string, options lifecycleRetryOptions) {
	groups := make(map[string][]string)
	var repairNode string
	for _, node := range status.Nodes {
		for _, repair := range node.Repairs {
			infof(out, "%s: %s", node.Name, repair)
		}
		for _, warning := range node.Warnings {
			if node.State != state.Running && warning.Stage != "root-resize" {
				continue
			}
			detail := strings.Join(strings.Fields(warning.Detail), " ")
			label := map[string]string{"data-disks": "data disks", "hosts": "guest hostnames", "shares": "shared directories", "control-ssh": "node-to-node SSH", "private-network": "private network", "warning-state": "saved status"}[warning.Stage]
			if label == "" {
				label = warning.Stage
			}
			message := label + ": " + detail
			groups[message] = append(groups[message], node.Name)
			needsKeyRestore := warning.Stage == "control-ssh" && strings.Contains(warning.Detail, "restore the original deployment private key")
			if repairNode == "" && warning.Stage != "warning-state" && warning.Stage != "root-resize" && !needsKeyRestore {
				repairNode = node.Name
			}
		}
	}
	messages := make([]string, 0, len(groups))
	for message := range groups {
		messages = append(messages, message)
	}
	sort.Strings(messages)
	for index, message := range messages {
		if index == 3 && !verboseOutput(out) {
			warningf(out, "%d more limitations; barn status --verbose for details", len(messages)-index)
			break
		}
		names := groups[message]
		sort.Strings(names)
		warningf(out, "%s: %s", strings.Join(names, ", "), message)
	}
	if repairNode != "" {
		options.NoWait = false // Retrying guest setup requires a readiness check.
		textField(out, 10, "retry", lifecycleNodeCommand("up", source, []string{repairNode}, options))
	}
}

func printNodeFailures(out io.Writer, source string, failures []linuxvm.NodeFailure, options ...lifecycleRetryOptions) {
	groups := make(map[string][]string)
	var retry, start, stop, bootstrap, repair, booted []string
	for _, failure := range failures {
		message := strings.Join(strings.Fields(failure.Error), " ")
		groups[message] = append(groups[message], failure.Node)
		if failure.Stage == "bootstrap" {
			bootstrap = append(bootstrap, failure.Node)
		} else if failure.Stage == "guest-setup" {
			repair = append(repair, failure.Node)
		} else if failure.Stage == "start" {
			start = append(start, failure.Node)
			booted = append(booted, failure.Node)
		} else if failure.Stage == "stop" {
			stop = append(stop, failure.Node)
		} else {
			retry = append(retry, failure.Node)
			if failure.Stage != "prepare" {
				booted = append(booted, failure.Node)
			}
		}
	}
	messages := make([]string, 0, len(groups))
	for message := range groups {
		messages = append(messages, message)
	}
	sort.Strings(messages)
	for _, message := range messages {
		names := groups[message]
		sort.Strings(names)
		errorf(out, "%s: %s", strings.Join(names, ", "), message)
	}
	sort.Strings(retry)
	if len(repair) > 0 {
		sort.Strings(repair)
		repairOptions := lifecycleRetryOptions{}
		if len(options) > 0 {
			repairOptions = options[0]
		}
		repairOptions.NoWait = false
		textField(out, 10, "retry", lifecycleNodeCommand("up", source, repair, repairOptions))
		textField(out, 10, "logs", "barn logs "+repair[0])
	}
	if len(retry) > 0 {
		textField(out, 10, "retry", lifecycleRetryCommand(source, retry, options...))
	}
	if len(start) > 0 {
		sort.Strings(start)
		textField(out, 10, "retry", lifecycleNodeCommand("start", source, start, options...))
	}
	if len(stop) > 0 {
		sort.Strings(stop)
		textField(out, 10, "retry", lifecycleNodeCommand("stop", source, stop))
	}
	if len(booted) > 0 {
		// A node that failed before its VM existed has no console log.
		sort.Strings(booted)
		textField(out, 10, "logs", "barn logs "+booted[0])
	}
	if len(bootstrap) > 0 {
		sort.Strings(bootstrap)
		textField(out, 10, "logs", "barn logs "+bootstrap[0])
		textField(out, 10, "inspect", "barn ssh "+bootstrap[0])
		textField(out, 10, "rebuild", lifecycleNodeCommand("recreate", source, bootstrap, options...))
		textField(out, 10, "note", "rebuild replaces root and non-persistent disks; inspect first")
	}
}

func lifecycleRetryCommand(source string, nodes []string, options ...lifecycleRetryOptions) string {
	action := "up"
	if len(options) != 0 && options[0].Action != "" {
		action = options[0].Action
	}
	return lifecycleNodeCommand(action, source, nodes, options...)
}

// inventoryFlag is the -f a follow-up command needs to read the same
// inventory: none when discovery in the working directory finds it anyway.
func inventoryFlag(source string) string {
	if source == "" || source == "applied deployment state" {
		return ""
	}
	if _, discovered, err := config.Discover("", ""); err == nil && discovered == source {
		return ""
	}
	if cwd, err := os.Getwd(); err == nil {
		if relative, err := filepath.Rel(cwd, source); err == nil && !strings.HasPrefix(relative, "..") {
			source = relative
		}
	}
	return " -f " + fsutil.ShellQuote(source)
}

func lifecycleNodeCommand(action, source string, nodes []string, options ...lifecycleRetryOptions) string {
	command := "barn " + action
	readsConfig := lifecycleReadsConfig(action)
	if readsConfig {
		command += inventoryFlag(source)
	}
	if len(options) != 0 {
		option := options[0]
		if readsConfig {
			option.Action = action
			command += lifecycleOverrideFlags(option)
		}
		if readsConfig && action != "resize" && option.Repository != "" {
			command += " --repo " + fsutil.ShellQuote(option.Repository)
		}
		if lifecycleSupportsParallelism(action) && option.Parallelism != nil {
			command += fmt.Sprintf(" --parallel %d", *option.Parallelism)
		}
		if startupCommand(action) && option.NoWait {
			command += " --no-wait"
		}
		if (action == "up" || action == "reload") && option.Rollback {
			command += " --rollback"
		}
	}
	for _, node := range nodes {
		command += " " + fsutil.ShellQuote(node)
	}
	return command
}

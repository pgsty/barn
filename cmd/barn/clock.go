package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/pgsty/barn/internal/execx"
	"github.com/pgsty/barn/internal/linuxvm"
	"github.com/pgsty/barn/internal/state"
	"github.com/pgsty/barn/internal/timejob"
	"github.com/pgsty/barn/internal/timesync"
)

type lifecycleServices struct{ linuxvm.Manager }

func (lifecycleServices) QueueGuestTime(nodes []string) error {
	return queueClockCheck(nodes, true)
}

var launchClockWorker = execx.StartDetachedSelf

func queueClockCheck(nodes []string, startup bool) error {
	root, err := state.ResolveDataRoot()
	if err != nil {
		return err
	}
	policy, err := timejob.ReadPolicy()
	if err != nil || !policy.Enabled {
		return err
	}
	args := []string{"time", "sync", "--automatic", "--timeout", "45s"}
	if startup {
		args = append(args, "--startup")
	} else {
		args = append(args, "--if-due")
	}
	var selected []string
	for _, name := range nodes {
		if policy.Allows(root, name) {
			selected = append(selected, name)
		}
	}
	if !startup && (len(nodes) > 0 && len(selected) == 0 || !linuxvm.ClockCheckDue(root, selected)) {
		return nil
	}
	// For an all-disabled selection keep the original filter so it cannot
	// accidentally turn into an unqualified check of the whole deployment.
	if len(selected) == 0 {
		selected = nodes
	}
	return launchClockWorker(append(args, selected...))
}

// Scheduled checks stay within the registered, identity-verified roots of
// this user. Neither BARN_HOME nor a chdir is used to switch deployments.
func checkRegisteredClocks(ctx context.Context) error {
	registry, err := state.DefaultHomeRegistry()
	if err != nil {
		return err
	}
	homes, err := registry.List(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, home := range homes {
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), errors.Join(failures...))
		}
		manager := linuxvm.Manager{DataRoot: home.Root}
		_, err = manager.Time(ctx, timesync.Options{Sync: true, Automatic: true, SkipBusy: true, IfDue: true})
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", home.Root, err))
		}
	}
	return errors.Join(failures...)
}

func ensureClockTimer(ctx context.Context) error {
	root, err := state.ResolveDataRoot()
	if err != nil {
		return err
	}
	job, err := timejob.Current(root)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return job.Ensure(ctx)
}

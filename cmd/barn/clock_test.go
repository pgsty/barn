package main

import (
	"slices"
	"testing"

	"github.com/pgsty/barn/internal/timejob"
)

// The Go test binary is not the CLI executable. Never start a second test
// suite or register a job on the developer's machine from an integration test.
func init() {
	launchClockWorker = func([]string) error { return nil }
}

func TestClockWorkerQueueRespectsBothSwitches(t *testing.T) {
	root := t.TempDir()
	t.Setenv("BARN_HOME", root)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	previous := launchClockWorker
	defer func() { launchClockWorker = previous }()
	var jobs [][]string
	launchClockWorker = func(args []string) error { jobs = append(jobs, args); return nil }
	set := func(enable bool, nodes ...string) {
		t.Helper()
		if _, err := timejob.SetPolicy(t.Context(), root, nodes, enable); err != nil {
			t.Fatal(err)
		}
	}
	queue := func(start bool, nodes ...string) {
		t.Helper()
		if err := queueClockCheck(nodes, start); err != nil {
			t.Fatal(err)
		}
	}
	queue(true, "db")
	if len(jobs) != 1 || !slices.Contains(jobs[0], "--startup") || !slices.Contains(jobs[0], "--automatic") {
		t.Fatal(jobs)
	}
	set(false, "db")
	queue(false, "db")
	queue(true, "db", "api")
	if len(jobs) != 2 || slices.Contains(jobs[1], "db") || !slices.Contains(jobs[1], "api") {
		t.Fatal(jobs)
	}
	set(false)
	queue(true, "api")
	queue(false, "api")
	if len(jobs) != 2 {
		t.Fatal("queued writes with global switch off")
	}
	set(true)
	queue(false, "db")
	if len(jobs) != 2 {
		t.Fatal("global enable reset node exception")
	}
}

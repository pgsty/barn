package state

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestHomeRegistryRegisterListPruneAndRemove(t *testing.T) {
	configRoot := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configRoot)

	registry, err := DefaultHomeRegistry()
	if err != nil {
		t.Fatal(err)
	}
	records, err := registry.List(context.Background())
	if err != nil || len(records) != 0 {
		t.Fatalf("empty List = %#v, %v", records, err)
	}

	parent := t.TempDir()
	alpha := filepath.Join(parent, "barn-alpha")
	beta := filepath.Join(parent, "barn-beta")
	for _, dir := range []string{alpha, beta} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	var wait sync.WaitGroup
	errs := make(chan error, 8)
	for worker := 0; worker < 8; worker++ {
		wait.Add(1)
		target := alpha
		if worker%2 == 1 {
			target = beta
		}
		go func(root string) {
			defer wait.Done()
			errs <- registry.Register(context.Background(), root, "up", "/tmp/barn.yml")
		}(target)
	}
	wait.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	records, err = registry.List(context.Background())
	if err != nil || len(records) != 2 {
		t.Fatalf("registered List = %#v, %v", records, err)
	}

	// Removing one directory on disk causes List to drop and prune the stale hint.
	if err := os.RemoveAll(alpha); err != nil {
		t.Fatal(err)
	}
	records, err = registry.List(context.Background())
	if err != nil || len(records) != 1 || filepath.Base(records[0].Root) != "barn-beta" {
		t.Fatalf("pruned List = %#v, %v", records, err)
	}

	if err := registry.Remove(context.Background(), beta); err != nil {
		t.Fatal(err)
	}
	records, err = registry.List(context.Background())
	if err != nil || len(records) != 0 {
		t.Fatalf("after Remove List = %#v, %v", records, err)
	}
}

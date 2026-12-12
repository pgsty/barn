package qmp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

type Backup struct {
	ID     string
	Source string
	Target string
	Format string
	Top    bool
}

type Block struct {
	ReadOnly bool   `json:"ro"`
	Node     string `json:"node-name"`
	File     string `json:"file"`
	Format   string `json:"drv"`
	Image    struct {
		Backing string `json:"backing-filename"`
		Size    int64  `json:"virtual-size"`
	} `json:"image"`
}

type backupJob struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

type schemaEntry struct {
	Name     string `json:"name"`
	Argument string `json:"arg-type"`
	Members  []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"members"`
}

// Checking for a global OnCbwError enum is insufficient: older QEMU has the
// option on the filter but cannot pass it to blockdev-backup.
func backupSupported(schema []schemaEntry) bool {
	byName := map[string]schemaEntry{}
	for _, e := range schema {
		byName[e.Name] = e
	}
	for _, arg := range byName[byName["blockdev-backup"].Argument].Members {
		if arg.Name != "on-cbw-error" {
			continue
		}
		for _, value := range byName[arg.Type].Members {
			if value.Name == "break-snapshot" {
				return true
			}
		}
	}
	return false
}

func (c *Client) BackupSources(ctx context.Context, socket string) ([]Block, error) {
	var schema []schemaEntry
	if err := c.Execute(ctx, socket, "query-qmp-schema", nil, &schema); err != nil {
		return nil, err
	}
	if !backupSupported(schema) {
		return nil, errors.New("online snapshot requires blockdev-backup with on-cbw-error=break-snapshot (QEMU 10.1 or compatible), stop the target to save offline")
	}
	var jobs []backupJob
	if err := c.Execute(ctx, socket, "query-jobs", nil, &jobs); err != nil {
		return nil, err
	}
	if len(jobs) > 0 {
		return nil, fmt.Errorf("QEMU job %s already active", jobs[0].ID)
	}
	var blocks []struct {
		Inserted *Block `json:"inserted"`
	}
	if err := c.Execute(ctx, socket, "query-block", nil, &blocks); err != nil {
		return nil, err
	}
	var result []Block
	for _, b := range blocks {
		if b.Inserted != nil {
			result = append(result, *b.Inserted)
		}
	}
	return result, nil
}

func (c *Client) AttachBackups(ctx context.Context, socket string, disks []Backup) error {
	for _, b := range disks {
		args := map[string]any{"driver": b.Format, "node-name": b.ID, "file": map[string]string{"driver": "file", "filename": b.Target}}
		if err := c.Execute(ctx, socket, "blockdev-add", args, nil); err != nil {
			return err
		}
	}
	return nil
}

// Start all drives at a single per-VM instant. Individual completion allows
// recovery to inspect every outcome, including after a lost connection.
func (c *Client) StartBackups(ctx context.Context, socket string, disks []Backup) error {
	var actions []map[string]any
	for _, b := range disks {
		mode := "full"
		if b.Top {
			mode = "top"
		}
		data := map[string]any{"device": b.Source, "target": b.ID, "sync": mode, "job-id": "j-" + b.ID, "auto-dismiss": false, "on-cbw-error": "break-snapshot"}
		actions = append(actions, map[string]any{"type": "blockdev-backup", "data": data})
	}
	return c.Execute(ctx, socket, "transaction", map[string]any{"actions": actions, "properties": map[string]string{"completion-mode": "individual"}}, nil)
}

func (c *Client) WaitBackups(ctx context.Context, socket string, disks []Backup, abort bool) error {
	canceled := make(map[string]bool)
	for {
		var jobs []backupJob
		if err := c.Execute(ctx, socket, "query-jobs", nil, &jobs); err != nil {
			return err
		}
		current := map[string]backupJob{}
		for _, j := range jobs {
			current[j.ID] = j
		}
		done := true
		for _, b := range disks {
			id := "j-" + b.ID
			job, ok := current[id]
			if !ok {
				if abort {
					continue
				}
				return fmt.Errorf("missing backup job %s", id)
			}
			if job.Status == "concluded" {
				if !abort && job.Error != "" {
					return fmt.Errorf("backup %s: %s", id, job.Error)
				}
				continue
			}
			done = false
			if abort && !canceled[id] {
				err := c.Execute(ctx, socket, "job-cancel", map[string]string{"id": id}, nil)
				var race *Error
				if err != nil && !errors.As(err, &race) {
					return err
				}
				canceled[id] = true
			}
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Cleanup may be called after a partially accepted request or after an earlier
// cleanup lost its reply. Never cancel unrelated jobs or detach their devices.
func (c *Client) CleanupBackups(ctx context.Context, socket string, disks []Backup) error {
	if err := c.WaitBackups(ctx, socket, disks, true); err != nil {
		return err
	}
	var jobs []backupJob
	if err := c.Execute(ctx, socket, "query-jobs", nil, &jobs); err != nil {
		return err
	}
	for _, d := range disks {
		for _, job := range jobs {
			if job.ID == "j-"+d.ID {
				if err := c.Execute(ctx, socket, "job-dismiss", map[string]string{"id": job.ID}, nil); err != nil {
					return err
				}
			}
		}
	}
	var nodes []Block
	if err := c.Execute(ctx, socket, "query-named-block-nodes", map[string]bool{"flat": true}, &nodes); err != nil {
		return err
	}
	for _, d := range disks {
		for _, n := range nodes {
			if n.Node != d.ID {
				continue
			}
			if n.File != d.Target || !strings.HasPrefix(d.ID, "bs-") {
				return errors.New("snapshot target identity mismatch")
			}
			if err := c.Execute(ctx, socket, "blockdev-del", map[string]string{"node-name": n.Node}, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

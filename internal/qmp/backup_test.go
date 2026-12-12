package qmp

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestBackupCapabilityRequiresCommandOption(t *testing.T) {
	var schema []schemaEntry
	if err := json.Unmarshal([]byte(`[{"name":"blockdev-backup","arg-type":"1"},{"name":"1"},{"name":"2","members":[{"name":"on-cbw-error","type":"3"}]},{"name":"3","members":[{"name":"break-snapshot"}]}]`), &schema); err != nil {
		t.Fatal(err)
	}
	if backupSupported(schema) {
		t.Fatal("filter-only option cannot protect backup writes")
	}
	schema[0].Argument = "2"
	if !backupSupported(schema) {
		t.Fatal("valid capability missed")
	}
	schema[3].Members[0].Name = "break-guest-write"
	if backupSupported(schema) {
		t.Fatal("unsafe default accepted")
	}
}

func backupServer(t *testing.T, command string, check func(map[string]any) (any, error)) string {
	return startServer(t, func(d *json.Decoder, e *json.Encoder) error {
		if err := e.Encode(map[string]any{"QMP": map[string]any{}}); err != nil {
			return err
		}
		for _, name := range []string{"qmp_capabilities", command} {
			var req struct {
				Execute string         `json:"execute"`
				ID      string         `json:"id"`
				Args    map[string]any `json:"arguments"`
			}
			if err := d.Decode(&req); err != nil {
				return err
			}
			if req.Execute != name {
				return fmt.Errorf("got %s want %s", req.Execute, name)
			}
			var result any = map[string]any{}
			if name == command {
				var err error
				result, err = check(req.Args)
				if err != nil {
					return err
				}
			}
			if err := e.Encode(map[string]any{"id": req.ID, "return": result}); err != nil {
				return err
			}
		}
		return nil
	})
}

func TestBackupSubmitsOneProtectedTransaction(t *testing.T) {
	disks := []Backup{{ID: "a", Source: "root", Top: true}, {ID: "b", Source: "data0"}, {ID: "c", Source: "#block012"}}
	s := backupServer(t, "transaction", func(args map[string]any) (any, error) {
		actions := args["actions"].([]any)
		if len(actions) != 3 || args["properties"].(map[string]any)["completion-mode"] != "individual" {
			return nil, fmt.Errorf("bad transaction %v", args)
		}
		for i, a := range actions {
			action := a.(map[string]any)
			data := action["data"].(map[string]any)
			mode := "full"
			if i == 0 {
				mode = "top"
			}
			if action["type"] != "blockdev-backup" || data["sync"] != mode || data["on-cbw-error"] != "break-snapshot" || data["auto-dismiss"] != false || data["device"] != disks[i].Source || data["target"] != disks[i].ID {
				return nil, fmt.Errorf("unsafe backup action %v", a)
			}
		}
		return map[string]any{}, nil
	})
	if err := new(Client).StartBackups(t.Context(), s, disks); err != nil {
		t.Fatal(err)
	}
}

func TestBackupChecksEveryJobResult(t *testing.T) {
	for _, test := range []struct {
		name    string
		jobs    []backupJob
		success bool
	}{
		{"missing", []backupJob{{ID: "j-a", Status: "concluded"}}, false},
		{"failed", []backupJob{{ID: "j-a", Status: "concluded"}, {ID: "j-b", Status: "concluded", Error: "I/O failure"}}, false},
		{"complete", []backupJob{{ID: "j-b", Status: "concluded"}, {ID: "j-a", Status: "concluded"}}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := backupServer(t, "query-jobs", func(map[string]any) (any, error) { return test.jobs, nil })
			err := new(Client).WaitBackups(t.Context(), s, []Backup{{ID: "a"}, {ID: "b"}}, false)
			if (err == nil) != test.success {
				t.Fatalf("unexpected result %v", err)
			}
		})
	}
}

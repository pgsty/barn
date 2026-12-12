package timesync

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pgsty/barn/internal/spec"
)

func TestTimeAgentNeverFallsBackAfterHello(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "time-agent-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(dir) }()
	path := filepath.Join(dir, "clk.sock")
	if _, err := RunVirtIO(t.Context(), path, spec.ReadyMarker{}, Options{}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing channel: %v", err)
	}
	for _, failure := range []string{"stale", "identity", "disconnect", "cancel"} {
		t.Run(failure, func(t *testing.T) {
			listener, err := net.Listen("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = listener.Close() }()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				var msg map[string]any
				if json.NewDecoder(conn).Decode(&msg) != nil {
					return
				}
				answer := map[string]any{"ready": true, "protocol": 1, "nonce": msg["nonce"]}
				switch failure {
				case "cancel":
					cancel()
					return
				case "stale":
					answer["nonce"] = "prior connection"
				case "identity":
					answer["error"] = "wrong identity"
				}
				_ = json.NewEncoder(conn).Encode(answer)
			}()
			_, err = RunVirtIO(ctx, path, spec.ReadyMarker{Node: "meta"}, Options{Sync: true})
			<-done
			if err == nil || failure != "cancel" && errors.Is(err, ErrUnavailable) {
				t.Fatalf("invalid retry: %v", err)
			}
		})
	}
}

func TestTimeAgentIgnoresStaleRepliesAfterReconnect(t *testing.T) {
	stream := strings.NewReader(`{"nonce":"previous","error":"guest setup incomplete"}
{"nonce":"current","protocol":1,"ready":true}
`)
	if err := readHello(json.NewDecoder(stream), "current"); err != nil {
		t.Fatal(err)
	}
}

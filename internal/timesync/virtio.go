package timesync

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/pgsty/barn/internal/spec"
)

// AgentScript is also used on the legacy SSH path. Both transports apply
// exactly the same identity, latency, NTP conflict and adjustment checks.
func AgentScript() string { return guestScript }

var ErrUnavailable = errors.New("VirtIO time agent unavailable")

// RunVirtIO permits fallback only before the first sample request. Retrying
// over another transport after a clock write would risk applying it twice.
func RunVirtIO(ctx context.Context, path string, expected spec.ReadyMarker, options Options) (Result, error) {
	result := Result{Transport: "virtio"}
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", path)
	if err != nil {
		return result, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err = conn.SetDeadline(time.Now().Add(Timeout)); err != nil {
		return result, err
	}
	// Clear any partial request from a disconnected client. QEMU can accept a
	// connection before the guest driver or agent is listening.
	nonce := rand.Text()
	hello, err := json.Marshal(map[string]any{"op": "hello", "nonce": nonce, "expected": expected})
	if err != nil {
		return result, err
	}
	if _, err = conn.Write(append(append([]byte{'\n'}, hello...), '\n')); err != nil {
		return result, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if err = conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return result, err
	}
	decoder := json.NewDecoder(io.LimitReader(conn, 64<<10))
	encoder := json.NewEncoder(conn)
	if err = readHello(decoder, nonce); err != nil {
		return result, err
	}
	if err = conn.SetReadDeadline(time.Now().Add(Timeout)); err != nil {
		return result, err
	}
	// NTP diagnostics can be much slower than the initial device handshake.
	if err = encoder.Encode(map[string]string{"op": "status"}); err != nil {
		return result, err
	}
	status, err := receive(decoder)
	if err != nil {
		return result, err
	}
	if status.Nonce != nonce {
		return result, errors.New("unexpected time agent status session")
	}
	result, err = exchange(encoder, decoder, status.NTP, options)
	result.Transport = "virtio"
	if err != nil {
		return result, fmt.Errorf("VirtIO time exchange: %w", err)
	}
	return verifyResult(result, options)
}

// A serial stream can outlive a Unix socket connection. Discard replies to
// prior probes until the guest echoes this connection's challenge.
func readHello(decoder *json.Decoder, nonce string) error {
	stale := false
	for {
		reply, err := receive(decoder)
		if reply.Nonce != "" && reply.Nonce != nonce {
			stale = true
			continue
		}
		if err != nil {
			if stale {
				return fmt.Errorf("unexpected time agent session: %w", err)
			}
			var timeout net.Error
			if errors.Is(err, io.EOF) || errors.As(err, &timeout) && timeout.Timeout() {
				return fmt.Errorf("%w: %w", ErrUnavailable, err)
			}
			return err
		}
		if !reply.Ready || reply.Nonce != nonce || reply.Protocol != 1 {
			return errors.New("time agent did not confirm protocol and identity")
		}
		return nil
	}
}

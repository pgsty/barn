package openssh

import (
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"

	"github.com/pgsty/barn/internal/naming"
)

// HostKeyAlias derives the instance-scoped OpenSSH HostKeyAlias for a VM UUID.
// Forwarded localhost ports are reusable; host-key trust belongs to the VM instance.
func HostKeyAlias(uuid string) string {
	if uuid == "" {
		return ""
	}
	return fmt.Sprintf("barn-%x", sha256.Sum256([]byte(strings.ToLower(uuid))))
}

// SSHArgsForInstance builds isolated, host-key-pinned OpenSSH arguments for one
// localhost-forwarded Linux VM instance. Returns nil if user, alias, or paths
// cannot be safely represented.
func SSHArgsForInstance(user, key, knownHosts, alias string, port uint16, command ...string) []string {
	if !naming.ValidUsername(user) || alias == "" {
		return nil
	}
	knownHostsOption, err := QuoteConfigValue(knownHosts)
	if err != nil {
		return nil
	}
	args := []string{
		"-F", "/dev/null", "-i", key,
		"-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "LogLevel=ERROR",
		"-o", "UserKnownHostsFile=" + knownHostsOption,
		"-o", "ConnectTimeout=5", "-p", strconv.Itoa(int(port)), "--", user + "@127.0.0.1",
	}
	if len(command) > 0 {
		args = append(args, QuoteRemote(command))
	}
	quoted, err := QuoteConfigValue(alias)
	if err != nil {
		return nil
	}
	args = append([]string{"-o", "HostKeyAlias=" + quoted}, args...)
	return args
}

// QuoteRemote preserves argv boundaries across OpenSSH's string-valued exec
// request. Each argument is single-quoted and embedded quotes use the standard
// close/escaped-quote/reopen sequence.
func QuoteRemote(command []string) string {
	quoted := make([]string, 0, len(command))
	for _, argument := range command {
		quoted = append(quoted, "'"+strings.ReplaceAll(argument, "'", "'\"'\"'")+"'")
	}
	return strings.Join(quoted, " ")
}

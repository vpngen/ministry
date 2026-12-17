package main

import (
	"bytes"
	"context"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/vpngen/ministry/internal/core"
	"golang.org/x/crypto/ssh"
)

type netipAddrPort = netip.AddrPort

// callRealm runs one dispatcher verb on the realm (same dial/retry shape as
// ckvip's callRealmViparizeBrigadier, with the command given by the caller).
func callRealm(ctx context.Context, sshconf *ssh.ClientConfig, tag string, addr netip.AddrPort, cmd string) error {
	fmt.Fprintf(os.Stderr, "%s: %s#%s -> %s\n", tag, sshconf.User, addr, cmd)

	var (
		client   *ssh.Client
		err      error
		attempts int
	)

	for {
		client, err = ssh.Dial("tcp", addr.String(), sshconf)
		if err != nil {
			if attempts++; attempts > core.RealmConnectMaxAttempts {
				return core.ErrAttemptLimitExceeded
			}

			select {
			case <-ctx.Done():
				return fmt.Errorf("ssh dial: %w", ctx.Err())
			case <-time.After(core.RealmConnectSleepTimeout):
			}

			continue
		}

		break
	}
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("ssh session: %w", err)
	}
	defer session.Close()

	var b, e bytes.Buffer

	session.Stdout = &b
	session.Stderr = &e

	defer func() {
		if errstr := strings.TrimSpace(e.String()); errstr != "" {
			for _, line := range strings.Split(errstr, "\n") {
				fmt.Fprintf(os.Stderr, "%s: | %s\n", tag, line)
			}
		}
	}()

	if err := session.Run(cmd); err != nil {
		return fmt.Errorf("ssh run: %w", err)
	}

	return nil
}

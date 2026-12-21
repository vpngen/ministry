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

// callRealmOutput runs one dispatcher verb on the realm and returns its
// stdout (ckpro's callRealm with the output kept).
func callRealmOutput(ctx context.Context, sshconf *ssh.ClientConfig, addr netip.AddrPort, cmd string) ([]byte, error) {
	var (
		client   *ssh.Client
		err      error
		attempts int
	)

	for {
		client, err = ssh.Dial("tcp", addr.String(), sshconf)
		if err != nil {
			if attempts++; attempts > core.RealmConnectMaxAttempts {
				return nil, core.ErrAttemptLimitExceeded
			}

			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("ssh dial: %w", ctx.Err())
			case <-time.After(core.RealmConnectSleepTimeout):
			}

			continue
		}

		break
	}
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("ssh session: %w", err)
	}
	defer session.Close()

	var b, e bytes.Buffer

	session.Stdout = &b
	session.Stderr = &e

	defer func() {
		if errstr := strings.TrimSpace(e.String()); errstr != "" {
			for _, line := range strings.Split(errstr, "\n") {
				fmt.Fprintf(os.Stderr, "%s: | %s\n", LogTag, line)
			}
		}
	}()

	if err := session.Run(cmd); err != nil {
		return nil, fmt.Errorf("ssh run: %w", err)
	}

	return b.Bytes(), nil
}

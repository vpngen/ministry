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

// answerMax caps what a realm (and through it a node) may send back: a
// compromised node must not be able to balloon this 10-second job.
const answerMax = 1 << 20

// callRealmOutput runs one dispatcher verb on the realm and returns its
// stdout and stderr (ckpro's callRealm with the output kept). The caller
// decides whether the stderr is worth the journal: the realm prints one
// "-> prorequests ..." line per poll, which would be 8,640 lines a day.
func callRealmOutput(ctx context.Context, sshconf *ssh.ClientConfig, addr netip.AddrPort, cmd string) ([]byte, string, error) {
	var (
		client   *ssh.Client
		err      error
		attempts int
	)

	for {
		client, err = ssh.Dial("tcp", addr.String(), sshconf)
		if err != nil {
			if attempts++; attempts > core.RealmConnectMaxAttempts {
				return nil, "", core.ErrAttemptLimitExceeded
			}

			select {
			case <-ctx.Done():
				return nil, "", fmt.Errorf("ssh dial: %w", ctx.Err())
			case <-time.After(core.RealmConnectSleepTimeout):
			}

			continue
		}

		break
	}
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		return nil, "", fmt.Errorf("ssh session: %w", err)
	}
	defer session.Close()

	var b, e bytes.Buffer

	session.Stdout = &limitedWriter{w: &b, n: answerMax}
	session.Stderr = &limitedWriter{w: &e, n: 64 * 1024}

	if err := session.Run(cmd); err != nil {
		return nil, strings.TrimSpace(e.String()), fmt.Errorf("ssh run: %w", err)
	}

	return b.Bytes(), strings.TrimSpace(e.String()), nil
}

// logLines prints a multi-line stderr with the tag, one line each.
func logLines(text string) {
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			fmt.Fprintf(os.Stderr, "%s: | %s\n", LogTag, line)
		}
	}
}

// limitedWriter keeps the first n bytes and swallows the rest.
type limitedWriter struct {
	w *bytes.Buffer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n > 0 {
		keep := p
		if len(keep) > l.n {
			keep = keep[:l.n]
		}

		l.w.Write(keep)
		l.n -= len(keep)
	}

	return len(p), nil
}

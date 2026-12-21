//go:build (linux || darwin) && !disable_tailscale

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"sync"

	"tailscale.com/tsnet"
)

const mobileTailnetEnabled = true

// mobileTailnetDirectory is the directory of the tailnet state under a home
// directory (3.2). It is a directory of the state directory, so that it gets
// the same check as the state directory.
func mobileTailnetDirectory(home string) string {
	return filepath.Join(mobileStateDirectory(home), "tailscale")
}

// mobileTsnet is the real mobileTailnet (3.2): one tsnet.Server joins the
// tailnet and keeps its state and its device key in the 0700 directory.
type mobileTsnet struct {
	directory string
	server    *tsnet.Server
}

// newMobileTailnet builds the tailnet part of the bridge (3.7). The tests
// replace it. The real one holds a tsnet.Server.
var newMobileTailnet = func(home, name string, output io.Writer) (mobileTailnet, error) {
	directory := mobileTailnetDirectory(home)
	// 3.2: the directory is made 0700 and checked here, and checked again
	// before the join in Listen.
	if err := mobileMakePrivateDirectory(directory); err != nil {
		return nil, err
	}
	// 3.2.1: tsnet passes the same login URL line to UserLogf every 5 seconds
	// until the login is done. UserLogf writes only a line that differs from the
	// last one it wrote. tsnet calls it from several goroutines, so the last
	// line is held under a mutex.
	var (
		userLogMu   sync.Mutex
		userLogLast string
		userLogSet  bool
	)
	return &mobileTsnet{
		directory: directory,
		server: &tsnet.Server{
			// 3.2: the table of the tsnet.Server. Ephemeral keeps the node and
			// its URL across restarts, Logf stays unset so that the verbose
			// backend logs are discarded, and AuthKey stays empty so that tsnet
			// itself reads TS_AUTHKEY.
			Hostname:  name,
			Dir:       directory,
			Ephemeral: false,
			UserLogf: func(format string, args ...any) {
				line := fmt.Sprintf(format, args...)
				userLogMu.Lock()
				defer userLogMu.Unlock()
				if userLogSet && line == userLogLast {
					return
				}
				userLogLast = line
				userLogSet = true
				fmt.Fprintln(output, "tailscale: "+line)
			},
		},
	}, nil
}

// Listen joins the tailnet and starts the TLS listen of :443 (3.2). The state
// directory is checked again before the join, so that a changed directory stops
// the bridge before any of the tailnet is touched.
func (m *mobileTsnet) Listen(ctx context.Context) (net.Listener, string, error) {
	if err := mobileCheckPrivateDirectory(m.directory); err != nil {
		return nil, "", err
	}
	// Up starts the server and waits for the login (3.2). A closed ctx ends the
	// wait with the error of Up, which wraps ctx.Err(); Listen returns ctx.Err()
	// itself so that runMobile tells the login wait from a failure (3.7).
	status, err := m.server.Up(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
			return nil, "", ctxErr
		}
		return nil, "", err
	}
	// CertDomains of the status of Up is the first name of the https URL (3.2).
	// ListenTLS asks for the same names and fails without them, so the empty
	// case has no listener to close.
	if len(status.CertDomains) == 0 {
		return nil, "", errors.New("mobile tailnet has no https name")
	}
	listener, err := m.server.ListenTLS("tcp", ":443")
	if err != nil {
		return nil, "", err
	}
	return listener, "https://" + status.CertDomains[0], nil
}

// Close stops the server (3.7). tsnet.Server.Close returns net.ErrClosed on a
// second call, so Close keeps no state of its own and does not report that
// error.
func (m *mobileTsnet) Close() error {
	if err := m.server.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

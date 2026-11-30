// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package http

import (
	"context"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/nuxencs/seasonpackarr/internal/logger/loggertest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeListen returns the results of its errs in call order, and a listener after the last error. It records the network
// of each call.
type fakeListen struct {
	errs     []error
	networks []string
	listener net.Listener
}

func (f *fakeListen) listen(_ context.Context, network, _ string) (net.Listener, error) {
	f.networks = append(f.networks, network)
	if len(f.networks) <= len(f.errs) {
		return nil, f.errs[len(f.networks)-1]
	}
	return f.listener, nil
}

// fakeListener is a listener that the tests compare by identity only.
type fakeListener struct{ net.Listener }

func listenError(network string, err error) error {
	return &net.OpError{Op: "listen", Net: network, Err: os.NewSyscallError("socket", err)}
}

// A wildcard host listens with tcp on IPv4 and IPv6. Where IPv6 is broken, tcp fails, and tcp4 can still listen, so
// only a wildcard host retries. A port in use fails on each network, so it never retries.
func TestListen_RetriesWithTCP4OnlyForWildcardHost(t *testing.T) {
	noIPv6 := listenError("tcp", syscall.EAFNOSUPPORT)
	inUse := listenError("tcp", syscall.EADDRINUSE)
	tests := []struct {
		name         string
		host         string
		errs         []error
		wantNetworks []string
		wantErr      error
	}{
		{name: "empty host retries", host: "", errs: []error{noIPv6}, wantNetworks: []string{"tcp", "tcp4"}},
		{name: "0.0.0.0 retries", host: "0.0.0.0", errs: []error{noIPv6}, wantNetworks: []string{"tcp", "tcp4"}},
		{name: ":: retries", host: "::", errs: []error{noIPv6}, wantNetworks: []string{"tcp", "tcp4"}},
		{name: "fixed host does not retry", host: "127.0.0.1", errs: []error{noIPv6}, wantNetworks: []string{"tcp"}, wantErr: noIPv6},
		{name: "port in use does not retry", host: "0.0.0.0", errs: []error{inUse}, wantNetworks: []string{"tcp"}, wantErr: inUse},
		{name: "failed retry returns the first cause", host: "0.0.0.0", errs: []error{noIPv6, listenError("tcp4", syscall.EACCES)}, wantNetworks: []string{"tcp", "tcp4"}, wantErr: noIPv6},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeListen{errs: tt.errs, listener: &fakeListener{}}

			listener, err := listen(t.Context(), loggertest.New(), fake.listen, tt.host, 42069)

			assert.Equal(t, tt.wantNetworks, fake.networks)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Nil(t, listener)
				return
			}
			require.NoError(t, err)
			assert.Same(t, fake.listener, listener)
		})
	}
}

func TestListen_LogsBothFailuresOfARetry(t *testing.T) {
	log := newTraceLogger(t)
	fake := &fakeListen{errs: []error{listenError("tcp", syscall.EAFNOSUPPORT), listenError("tcp4", syscall.EACCES)}}

	_, err := listen(t.Context(), log, fake.listen, "0.0.0.0", 42069)

	require.Error(t, err)
	events := log.Events(t)
	require.Len(t, events, 2)
	assert.Contains(t, events[0]["error"], "address family not supported")
	assert.Contains(t, events[1]["error"], "permission denied")
}

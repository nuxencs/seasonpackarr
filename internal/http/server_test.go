// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package http

import (
	"context"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeListen returns the results of its errs in call order, and a listener after the last error. It records the network
// of each call.
type fakeListen struct {
	errs      []error
	networks  []string
	addresses []string
	listener  net.Listener
}

func (f *fakeListen) listen(_ context.Context, network, address string) (net.Listener, error) {
	f.networks = append(f.networks, network)
	f.addresses = append(f.addresses, address)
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

// A wildcard host listens with tcp on IPv4 and IPv6. Where IPv6 is broken, or only its port is in use, tcp fails and
// tcp4 can still listen, so only a wildcard host retries.
func TestListen_RetriesWithTCP4OnlyForWildcardHost(t *testing.T) {
	noIPv6 := listenError("tcp", syscall.EAFNOSUPPORT)
	inUse := listenError("tcp", errAddrInUse)
	const portHint = "stop the other program on this port, or set port (SEASONPACKARR__PORT) to a free port"
	tests := []struct {
		name         string
		host         string
		wantAddress  string
		errs         []error
		wantNetworks []string
		wantErr      error
		wantText     string
		wantWarnings int
	}{
		{name: "empty host retries", host: "", wantAddress: ":42069", errs: []error{noIPv6}, wantNetworks: []string{"tcp", "tcp4"}, wantWarnings: 1},
		{name: "0.0.0.0 retries", host: "0.0.0.0", wantAddress: "0.0.0.0:42069", errs: []error{noIPv6}, wantNetworks: []string{"tcp", "tcp4"}, wantWarnings: 1},
		{name: ":: retries", host: "::", wantAddress: "[::]:42069", errs: []error{noIPv6}, wantNetworks: []string{"tcp", "tcp4"}, wantWarnings: 1},
		{name: "fixed host does not retry", host: "127.0.0.1", wantAddress: "127.0.0.1:42069", errs: []error{noIPv6}, wantNetworks: []string{"tcp"}, wantErr: noIPv6},
		{name: "port in use on fixed host does not retry", host: "127.0.0.1", wantAddress: "127.0.0.1:42069", errs: []error{inUse}, wantNetworks: []string{"tcp"}, wantErr: inUse, wantText: portHint},
		{name: "IPv6 port in use listens with tcp4", host: "0.0.0.0", wantAddress: "0.0.0.0:42069", errs: []error{inUse}, wantNetworks: []string{"tcp", "tcp4"}, wantWarnings: 1},
		{name: "port in use on both networks logs nothing", host: "0.0.0.0", wantAddress: "0.0.0.0:42069", errs: []error{inUse, listenError("tcp4", errAddrInUse)}, wantNetworks: []string{"tcp", "tcp4"}, wantErr: inUse, wantText: portHint},
		{name: "[::] retries", host: "[::]", wantAddress: "[::]:42069", errs: []error{noIPv6}, wantNetworks: []string{"tcp", "tcp4"}, wantWarnings: 1},
		{name: ":: port in use on both networks logs nothing", host: "::", wantAddress: "[::]:42069", errs: []error{inUse, listenError("tcp4", errAddrInUse)}, wantNetworks: []string{"tcp", "tcp4"}, wantErr: inUse, wantText: portHint},
		{name: "failed retry returns the first cause", host: "0.0.0.0", wantAddress: "0.0.0.0:42069", errs: []error{noIPv6, listenError("tcp4", syscall.EACCES)}, wantNetworks: []string{"tcp", "tcp4"}, wantErr: noIPv6, wantWarnings: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := newTraceLogger(t)
			fake := &fakeListen{errs: tt.errs, listener: &fakeListener{}}

			listener, err := listen(t.Context(), log, fake.listen, tt.host, 42069)

			assert.Equal(t, tt.wantNetworks, fake.networks)
			for _, address := range fake.addresses {
				assert.Equal(t, tt.wantAddress, address)
			}
			assert.Len(t, log.Events(t), tt.wantWarnings)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Contains(t, err.Error(), tt.wantText)
				assert.Nil(t, listener)
				return
			}
			require.NoError(t, err)
			assert.Same(t, fake.listener, listener)
		})
	}
}

// A second listen on a held port gives the error of the platform, so this test checks the helper on each OS it runs on.
func TestAddrInUse_MatchesPortInUseOfThePlatform(t *testing.T) {
	held, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Close() })
	_, heldPortErr := new(net.ListenConfig).Listen(t.Context(), "tcp", held.Addr().String())
	require.Error(t, heldPortErr)
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "listen on a held port", err: heldPortErr, want: true},
		{name: "permission denied", err: listenError("tcp", syscall.EACCES), want: false},
		{name: "no IPv6", err: listenError("tcp", syscall.EAFNOSUPPORT), want: false},
		{name: "no error", err: nil, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, addrInUse(tt.err), "%v", tt.err)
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

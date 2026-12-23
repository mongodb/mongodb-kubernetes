package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/mongodb/mongodb-kubernetes/pkg/mongodbproxy"
)

const fakeMongodScript = `#!/bin/sh
trap 'exit 0' TERM
touch "$2.ready"
while true; do sleep 0.05; done
`

func newUnixClient(socketPath string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
			},
		},
		Timeout: 2 * time.Second,
	}
}

func socketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func setupFakeMongod(t *testing.T) (string, string) {
	t.Helper()
	dir := socketDir(t)
	bin := filepath.Join(dir, mongodbproxy.BinaryMongod)
	require.NoError(t, os.WriteFile(bin, []byte(fakeMongodScript), 0o755)) //nolint:gosec
	cfg := filepath.Join(dir, "mongod.conf")
	require.NoError(t, os.WriteFile(cfg, []byte("run"), 0o600))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	return dir, cfg
}

func waitSocketReady(t *testing.T, client *http.Client) {
	t.Helper()
	require.Eventually(t, func() bool {
		resp, err := client.Get("http://unix/v1/process")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 10*time.Millisecond, "proxy socket did not become ready")
}

func startFakeChild(t *testing.T, client *http.Client, cfg string) {
	t.Helper()
	body, err := json.Marshal(mongodbproxy.StartRequest{ConfigPath: cfg, Role: mongodbproxy.RoleMain})
	require.NoError(t, err)
	resp, err := client.Post("http://unix/v1/process/start", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Eventually(t, func() bool {
		_, err := os.Stat(cfg + ".ready")
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "fake mongod did not become ready")
}

func TestRunKeepsServingExitedStatusAfterTerminate(t *testing.T) {
	dir, cfg := setupFakeMongod(t)
	socketPath := filepath.Join(dir, "proxy.sock")
	client := newUnixClient(socketPath)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, zap.NewNop().Sugar(), "unix://"+socketPath, 3*time.Second, 100*time.Millisecond)
	}()

	waitSocketReady(t, client)
	startFakeChild(t, client, cfg)

	cancel()

	// After SIGTERM terminates mongod, the agent must still be able to observe StateExited over the socket.
	var observed mongodbproxy.Status
	require.Eventually(t, func() bool {
		resp, err := client.Get("http://unix/v1/process")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return false
		}
		return json.NewDecoder(resp.Body).Decode(&observed) == nil && observed.State == mongodbproxy.StateExited
	}, 2*time.Second, 10*time.Millisecond, "proxy closed socket before caller observed exited state")

	// Starting a new child during the drain window must still be rejected.
	body, err := json.Marshal(mongodbproxy.StartRequest{ConfigPath: cfg, Role: mongodbproxy.RoleMain})
	require.NoError(t, err)
	resp, err := client.Post("http://unix/v1/process/start", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

	// Once observed and quietWindow passes, run exits promptly without waiting for the full maxDrain.
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("proxy did not exit promptly after exited state was observed")
	}

	_, err = os.Stat(socketPath)
	assert.True(t, os.IsNotExist(err), "socket file should be removed on shutdown")
}

func TestRunExitsAfterMaxDrainWhenNoClientPolls(t *testing.T) {
	dir, cfg := setupFakeMongod(t)
	socketPath := filepath.Join(dir, "proxy.sock")
	client := newUnixClient(socketPath)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, zap.NewNop().Sugar(), "unix://"+socketPath, 150*time.Millisecond, 50*time.Millisecond)
	}()

	waitSocketReady(t, client)
	startFakeChild(t, client, cfg)

	cancel()
	start := time.Now()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("proxy did not exit after maxDrain elapsed")
	}
	assert.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond)
}

func TestRunSkipsDrainWhenIdle(t *testing.T) {
	dir := socketDir(t)
	socketPath := filepath.Join(dir, "proxy.sock")
	client := newUnixClient(socketPath)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, zap.NewNop().Sugar(), "unix://"+socketPath, 3*time.Second, 500*time.Millisecond)
	}()

	waitSocketReady(t, client)

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(1 * time.Second):
		t.Fatal("idle proxy waited for drain instead of exiting immediately")
	}
}

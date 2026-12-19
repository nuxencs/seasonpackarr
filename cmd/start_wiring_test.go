// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package cmd

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nuxencs/seasonpackarr/internal/domain"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The in-process start tests run start through execute, with a temporary config directory and a literal environment.
// They check the wiring of start (load, logger, watch, database, server) through what a user sees.

const (
	startTestToken = "start-test-token"
	// startWait bounds the wait for start to return. It is longer than serverShutdownTimeout, so a slow shutdown fails
	// as a shutdown.
	startWait = serverShutdownTimeout + 5*time.Second
	// conditionWait bounds each wait for a state that start reaches in a short time, such as a served port or a reload.
	conditionWait = 5 * time.Second
)

// newStartConfig returns a valid config.yaml that serves on the loopback port and logs at debug level into logPath.
// clients is the YAML of the clients map.
func newStartConfig(port int, token, logPath, clients string) string {
	return fmt.Sprintf("host: 127.0.0.1\nport: %d\napiToken: %s\nlogLevel: DEBUG\nlogPath: %q\nclients:\n%s", port, token, logPath, clients)
}

// newQbitClientConfig returns the YAML of a qBittorrent client without credentials, so its adapter connects without a
// login. A fake API at a loopback port answers each torrent read with an empty list.
func newQbitClientConfig(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/torrents/info", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "[]")
	})
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)
	return fmt.Sprintf("  default:\n    type: qbittorrent\n    host: %s\n    username: \"\"\n    password: \"\"\n    import:\n      category: tv\n", api.URL)
}

// reservePort returns a free loopback port. Another process can take it between the close and the listen of start.
// The tests accept this short window, so the server needs no listener input.
func reservePort(t *testing.T) int {
	t.Helper()
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	return port
}

// keepLogLevel restores the global log level that start sets through the service logger.
func keepLogLevel(t *testing.T) {
	t.Helper()
	previous := zerolog.GlobalLevel()
	t.Cleanup(func() { zerolog.SetGlobalLevel(previous) })
}

func writeConfig(t *testing.T, dir, contents string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(contents), 0o600))
}

// startClient sends each request on its own connection. A pooled connection that no request used delays the shutdown
// of the server by 5 seconds, because http.Server.Shutdown waits that long for a new connection. The timeout keeps a
// request that gets no response from blocking the deadline check of waitFor.
var startClient = &http.Client{
	Timeout:   time.Second,
	Transport: &http.Transport{DisableKeepAlives: true},
}

// startRun is one start command that runs in-process until its context ends.
type startRun struct {
	port int
	// clientHost is the address that the test requests go to.
	clientHost string
	cancel     context.CancelFunc
	// finished closes when execute returns. Its close orders the writes of the result fields before the reads.
	finished       chan struct{}
	code           int
	stdout, stderr string
}

// launchStart runs start with dir as its config directory and environ as its environment, and returns at once.
// With an empty dir, start gets no --config flag.
func launchStart(t *testing.T, dir string, port int, environ []string) *startRun {
	t.Helper()
	keepLogLevel(t)
	args := []string{"start"}
	if dir != "" {
		args = append(args, "--config", dir)
	}
	ctx, cancel := context.WithCancel(t.Context())
	run := &startRun{port: port, clientHost: "127.0.0.1", cancel: cancel, finished: make(chan struct{})}
	go func() {
		defer close(run.finished)
		var stdout, stderr bytes.Buffer
		run.code = execute(ctx, args, environ, &stdout, &stderr)
		run.stdout, run.stderr = stdout.String(), stderr.String()
	}()
	t.Cleanup(func() {
		cancel()
		run.wait(t)
	})
	return run
}

// runStart runs start with an empty environment and waits until it serves on port.
func runStart(t *testing.T, dir string, port int) *startRun {
	t.Helper()
	run := launchStart(t, dir, port, nil)
	run.requireServes(t)
	return run
}

// requireServes waits until start serves on its port.
func (r *startRun) requireServes(t *testing.T) {
	t.Helper()
	require.True(t, waitFor(conditionWait, func() bool {
		// The result fields are safe to read only after finished closed.
		if r.returned() {
			require.FailNow(t, "start returned before it served", "exit code %d: %s", r.code, r.stderr)
		}
		return r.live(t)
	}), "start did not serve")
}

func (r *startRun) returned() bool {
	select {
	case <-r.finished:
		return true
	default:
		return false
	}
}

// wait returns the exit code of start after it returned.
func (r *startRun) wait(t *testing.T) int {
	t.Helper()
	select {
	case <-r.finished:
		return r.code
	case <-time.After(startWait):
		require.Fail(t, "start did not return")
		return 0
	}
}

// live reports whether the liveness endpoint answers.
func (r *startRun) live(t *testing.T) bool {
	t.Helper()
	return r.send(t, http.MethodGet, "/api/healthz/liveness", "") == http.StatusOK
}

// post sends a candidate check with an empty body and token in the X-API-Token header, and returns the status code.
// An authorized request fails with the decoding error, so the code shows whether start accepted the token.
func (r *startRun) post(t *testing.T, token string) int {
	t.Helper()
	return r.send(t, http.MethodPost, "/api/candidate", token)
}

// send returns the status code of the response, or 0 when no server answers.
func (r *startRun) send(t *testing.T, method, path, token string) int {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, "http://"+net.JoinHostPort(r.clientHost, strconv.Itoa(r.port))+path, nil)
	require.NoError(t, err)
	if token != "" {
		request.Header.Set("X-API-Token", token)
	}
	response, err := startClient.Do(request)
	if err != nil {
		return 0
	}
	require.NoError(t, response.Body.Close())
	return response.StatusCode
}

// waitFor reports whether condition became true within timeout.
func waitFor(timeout time.Duration, condition func() bool) bool {
	deadline := time.Now().Add(timeout)
	for !condition() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

// logEvent is the part of a log file line that the tests read.
type logEvent struct {
	Level             string   `json:"level"`
	Message           string   `json:"message"`
	ClientName        string   `json:"clientname"`
	Clients           []string `json:"clients"`
	Folder            string   `json:"folder"`
	EpisodeFiles      int      `json:"episode_files"`
	SourceFolderFiles int      `json:"source_folder_files"`
}

// hasLogEvent reports whether the log file at path holds an event that match accepts.
func hasLogEvent(t *testing.T, path string, match func(logEvent) bool) bool {
	t.Helper()
	contents, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	require.NoError(t, err)
	for line := range bytes.Lines(contents) {
		var event logEvent
		// The last line can be half written, and the tests read only complete events.
		if err := jsonv2.Unmarshal(line, &event, jsontext.AllowDuplicateNames(true)); err == nil && match(event) {
			return true
		}
	}
	return false
}

func TestStartCommand_ReturnsConfigLoadError(t *testing.T) {
	secrets := map[string]string{
		"apiToken":        "sentinel-start-api-token",
		"client password": "sentinel-start-client-password",
		"Prowlarr apiKey": "sentinel-start-prowlarr-api-key",
		"Discord webhook": "sentinel-start-discord-webhook-token",
		"Shoutrrr URL":    "sentinel-start-ntfy-topic",
		"port variable":   "sentinel-start-port-value",
	}
	valid := `host: 127.0.0.1
port: {port}
apiToken: sentinel-start-api-token
clients:
  default:
    type: qbittorrent
    host: http://qbittorrent
    port: 8080
    password: sentinel-start-client-password
    import:
      category: tv-hd
search:
  prowlarrURL: http://prowlarr:9696
  apiKey: sentinel-start-prowlarr-api-key
notifications:
  discord: https://discord.com/api/webhooks/123/sentinel-start-discord-webhook-token
  shoutrrr: ["ntfy://ntfy.sh/sentinel-start-ntfy-topic"]
`
	tests := map[string]struct {
		replace []string
		env     []string
		legacy  bool
		want    string
	}{
		"YAML syntax error after the apiToken": {
			replace: []string{"clients:\n", "clients: [\n"},
			want:    "Error: reading config file ",
		},
		"port next to the password is not a number": {
			replace: []string{"port: 8080", "port: not-a-port"},
			want:    "Error: decoding config file ",
		},
		"password is a map": {
			replace: []string{"password: sentinel-start-client-password", "password: {value: sentinel-start-client-password}"},
			want:    "Error: decoding config file ",
		},
		"Shoutrrr URL is invalid": {
			replace: []string{"ntfy://ntfy.sh/sentinel-start-ntfy-topic", "gotify://gotify.example/sentinel-start-ntfy-topic"},
			want:    "notifications.shoutrrr[0] (gotify)",
		},
		"port variable is not a number": {
			env:  []string{"SEASONPACKARR__PORT=sentinel-start-port-value"},
			want: "environment variable SEASONPACKARR__PORT is not an integer",
		},
		"apiToken variable ends with a line break": {
			env:  []string{"SEASONPACKARR__API_TOKEN=sentinel-start-api-token\n"},
			want: "environment variable SEASONPACKARR__API_TOKEN contains a control character",
		},
		"client password variable has a control character": {
			env:  []string{"SEASONPACKARR__CLIENTS_DEFAULT_PASSWORD=sentinel-start-client-password\x01"},
			want: "environment variable SEASONPACKARR__CLIENTS_DEFAULT_PASSWORD contains a control character",
		},
		"apiToken file variable points to missing path": {
			env:  []string{"SEASONPACKARR__API_TOKEN_FILE=sentinel-start-api-token"},
			want: "environment variable SEASONPACKARR__API_TOKEN_FILE could not be read:",
		},
		"apiToken and apiToken file conflict": {
			env: []string{
				"SEASONPACKARR__API_TOKEN=sentinel-start-api-token",
				"SEASONPACKARR__API_TOKEN_FILE=/run/secrets/sentinel-start-api-token",
			},
			want: "environment variables SEASONPACKARR__API_TOKEN and SEASONPACKARR__API_TOKEN_FILE cannot both be set",
		},
		"legacy config.toml": {
			legacy: true,
			want:   "Error: A legacy 'config.toml' file has been detected.",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			keepLogLevel(t)
			port := reservePort(t)
			invalid := strings.ReplaceAll(valid, "{port}", fmt.Sprint(port))
			if tt.replace != nil {
				replaced := strings.NewReplacer(tt.replace...).Replace(invalid)
				require.NotEqual(t, invalid, replaced, "the replacement matched nothing")
				invalid = replaced
			}
			dir := t.TempDir()
			writeConfig(t, dir, invalid)
			if tt.legacy {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), nil, 0o600))
			}
			environ := append([]string{"SEASONPACKARR__UNKNOWN_SETTING=value"}, tt.env...)

			run := launchStart(t, dir, port, environ)

			// The port must stay closed until start returns, so a config that start wrongly accepts fails at once.
			require.True(t, waitFor(startWait, func() bool {
				require.False(t, run.live(t), "start serves an invalid config")
				return run.returned()
			}), "start did not return")
			require.Equal(t, 1, run.wait(t), run.stderr)
			assert.Empty(t, run.stdout)
			// An unknown variable can explain the load error, so start prints it before the error.
			warning, errLine, ok := strings.Cut(run.stderr, "\n")
			require.True(t, ok, run.stderr)
			assert.Equal(t, "warning: unknown environment variable SEASONPACKARR__UNKNOWN_SETTING; seasonpackarr ignores it", warning)
			assert.Equal(t, 1, strings.Count(run.stderr, "warning:"), run.stderr)
			// The secret checks prove nothing without the load error.
			require.True(t, strings.HasPrefix(errLine, "Error: "), run.stderr)
			require.Contains(t, errLine, tt.want, run.stderr)
			for kind, secret := range secrets {
				assert.NotContains(t, run.stderr, secret, "start output holds the %s", kind)
			}
			assert.NoFileExists(t, filepath.Join(dir, "seasonpackarr.db"))
		})
	}
}

// Many services take the config file in --config. start takes its directory, so the path of config.yaml must give an
// error that says so, and it must create no directory named config.yaml.
func TestStartCommand_ConfigFlagWithFilePathNamesTheDirectoryRule(t *testing.T) {
	for name, exists := range map[string]bool{"existing config.yaml": true, "new config.yaml": false} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			configFile := filepath.Join(dir, "config.yaml")
			if exists {
				writeConfig(t, dir, "clients: {}\n")
			}

			run := launchStart(t, configFile, 0, []string{"HOME=" + t.TempDir()})

			require.Equal(t, 1, run.wait(t), run.stderr)
			assert.Contains(t, run.stderr, "--config takes the directory of config.yaml, for example --config "+dir)
			assert.NotContains(t, run.stderr, "mkdir")
			if exists {
				assert.FileExists(t, configFile)
			} else {
				assert.NoFileExists(t, configFile)
				assert.NoDirExists(t, configFile)
			}
		})
	}
}

// A binary user who runs start before a config exists must learn where start searched and that --config creates the file.
func TestStartCommand_WithoutConfigFileNamesSearchedPathsAndConfigFlag(t *testing.T) {
	home := t.TempDir()
	t.Chdir(t.TempDir())

	run := launchStart(t, "", 0, []string{"HOME=" + home})

	require.Equal(t, 1, run.wait(t), run.stderr)
	assert.Contains(t, run.stderr, "searched ./config.yaml, "+home+"/.config/seasonpackarr/config.yaml, "+home+"/.seasonpackarr/config.yaml;")
	assert.Contains(t, run.stderr, `run "seasonpackarr start --config <directory>" to create config.yaml in that directory`)
}

// The systemd unit runs start with --config and the working directory "/", so a relative logPath such as the example
// "logs/seasonpackarr.log" must resolve beside config.yaml, as the database does.
func TestStartCommand_WritesRelativeLogPathBesideConfig(t *testing.T) {
	configDir, workDir := t.TempDir(), t.TempDir()
	t.Chdir(workDir)
	port := reservePort(t)
	writeConfig(t, configDir, newStartConfig(port, startTestToken, "logs/seasonpackarr.log", "  {}\n"))

	run := runStart(t, configDir, port)
	run.cancel()
	require.Equal(t, 0, run.wait(t), run.stderr)

	assert.True(t, hasLogEvent(t, filepath.Join(configDir, "logs", "seasonpackarr.log"), func(event logEvent) bool {
		return event.Message == "Starting seasonpackarr"
	}), "the log file beside config.yaml has no start line")
	assert.NoDirExists(t, filepath.Join(workDir, "logs"))
}

func TestStartCommand_ServesAuthenticatedEndpoint(t *testing.T) {
	dir := t.TempDir()
	port := reservePort(t)
	writeConfig(t, dir, newStartConfig(port, startTestToken, filepath.Join(dir, "seasonpackarr.log"), "  {}\n"))

	run := runStart(t, dir, port)

	assert.Equal(t, http.StatusUnauthorized, run.post(t, ""))
	assert.Equal(t, http.StatusUnauthorized, run.post(t, "wrong-token"))
	assert.Equal(t, domain.StatusDecodingError.Code(), run.post(t, startTestToken))
	assert.FileExists(t, filepath.Join(dir, "seasonpackarr.db"))
}

// withHost returns config with its service host set to host.
func withHost(t *testing.T, config, host string) string {
	t.Helper()
	require.Contains(t, config, "host: 127.0.0.1\n")
	return strings.Replace(config, "host: 127.0.0.1\n", fmt.Sprintf("host: %q\n", host), 1)
}

// requireIPv6Loopback skips the test where the machine has no IPv6 loopback.
func requireIPv6Loopback(t *testing.T) {
	t.Helper()
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	require.NoError(t, listener.Close())
}

// The default config listens on the wildcard host 0.0.0.0. An IPv6 host works with and without brackets.
func TestStartCommand_ServesOnEachHostForm(t *testing.T) {
	tests := []struct {
		host, clientHost string
		ipv6             bool
	}{
		{host: "127.0.0.1", clientHost: "127.0.0.1"},
		{host: "0.0.0.0", clientHost: "127.0.0.1"},
		{host: "", clientHost: "127.0.0.1"},
		{host: "::", clientHost: "::1", ipv6: true},
		{host: "::1", clientHost: "::1", ipv6: true},
		{host: "[::]", clientHost: "::1", ipv6: true},
		{host: "[::1]", clientHost: "::1", ipv6: true},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("host %q", tt.host), func(t *testing.T) {
			if tt.ipv6 {
				requireIPv6Loopback(t)
			}
			dir := t.TempDir()
			port := reservePort(t)
			writeConfig(t, dir, withHost(t, newStartConfig(port, startTestToken, filepath.Join(dir, "seasonpackarr.log"), "  {}\n"), tt.host))

			run := launchStart(t, dir, port, nil)
			run.clientHost = tt.clientHost
			run.requireServes(t)

			assert.Equal(t, http.StatusUnauthorized, run.post(t, ""))
		})
	}
}

// A program that holds only the IPv6 port leaves IPv4 free, so a wildcard host must still serve with tcp4.
func TestStartCommand_ServesOnIPv4WhenOnlyTheIPv6PortIsInUse(t *testing.T) {
	held, err := new(net.ListenConfig).Listen(t.Context(), "tcp6", "[::]:0")
	if err != nil {
		t.Skipf("no IPv6 listener: %v", err)
	}
	t.Cleanup(func() { _ = held.Close() })
	port := held.Addr().(*net.TCPAddr).Port
	dir := t.TempDir()
	writeConfig(t, dir, withHost(t, newStartConfig(port, startTestToken, filepath.Join(dir, "seasonpackarr.log"), "  {}\n"), "0.0.0.0"))

	run := runStart(t, dir, port)

	assert.Equal(t, http.StatusUnauthorized, run.post(t, ""))
}

// A second instance, or another program, on the port must stop start with one error that names the address, the
// cause, and the fix. Start must not retry the listen, so the log has no listen failure of its own.
func TestStartCommand_NamesPortInUseAndTheFix(t *testing.T) {
	tests := []struct {
		host, held, wantAddress string
		ipv6                    bool
	}{
		{host: "127.0.0.1", held: "127.0.0.1:0", wantAddress: "127.0.0.1:%d"},
		{host: "::1", held: "[::1]:0", wantAddress: "[::1]:%d", ipv6: true},
	}
	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			if tt.ipv6 {
				requireIPv6Loopback(t)
			}
			held, err := new(net.ListenConfig).Listen(t.Context(), "tcp", tt.held)
			require.NoError(t, err)
			t.Cleanup(func() { _ = held.Close() })
			port := held.Addr().(*net.TCPAddr).Port
			dir := t.TempDir()
			logPath := filepath.Join(dir, "seasonpackarr.log")
			writeConfig(t, dir, withHost(t, newStartConfig(port, startTestToken, logPath, "  {}\n"), tt.host))

			// The OS writes the cause, and Windows can write it in another language, so a second listen gives the text.
			_, cause := new(net.ListenConfig).Listen(t.Context(), "tcp", held.Addr().String())
			require.Error(t, cause)

			run := launchStart(t, dir, port, nil)

			require.Equal(t, 1, run.wait(t), run.stderr)
			// The cause names the address of the test listen, so this checks the address of start.
			assert.Contains(t, run.stderr, "listen tcp "+fmt.Sprintf(tt.wantAddress, port)+": ")
			assert.Equal(t, "Error: "+cause.Error()+
				"; stop the other program on this port, or set port (SEASONPACKARR__PORT) to a free port\n",
				run.stderr)
			assert.False(t, hasLogEvent(t, logPath, func(event logEvent) bool {
				return event.Level == "error" || event.Level == "warn"
			}), "start logged the listen failure in addition to its error")
		})
	}
}

// TestStartCommand_KeepsDatabaseInDataDirectoryOfItsEnvironment: without a config file and a config directory, the
// database goes below the XDG_DATA_HOME that start received, not below the one of the test process.
func TestStartCommand_KeepsDatabaseInDataDirectoryOfItsEnvironment(t *testing.T) {
	dataHome := t.TempDir()
	port := reservePort(t)

	run := launchStart(t, "", port, []string{
		"SEASONPACKARR__DISABLE_CONFIG_FILE=true",
		"SEASONPACKARR__HOST=127.0.0.1",
		fmt.Sprintf("SEASONPACKARR__PORT=%d", port),
		"SEASONPACKARR__API_TOKEN=" + startTestToken,
		"SEASONPACKARR__LOG_PATH=" + filepath.Join(t.TempDir(), "seasonpackarr.log"),
		"XDG_DATA_HOME=" + dataHome,
	})
	run.requireServes(t)

	assert.FileExists(t, filepath.Join(dataHome, "seasonpackarr", "seasonpackarr.db"))
}

// TestStartCommand_ServesWithAPITokenFromFile proves start reads a secret from a *_FILE variable and serves it.
func TestStartCommand_ServesWithAPITokenFromFile(t *testing.T) {
	dir := t.TempDir()
	port := reservePort(t)
	tokenFile := filepath.Join(dir, "api_token")
	require.NoError(t, os.WriteFile(tokenFile, []byte(startTestToken+"\n"), 0o600))

	run := launchStart(t, "", port, []string{
		"SEASONPACKARR__DISABLE_CONFIG_FILE=true",
		"SEASONPACKARR__HOST=127.0.0.1",
		fmt.Sprintf("SEASONPACKARR__PORT=%d", port),
		"SEASONPACKARR__API_TOKEN_FILE=" + tokenFile,
		"SEASONPACKARR__LOG_PATH=" + filepath.Join(dir, "seasonpackarr.log"),
		"XDG_DATA_HOME=" + dir,
	})
	run.requireServes(t)
}

// TestStartCommand_AppliesReloadedConfig fails when start does not watch the config file, or when the reload does
// not reach the inventory that the server uses.
func TestStartCommand_AppliesReloadedConfig(t *testing.T) {
	dir := t.TempDir()
	port := reservePort(t)
	logPath := filepath.Join(dir, "seasonpackarr.log")
	writeConfig(t, dir, newStartConfig(port, startTestToken, logPath, newQbitClientConfig(t)))
	run := runStart(t, dir, port)
	// The startup read stores the connection of the client, and the reload must drop it.
	require.True(t, waitFor(conditionWait, func() bool {
		return hasLogEvent(t, logPath, func(event logEvent) bool {
			return event.Message == "client inventory ready" && event.ClientName == "default"
		})
	}), "the startup read did not read the client")

	writeConfig(t, dir, newStartConfig(port, "reloaded-token", logPath, "  {}\n"))

	require.True(t, waitFor(conditionWait, func() bool {
		return run.post(t, "reloaded-token") == domain.StatusDecodingError.Code()
	}), "start did not accept the reloaded apiToken")
	assert.Equal(t, http.StatusUnauthorized, run.post(t, startTestToken))
	assert.True(t, waitFor(conditionWait, func() bool {
		return hasLogEvent(t, logPath, func(event logEvent) bool {
			return event.Message == "dropped caches of removed or changed clients" && slices.Equal(event.Clients, []string{"default"})
		})
	}), "the reload did not drop the connection of the removed client")
}

// TestStartCommand_ScansSourceFoldersAtStartupAndAfterAReload fails when the server does not run the startup read of
// the inventory that has the source folders of the config, or when the scan schedule does not get the reload.
func TestStartCommand_ScansSourceFoldersAtStartupAndAfterAReload(t *testing.T) {
	dir := t.TempDir()
	port := reservePort(t)
	logPath := filepath.Join(dir, "seasonpackarr.log")
	folder, added := t.TempDir(), t.TempDir()
	for _, path := range []string{
		filepath.Join(folder, "Series.S01E01.1080p.WEB-DL-GRP.mkv"),
		filepath.Join(folder, "Season 01", "Series.S01E02.1080p.WEB-DL-GRP.mkv"),
		filepath.Join(added, "Series.S01E03.1080p.WEB-DL-GRP.mkv"),
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, nil, 0o600))
	}
	qbit := newQbitClientConfig(t)
	writeConfig(t, dir, newStartConfig(port, startTestToken, logPath, qbit+fmt.Sprintf("    sourceFolders: [%q]\n", folder)))

	runStart(t, dir, port)

	assert.True(t, waitFor(conditionWait, func() bool {
		return hasLogEvent(t, logPath, func(event logEvent) bool {
			return event.Message == "source folder scanned" && event.Folder == folder && event.EpisodeFiles == 2
		})
	}), "start did not scan the source folder")
	assert.True(t, waitFor(conditionWait, func() bool {
		return hasLogEvent(t, logPath, func(event logEvent) bool {
			return event.Message == "client inventory ready" && event.ClientName == "default" && event.SourceFolderFiles == 2
		})
	}), "the startup read did not count the source folder files of the client")

	writeConfig(t, dir, newStartConfig(port, startTestToken, logPath, qbit+fmt.Sprintf("    sourceFolders: [%q, %q]\n", folder, added)))

	assert.True(t, waitFor(conditionWait, func() bool {
		return hasLogEvent(t, logPath, func(event logEvent) bool {
			return event.Message == "source folder scanned" && event.Folder == added && event.EpisodeFiles == 1
		})
	}), "the reload did not start a scan of the new folder")
}

func TestStartCommand_ShutsDownWhenContextEnds(t *testing.T) {
	dir := t.TempDir()
	port := reservePort(t)
	logPath := filepath.Join(dir, "seasonpackarr.log")
	writeConfig(t, dir, newStartConfig(port, startTestToken, logPath, "  {}\n"))
	run := runStart(t, dir, port)

	run.cancel()

	assert.Equal(t, 0, run.wait(t), run.stderr)
	assert.Empty(t, run.stdout+run.stderr)
	assert.False(t, run.live(t), "start serves after it returned")
	assert.True(t, hasLogEvent(t, logPath, func(event logEvent) bool {
		return event.Message == "Shutting down the server gracefully..."
	}))
}

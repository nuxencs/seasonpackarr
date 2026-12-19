// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nuxencs/seasonpackarr/internal/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeSecretFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestLoad_ReadsEverySecretFileVariable(t *testing.T) {
	apiTokenFile := writeSecretFile(t, "api_token", "file-api-token\n")
	searchAPIKeyFile := writeSecretFile(t, "prowlarr_key", "file-prowlarr-key\r\n")
	discordFile := writeSecretFile(t, "discord", "https://discord.com/api/webhooks/123/file-token\n")
	shoutrrrFile := writeSecretFile(t, "shoutrrr", "ntfy://ntfy.sh/file-topic-1\ngotify://gotify.example/A12345678901234\r\n")
	clientHostFile := writeSecretFile(t, "client_host", "http://qui:7476/proxy/file-proxy-key\n")
	clientPasswordFile := writeSecretFile(t, "client_password", "file-client-password\n")
	clientAPIKeyFile := writeSecretFile(t, "client_apikey", "file-client-apikey\n")

	contents := `apiToken: yaml-token
search:
  prowlarrURL: http://prowlarr:9696
  apiKey: yaml-prowlarr-key
notifications:
  discord: https://discord.com/api/webhooks/123/yaml-token
  shoutrrr: ["ntfy://ntfy.sh/yaml-topic"]
clients:
  Qbit:
    type: qbittorrent
    host: http://yaml-host:8080
    password: yaml-password
    apiKey: yaml-apikey
    import:
      category: tv-hd
`

	cfg, err := loadWithFile(t, contents,
		"SEASONPACKARR__API_TOKEN_FILE="+apiTokenFile,
		"SEASONPACKARR__SEARCH_API_KEY_FILE="+searchAPIKeyFile,
		"SEASONPACKARR__NOTIFICATIONS_DISCORD_FILE="+discordFile,
		"SEASONPACKARR__NOTIFICATIONS_SHOUTRRR_FILE="+shoutrrrFile,
		"SEASONPACKARR__CLIENTS_QBIT_HOST_FILE="+clientHostFile,
		"SEASONPACKARR__CLIENTS_QBIT_PASSWORD_FILE="+clientPasswordFile,
		"SEASONPACKARR__CLIENTS_QBIT_APIKEY_FILE="+clientAPIKeyFile,
	)

	require.NoError(t, err)
	assert.Equal(t, "file-api-token", cfg.APIToken)
	assert.Equal(t, "file-prowlarr-key", cfg.Search.APIKey)
	assert.Equal(t, "https://discord.com/api/webhooks/123/file-token", cfg.Notifications.Discord)
	assert.Equal(t, []string{"ntfy://ntfy.sh/file-topic-1", "gotify://gotify.example/A12345678901234"}, cfg.Notifications.Shoutrrr)
	require.Contains(t, cfg.Clients, "Qbit")
	assert.Equal(t, "http://qui:7476/proxy/file-proxy-key", cfg.Clients["Qbit"].Host)
	assert.Equal(t, "file-client-password", cfg.Clients["Qbit"].Password)
	assert.Equal(t, "file-client-apikey", cfg.Clients["Qbit"].APIKey)
}

func TestLoad_SecretFileTrimsTrailingLineBreaksOnly(t *testing.T) {
	t.Run("preserves leading and trailing spaces", func(t *testing.T) {
		path := writeSecretFile(t, "password", "  padded secret  \r\n\n")
		cfg, err := loadWithFile(t, qbitClientConfig, "SEASONPACKARR__CLIENTS_DEFAULT_PASSWORD_FILE="+path)
		require.NoError(t, err)
		assert.Equal(t, "  padded secret  ", cfg.Clients["default"].Password)
	})

	t.Run("rejects embedded line break without leaking contents", func(t *testing.T) {
		path := writeSecretFile(t, "token", "sentinel-line-1\nsentinel-line-2\n")
		_, err := loadWithFile(t, qbitClientConfig, "SEASONPACKARR__API_TOKEN_FILE="+path)
		require.ErrorContains(t, err, "environment variable SEASONPACKARR__API_TOKEN_FILE contains a control character")
		assert.NotContains(t, err.Error(), "sentinel")
	})

	t.Run("rejects control character in Shoutrrr file without leaking contents", func(t *testing.T) {
		path := writeSecretFile(t, "shoutrrr", "ntfy://ntfy.sh/sentinel\x01topic\n")
		_, err := loadWithFile(t, qbitClientConfig, "SEASONPACKARR__NOTIFICATIONS_SHOUTRRR_FILE="+path)
		require.ErrorContains(t, err, "environment variable SEASONPACKARR__NOTIFICATIONS_SHOUTRRR_FILE contains a control character")
		assert.NotContains(t, err.Error(), "sentinel")
	})

	t.Run("rejects whitespace-only Shoutrrr file", func(t *testing.T) {
		path := writeSecretFile(t, "shoutrrr", "   \t  \n")
		_, err := loadWithFile(t, qbitClientConfig, "SEASONPACKARR__NOTIFICATIONS_SHOUTRRR_FILE="+path)
		require.ErrorContains(t, err, "environment variable SEASONPACKARR__NOTIFICATIONS_SHOUTRRR_FILE has no entries")
	})
}

func TestLoad_SecretFileFollowsSymlink(t *testing.T) {
	dir := t.TempDir()
	// Mimic Kubernetes Secret volume mounts: secret -> ..data/secret -> ..2026/secret.
	versionDir := filepath.Join(dir, "..2026")
	require.NoError(t, os.MkdirAll(versionDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(versionDir, "api_token"), []byte("symlink-token\n"), 0o600))
	require.NoError(t, os.Symlink(versionDir, filepath.Join(dir, "..data")))
	secretLink := filepath.Join(dir, "api_token")
	require.NoError(t, os.Symlink(filepath.Join("..data", "api_token"), secretLink))

	cfg, err := loadWithFile(t, qbitClientConfig, "SEASONPACKARR__API_TOKEN_FILE="+secretLink)

	require.NoError(t, err)
	assert.Equal(t, "symlink-token", cfg.APIToken)
}

func TestLoad_RejectsConflictingDirectAndFileVariables(t *testing.T) {
	tokenFile := writeSecretFile(t, "api_token", "sentinel-file-token\n")
	passFile := writeSecretFile(t, "password", "sentinel-file-password\n")

	tests := map[string]struct {
		environ []string
		want    string
	}{
		"direct then file": {
			environ: []string{
				"SEASONPACKARR__API_TOKEN=sentinel-direct-token",
				"SEASONPACKARR__API_TOKEN_FILE=" + tokenFile,
			},
			want: "environment variables SEASONPACKARR__API_TOKEN and SEASONPACKARR__API_TOKEN_FILE cannot both be set",
		},
		"file then direct": {
			environ: []string{
				"SEASONPACKARR__API_TOKEN_FILE=" + tokenFile,
				"SEASONPACKARR__API_TOKEN=sentinel-direct-token",
			},
			want: "environment variables SEASONPACKARR__API_TOKEN and SEASONPACKARR__API_TOKEN_FILE cannot both be set",
		},
		"client password conflict": {
			environ: []string{
				"SEASONPACKARR__CLIENTS_DEFAULT_PASSWORD=sentinel-direct-password",
				"SEASONPACKARR__CLIENTS_DEFAULT_PASSWORD_FILE=" + passFile,
			},
			want: "environment variables SEASONPACKARR__CLIENTS_DEFAULT_PASSWORD and SEASONPACKARR__CLIENTS_DEFAULT_PASSWORD_FILE cannot both be set",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := loadWithFile(t, qbitClientConfig, tt.environ...)
			require.ErrorContains(t, err, tt.want)
			assert.NotContains(t, err.Error(), "sentinel")
		})
	}
}

func TestLoad_IgnoresEmptyCounterpartOfSecretFile(t *testing.T) {
	tokenFile := writeSecretFile(t, "api_token", "file-token\n")

	cfg, err := loadWithFile(t, qbitClientConfig,
		"SEASONPACKARR__API_TOKEN=",
		"SEASONPACKARR__API_TOKEN_FILE="+tokenFile,
	)
	require.NoError(t, err)
	assert.Equal(t, "file-token", cfg.APIToken)

	cfg, err = loadWithFile(t, qbitClientConfig,
		"SEASONPACKARR__API_TOKEN=direct-token",
		"SEASONPACKARR__API_TOKEN_FILE=",
	)
	require.NoError(t, err)
	assert.Equal(t, "direct-token", cfg.APIToken)
}

func TestLoad_RejectsClientSecretFileVariableThatMatchesTwoClients(t *testing.T) {
	client := "    host: 127.0.0.1\n    import:\n      category: tv\n"
	contents := "clients:\n  Qbit:\n" + client + "  qbit:\n" + client
	passFile := writeSecretFile(t, "sentinel-pass", "sentinel-secret\n")

	_, err := loadWithFile(t, contents, "SEASONPACKARR__CLIENTS_QBIT_PASSWORD_FILE="+passFile)

	require.ErrorContains(t, err, `environment variable SEASONPACKARR__CLIENTS_QBIT_PASSWORD_FILE matches the clients "Qbit" and "qbit"; give the clients names that differ in more than letter case`)
	assert.NotContains(t, err.Error(), "sentinel")
}

func TestLoad_RejectsUnreadableOrInvalidSecretFile(t *testing.T) {
	emptyFile := writeSecretFile(t, "empty", "")
	newlineOnlyFile := writeSecretFile(t, "newlines", "\r\n\n")
	oversizedFile := writeSecretFile(t, "oversized", strings.Repeat("a", maxSecretFileSize+1))
	dirPath := t.TempDir()

	tests := map[string]struct {
		path string
		want string
	}{
		"missing file does not echo mistaken secret path": {
			path: filepath.Join(dirPath, "sentinel-mistaken-token"),
			want: "environment variable SEASONPACKARR__API_TOKEN_FILE could not be read:",
		},
		"directory path": {
			path: dirPath,
			want: "environment variable SEASONPACKARR__API_TOKEN_FILE points to a directory, not a file",
		},
		"empty file": {
			path: emptyFile,
			want: "environment variable SEASONPACKARR__API_TOKEN_FILE points to an empty file",
		},
		"newline only file": {
			path: newlineOnlyFile,
			want: "environment variable SEASONPACKARR__API_TOKEN_FILE points to an empty file",
		},
		"blank path": {
			path: "   ",
			want: "environment variable SEASONPACKARR__API_TOKEN_FILE has no file path",
		},
		"path with control character": {
			path: "/run/secrets/sentinel-token\n",
			want: "environment variable SEASONPACKARR__API_TOKEN_FILE contains a control character",
		},
		"oversized file": {
			path: oversizedFile,
			want: "environment variable SEASONPACKARR__API_TOKEN_FILE exceeds the maximum secret file size",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := loadWithFile(t, qbitClientConfig, "SEASONPACKARR__API_TOKEN_FILE="+tt.path)

			require.ErrorContains(t, err, tt.want)
			assert.NotContains(t, err.Error(), "sentinel")
		})
	}
}

func TestApplyEnvironment_SecretFileMatchesWindowsCase(t *testing.T) {
	tokenFile := writeSecretFile(t, "api_token", "win-token\n")
	passFile := writeSecretFile(t, "password", "win-pass\n")
	env := windowsEnvironment(
		"Seasonpackarr__Api_Token_File="+tokenFile,
		"Seasonpackarr__Clients_Mixed_Password_File="+passFile,
	)

	cfg := domain.Config{Clients: map[string]*domain.Client{}}
	require.NoError(t, applyEnvironment(&cfg, env))

	assert.Equal(t, "win-token", cfg.APIToken)
	require.Contains(t, cfg.Clients, "mixed")
	assert.Equal(t, "win-pass", cfg.Clients["mixed"].Password)

	conflict := windowsEnvironment(
		"Seasonpackarr__Api_Token=direct",
		"Seasonpackarr__Api_Token_File="+tokenFile,
	)
	err := applyEnvironment(&domain.Config{Clients: map[string]*domain.Client{}}, conflict)
	require.ErrorContains(t, err, "environment variables Seasonpackarr__Api_Token and Seasonpackarr__Api_Token_File cannot both be set")
}

func TestReload_RereadsSecretFileAndKeepsLastSnapshotOnFailure(t *testing.T) {
	tokenFile := writeSecretFile(t, "api_token", "initial-token\n")
	cfg, configFile := newTestAppConfig(t, qbitClientConfig, "SEASONPACKARR__API_TOKEN_FILE="+tokenFile)
	require.Equal(t, "initial-token", cfg.Snapshot().APIToken)

	require.NoError(t, os.WriteFile(tokenFile, []byte("rotated-token\n"), 0o600))
	require.Empty(t, reloadWithFile(t, cfg, configFile, qbitClientConfig+"logLevel: INFO\n"))
	assert.Equal(t, "rotated-token", cfg.Snapshot().APIToken)
	assert.Equal(t, "INFO", cfg.Snapshot().LogLevel)

	before := cfg.Snapshot()
	require.NoError(t, os.Remove(tokenFile))
	rejection := reloadWithFile(t, cfg, configFile, qbitClientConfig+"logLevel: WARN\n")
	assert.Contains(t, rejection, "SEASONPACKARR__API_TOKEN_FILE")
	assert.Equal(t, before, cfg.Snapshot())
}

func TestLookupSecret(t *testing.T) {
	keyFile := writeSecretFile(t, "autobrr_key", "file-autobrr-key\r\n")

	t.Run("direct value", func(t *testing.T) {
		got, err := LookupSecret([]string{"SEASONPACKARR__AUTOBRR_API_KEY=direct-key"}, "SEASONPACKARR__AUTOBRR_API_KEY")
		require.NoError(t, err)
		assert.Equal(t, "direct-key", got)
	})

	t.Run("file value", func(t *testing.T) {
		got, err := LookupSecret([]string{"SEASONPACKARR__AUTOBRR_API_KEY_FILE=" + keyFile}, "SEASONPACKARR__AUTOBRR_API_KEY")
		require.NoError(t, err)
		assert.Equal(t, "file-autobrr-key", got)
	})

	t.Run("empty counterpart ignored", func(t *testing.T) {
		got, err := LookupSecret([]string{
			"SEASONPACKARR__AUTOBRR_API_KEY=",
			"SEASONPACKARR__AUTOBRR_API_KEY_FILE=" + keyFile,
		}, "SEASONPACKARR__AUTOBRR_API_KEY")
		require.NoError(t, err)
		assert.Equal(t, "file-autobrr-key", got)
	})

	t.Run("unset returns empty", func(t *testing.T) {
		got, err := LookupSecret(nil, "SEASONPACKARR__AUTOBRR_API_KEY")
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("conflict fails without leaking secrets", func(t *testing.T) {
		_, err := LookupSecret([]string{
			"SEASONPACKARR__AUTOBRR_API_KEY=sentinel-direct",
			"SEASONPACKARR__AUTOBRR_API_KEY_FILE=" + keyFile,
		}, "SEASONPACKARR__AUTOBRR_API_KEY")
		require.ErrorContains(t, err, "environment variables SEASONPACKARR__AUTOBRR_API_KEY and SEASONPACKARR__AUTOBRR_API_KEY_FILE cannot both be set")
		assert.NotContains(t, err.Error(), "sentinel")
	})

	t.Run("invalid file fails without leaking value", func(t *testing.T) {
		_, err := LookupSecret([]string{
			"SEASONPACKARR__AUTOBRR_API_KEY_FILE=" + filepath.Join(t.TempDir(), "sentinel-key"),
		}, "SEASONPACKARR__AUTOBRR_API_KEY")
		require.ErrorContains(t, err, "environment variable SEASONPACKARR__AUTOBRR_API_KEY_FILE could not be read:")
		assert.NotContains(t, err.Error(), "sentinel")
	})

	t.Run("windows case insensitivity", func(t *testing.T) {
		env := windowsEnvironment("Seasonpackarr__Autobrr_Api_Key_File=" + keyFile)
		got, err := env.lookupSecret("SEASONPACKARR__AUTOBRR_API_KEY")
		require.NoError(t, err)
		assert.Equal(t, "file-autobrr-key", got)
	})
}

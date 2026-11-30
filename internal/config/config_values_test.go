// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package config

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const qbitClientConfig = `clients:
  default:
    type: qbittorrent
    host: localhost
    import:
      category: tv-hd
`

func TestLoad_RejectsEnvironmentValueThatDoesNotParse(t *testing.T) {
	tests := map[string]struct{ variable, value string }{
		"string":     {"SEASONPACKARR__API_TOKEN", "sentinel-string-value\n"},
		"boolean":    {"SEASONPACKARR__SMART_MODE", "sentinel-bool-value"},
		"integer":    {"SEASONPACKARR__LOG_MAX_SIZE", "sentinel-int-value"},
		"float":      {"SEASONPACKARR__SMART_MODE_THRESHOLD", "sentinel-float-value"},
		"list":       {"SEASONPACKARR__CLIENTS_DEFAULT_IMPORT_TAGS", "tv,sentinel-list\x01value"},
		"int list":   {"SEASONPACKARR__SEARCH_INDEXER_IDS", "1, sentinel-int-list-value"},
		"client int": {"SEASONPACKARR__CLIENTS_DEFAULT_PORT", "sentinel-client-port-value"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := loadWithFile(t, qbitClientConfig, tt.variable+"="+tt.value)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.variable)
			assert.NotContains(t, err.Error(), "sentinel")
		})
	}
}

func TestLoad_ParsesEnvironmentValueOfEachKind(t *testing.T) {
	cfg, err := loadWithFile(t, qbitClientConfig,
		"SEASONPACKARR__API_TOKEN=token",
		"SEASONPACKARR__SMART_MODE=true",
		"SEASONPACKARR__LOG_MAX_SIZE=7",
		"SEASONPACKARR__SMART_MODE_THRESHOLD=0.5",
		"SEASONPACKARR__CLIENTS_DEFAULT_IMPORT_TAGS= a , ,b ",
		"SEASONPACKARR__SEARCH_INDEXER_IDS=3, 4",
		"SEASONPACKARR__CLIENTS_DEFAULT_PORT=8080",
	)

	require.NoError(t, err)
	assert.Equal(t, "token", cfg.APIToken)
	assert.True(t, cfg.SmartMode)
	assert.Equal(t, 7, cfg.LogMaxSize)
	assert.Equal(t, float32(0.5), cfg.SmartModeThreshold)
	assert.Equal(t, []string{"a", "b"}, cfg.Clients["default"].Import.Tags)
	assert.Equal(t, []int{3, 4}, cfg.Search.IndexerIDs)
	assert.Equal(t, 8080, cfg.Clients["default"].Port)
}

func TestLoad_RejectsListEnvironmentWithoutEntries(t *testing.T) {
	tests := map[string][]string{
		"SEASONPACKARR__NOTIFICATIONS_NOTIFICATION_LEVEL": {" ", ",", " , "},
		// Whitespace separates the Shoutrrr URLs, so a comma is an entry there.
		"SEASONPACKARR__NOTIFICATIONS_SHOUTRRR": {" ", "\t \n"},
	}
	for variable, values := range tests {
		for _, value := range values {
			t.Run(fmt.Sprintf("%s=%q", variable, value), func(t *testing.T) {
				_, err := loadWithFile(t, "notifications:\n  notificationLevel: [MATCH]\n  shoutrrr: [\"ntfy://ntfy.sh/topic\"]\n", variable+"="+value)

				require.Error(t, err)
				assert.Contains(t, err.Error(), variable)
			})
		}
	}
}

func TestLoad_IgnoresEmptyEnvironmentValue(t *testing.T) {
	cfg, err := loadWithFile(t, "port: 4242\nnotifications:\n  notificationLevel: [MATCH]\n  shoutrrr: [\"ntfy://ntfy.sh/topic\"]\n",
		"SEASONPACKARR__PORT=", "SEASONPACKARR__SMART_MODE=", "SEASONPACKARR__NOTIFICATIONS_NOTIFICATION_LEVEL=", "SEASONPACKARR__NOTIFICATIONS_SHOUTRRR=")

	require.NoError(t, err)
	assert.Equal(t, 4242, cfg.Port)
	assert.Equal(t, []string{"MATCH"}, cfg.Notifications.NotificationLevel)
	assert.Equal(t, []string{"ntfy://ntfy.sh/topic"}, cfg.Notifications.Shoutrrr)
}

func TestLoad_RangeRules(t *testing.T) {
	tests := []struct {
		key, variable, value, wantErr string
	}{
		{"port", "SEASONPACKARR__PORT", "0", "port (SEASONPACKARR__PORT) must be from 1 to 65535"},
		{"port", "SEASONPACKARR__PORT", "65536", "port (SEASONPACKARR__PORT) must be from 1 to 65535"},
		{"port", "SEASONPACKARR__PORT", "1", ""},
		{"port", "SEASONPACKARR__PORT", "65535", ""},
		{"logMaxSize", "SEASONPACKARR__LOG_MAX_SIZE", "0", "logMaxSize (SEASONPACKARR__LOG_MAX_SIZE) must be at least 1"},
		{"logMaxSize", "SEASONPACKARR__LOG_MAX_SIZE", "1", ""},
		{"logMaxBackups", "SEASONPACKARR__LOG_MAX_BACKUPS", "-1", "logMaxBackups (SEASONPACKARR__LOG_MAX_BACKUPS) must be at least 0"},
		{"logMaxBackups", "SEASONPACKARR__LOG_MAX_BACKUPS", "0", ""},
		{"smartModeThreshold", "SEASONPACKARR__SMART_MODE_THRESHOLD", "0", "smartModeThreshold (SEASONPACKARR__SMART_MODE_THRESHOLD) must be greater than 0 and at most 1"},
		{"smartModeThreshold", "SEASONPACKARR__SMART_MODE_THRESHOLD", "7", "smartModeThreshold (SEASONPACKARR__SMART_MODE_THRESHOLD) must be greater than 0 and at most 1"},
		{"smartModeThreshold", "SEASONPACKARR__SMART_MODE_THRESHOLD", "NaN", "smartModeThreshold (SEASONPACKARR__SMART_MODE_THRESHOLD) must be greater than 0 and at most 1"},
		{"smartModeThreshold", "SEASONPACKARR__SMART_MODE_THRESHOLD", "1", ""},
	}
	for _, tt := range tests {
		for _, source := range []string{"file", "environment"} {
			t.Run(fmt.Sprintf("%s=%s from the %s", tt.key, tt.value, source), func(t *testing.T) {
				contents := "clients: {}\n"
				var environ []string
				if source == "file" {
					contents += fmt.Sprintf("%s: %s\n", tt.key, tt.value)
				} else {
					environ = append(environ, tt.variable+"="+tt.value)
				}

				_, err := loadWithFile(t, contents, environ...)

				if tt.wantErr == "" {
					assert.NoError(t, err)
				} else {
					assert.ErrorContains(t, err, tt.wantErr)
				}
			})
		}
	}
}

// TestLoad_ClientPortRange shows that a client port with no valid meaning stops the load. 0 stays allowed, because an
// unset port means a type-specific fallback.
func TestLoad_ClientPortRange(t *testing.T) {
	const wantErr = `port for client "default" (SEASONPACKARR__CLIENTS_DEFAULT_PORT) must be from 0 to 65535`
	for _, tt := range []struct{ value, wantErr string }{
		{"-1", wantErr},
		{"65536", wantErr},
		{"0", ""},
		{"65535", ""},
	} {
		for _, source := range []string{"file", "environment"} {
			t.Run(fmt.Sprintf("port=%s from the %s", tt.value, source), func(t *testing.T) {
				contents := qbitClientConfig + "    port: 8080\n"
				var environ []string
				if source == "file" {
					contents = qbitClientConfig + "    port: " + tt.value + "\n"
				} else {
					environ = append(environ, "SEASONPACKARR__CLIENTS_DEFAULT_PORT="+tt.value)
				}

				_, err := loadWithFile(t, contents, environ...)

				if tt.wantErr == "" {
					assert.NoError(t, err)
				} else {
					assert.ErrorContains(t, err, tt.wantErr)
				}
			})
		}
	}
}

func TestLoad_LowercasesContentLayoutFromEachSource(t *testing.T) {
	for _, source := range []string{"file", "environment"} {
		t.Run(source, func(t *testing.T) {
			contents := qbitClientConfig
			var environ []string
			if source == "file" {
				contents += "      contentLayout: NoSubfolder\n"
			} else {
				environ = append(environ, "SEASONPACKARR__CLIENTS_DEFAULT_IMPORT_CONTENT_LAYOUT=NoSubfolder")
			}

			cfg, err := loadWithFile(t, contents, environ...)

			require.NoError(t, err)
			assert.Equal(t, "nosubfolder", cfg.Clients["default"].Import.ContentLayout)
		})
	}
}

func TestLoad_ReadsLogLevelInEachCase(t *testing.T) {
	for name, tt := range map[string]struct {
		contents string
		environ  []string
	}{
		"file":        {contents: "logLevel: warn\n"},
		"environment": {environ: []string{"SEASONPACKARR__LOG_LEVEL=Warn"}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := loadWithFile(t, "clients: {}\n"+tt.contents, tt.environ...)

			require.NoError(t, err)
			assert.Equal(t, "WARN", cfg.LogLevel)
		})
	}
}

// zerolog gives DEBUG for a level that it does not know, and the start line shows the unknown level.
func TestLoad_RejectsUnknownLogLevel(t *testing.T) {
	const wantErr = "logLevel (SEASONPACKARR__LOG_LEVEL) must be ERROR, WARN, INFO, DEBUG, or TRACE"
	for _, level := range []string{"WARNING", "ERR", "INF0", "disabled"} {
		for _, source := range []string{"file", "environment"} {
			t.Run(level+" from the "+source, func(t *testing.T) {
				contents := "clients: {}\n"
				var environ []string
				if source == "file" {
					contents += "logLevel: " + level + "\n"
				} else {
					environ = append(environ, "SEASONPACKARR__LOG_LEVEL="+level)
				}

				_, err := loadWithFile(t, contents, environ...)

				assert.ErrorContains(t, err, wantErr)
			})
		}
	}
}

// zerolog parses "" as a level above PANIC, so an empty logLevel that reached the logger would hide every event.
func TestLoad_EmptyLogLevelUsesTheDefault(t *testing.T) {
	cfg, err := loadWithFile(t, "clients: {}\nlogLevel: \"\"\n")
	require.NoError(t, err)
	assert.Equal(t, "DEBUG", cfg.LogLevel)

	holder, configFile := newTestAppConfig(t, "clients: {}\nlogLevel: INFO\n")
	require.Empty(t, reloadWithFile(t, holder, configFile, "clients: {}\nlogLevel: \"\"\n"))
	assert.Equal(t, "DEBUG", holder.Snapshot().LogLevel)
}

// The sender compares the levels in upper case, so a level in another case must reach it in upper case.
func TestLoad_ReadsNotificationLevelInEachCase(t *testing.T) {
	for name, tt := range map[string]struct {
		contents string
		environ  []string
	}{
		"file":        {contents: "notifications:\n  notificationLevel: [match, Error]\n"},
		"environment": {environ: []string{"SEASONPACKARR__NOTIFICATIONS_NOTIFICATION_LEVEL=match,Error"}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := loadWithFile(t, "clients: {}\n"+tt.contents, tt.environ...)

			require.NoError(t, err)
			assert.Equal(t, []string{"MATCH", "ERROR"}, cfg.Notifications.NotificationLevel)
		})
	}
}

// An unknown level matches no event, so the load would pass and no notification would arrive.
func TestLoad_RejectsUnknownNotificationLevel(t *testing.T) {
	const wantErr = "notifications.notificationLevel (SEASONPACKARR__NOTIFICATIONS_NOTIFICATION_LEVEL) has an unknown level; use a list of MATCH, INFO, and ERROR"
	for name, tt := range map[string]struct {
		contents string
		environ  []string
	}{
		"typo":                  {contents: "notifications:\n  notificationLevel: [MATCHES, ERRORS]\n"},
		"one text with a comma": {contents: "notifications:\n  notificationLevel: \"MATCH,ERROR\"\n"},
		"variable with a typo":  {environ: []string{"SEASONPACKARR__NOTIFICATIONS_NOTIFICATION_LEVEL=MATCH,EROR"}},
		"variable with a space": {environ: []string{"SEASONPACKARR__NOTIFICATIONS_NOTIFICATION_LEVEL=MATCH ERROR"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadWithFile(t, "clients: {}\n"+tt.contents, tt.environ...)

			assert.ErrorContains(t, err, wantErr)
		})
	}
}

func TestReload_RejectsBadValueAndKeepsLastSnapshot(t *testing.T) {
	for name, tt := range map[string]struct {
		environ []string
		bad     string
		want    string
	}{
		"file value out of range": {bad: "clients: {}\nport: 0\n", want: "port"},
		// The holder applies its environment again, so a file change can make a valid environment value invalid.
		"environment value invalid with the new file": {
			environ: []string{"SEASONPACKARR__CLIENTS_DEFAULT_IMPORT_CONTENT_LAYOUT=subfolder"},
			bad:     "clients:\n  default:\n    type: transmission\n    host: localhost\nport: 4243\n",
			want:    "import.contentLayout",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, configFile := newTestAppConfig(t, qbitClientConfig+"port: 4242\n", tt.environ...)
			before := cfg.Snapshot()

			rejection := reloadWithFile(t, cfg, configFile, tt.bad)

			assert.Contains(t, rejection, tt.want)
			assert.Equal(t, before, cfg.Snapshot())
		})
	}
}

func TestLoad_ReadsSourceFoldersFromEachSource(t *testing.T) {
	tests := map[string]struct {
		contents string
		environ  []string
		want     map[string][]string
	}{
		"file": {
			contents: qbitClientConfig + "    sourceFolders: [\"/data/tv\", \"/data/anime\"]\n",
			want:     map[string][]string{"default": {"/data/tv", "/data/anime"}},
		},
		"environment": {
			contents: qbitClientConfig,
			environ:  []string{"SEASONPACKARR__CLIENTS_DEFAULT_SOURCE_FOLDERS=/data/tv, /data/anime"},
			want:     map[string][]string{"default": {"/data/tv", "/data/anime"}},
		},
		"anchor for two clients": {
			contents: `clients:
  hd:
    type: qbittorrent
    host: localhost
    import:
      category: tv-hd
    sourceFolders: &folders ["/data/tv", "/data/anime"]
  uhd:
    type: qbittorrent
    host: localhost
    import:
      category: tv-uhd
    sourceFolders: *folders
`,
			want: map[string][]string{"hd": {"/data/tv", "/data/anime"}, "uhd": {"/data/tv", "/data/anime"}},
		},
		"no setting": {
			contents: qbitClientConfig,
			want:     map[string][]string{"default": nil},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cfg, err := loadWithFile(t, tt.contents, tt.environ...)

			require.NoError(t, err)
			for client, want := range tt.want {
				assert.Equal(t, want, cfg.Clients[client].SourceFolders, client)
			}
		})
	}
}

func TestLoad_CleansSourceFoldersAndRemovesDoublePaths(t *testing.T) {
	cfg, err := loadWithFile(t, qbitClientConfig+"    sourceFolders: [\"/data/tv/\", \"/data//anime\", \"/data/tv\", \"/data/x/../tv\"]\n")

	require.NoError(t, err)
	assert.Equal(t, []string{"/data/tv", "/data/anime"}, cfg.Clients["default"].SourceFolders)
}

func TestLoad_RejectsSourceFolderThatIsNotAnAbsolutePath(t *testing.T) {
	tests := map[string]struct {
		folders string
		want    string
	}{
		"relative path": {folders: `["/data/tv", "data/anime"]`, want: `"data/anime" is not an absolute path`},
		"dot path":      {folders: `["./tv"]`, want: `"./tv" is not an absolute path`},
		"empty entry":   {folders: `["/data/tv", ""]`, want: "has an empty entry"},
		"blank entry":   {folders: `["  "]`, want: "has an empty entry"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := loadWithFile(t, qbitClientConfig+"    sourceFolders: "+tt.folders+"\n")

			require.Error(t, err)
			assert.Contains(t, err.Error(), `sourceFolders for client "default" (SEASONPACKARR__CLIENTS_DEFAULT_SOURCE_FOLDERS)`)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestLoad_AcceptsSourceFolderThatDoesNotExist(t *testing.T) {
	cfg, err := loadWithFile(t, qbitClientConfig+"    sourceFolders: [\"/seasonpackarr-test/missing\"]\n")

	require.NoError(t, err, "a mount can come up after the start")
	assert.Equal(t, []string{"/seasonpackarr-test/missing"}, cfg.Clients["default"].SourceFolders)
}

func TestReload_RejectsRelativeSourceFolder(t *testing.T) {
	cfg, configFile := newTestAppConfig(t, qbitClientConfig+"    sourceFolders: [\"/data/tv\"]\n")
	before := cfg.Snapshot()

	rejection := reloadWithFile(t, cfg, configFile, qbitClientConfig+"    sourceFolders: [\"data/tv\"]\n")

	assert.Contains(t, rejection, `"data/tv" is not an absolute path`)
	assert.Equal(t, before, cfg.Snapshot())
}

func TestLoad_SourceFolderScanIntervalHasADefaultAndAMinimum(t *testing.T) {
	tests := map[string]struct {
		file    string
		environ []string
		want    string
		wantErr bool
	}{
		"default":               {want: "15m"},
		"minimum":               {file: "sourceFolderScanInterval: 1m\n", want: "1m"},
		"longer, from the file": {file: "sourceFolderScanInterval: 6h\n", want: "6h"},
		"from the environment":  {environ: []string{"SEASONPACKARR__SOURCE_FOLDER_SCAN_INTERVAL=2h"}, want: "2h"},
		"below the minimum":     {file: "sourceFolderScanInterval: 59s\n", wantErr: true},
		"zero":                  {environ: []string{"SEASONPACKARR__SOURCE_FOLDER_SCAN_INTERVAL=0s"}, wantErr: true},
		"negative":              {file: "sourceFolderScanInterval: -15m\n", wantErr: true},
		"not a duration":        {file: "sourceFolderScanInterval: often\n", wantErr: true},
		"number without a unit": {file: "sourceFolderScanInterval: 15\n", wantErr: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cfg, err := loadWithFile(t, tt.file+"clients: {}\n", tt.environ...)

			if tt.wantErr {
				require.ErrorContains(t, err, "sourceFolderScanInterval (SEASONPACKARR__SOURCE_FOLDER_SCAN_INTERVAL) must be a duration of at least 1m")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.SourceFolderScanInterval)
		})
	}
}

func TestReload_RejectsSourceFolderScanIntervalBelowTheMinimum(t *testing.T) {
	cfg, configFile := newTestAppConfig(t, "sourceFolderScanInterval: 30m\nclients: {}\n")
	before := cfg.Snapshot()

	rejection := reloadWithFile(t, cfg, configFile, "sourceFolderScanInterval: 30s\nclients: {}\n")

	assert.Contains(t, rejection, "sourceFolderScanInterval (SEASONPACKARR__SOURCE_FOLDER_SCAN_INTERVAL) must be a duration of at least 1m")
	assert.Equal(t, before, cfg.Snapshot())
}

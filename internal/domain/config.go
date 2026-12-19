// Copyright (c) 2021 - 2026, Ludvig Lundgren and the autobrr contributors.
// Code is modified for use with seasonpackarr
// SPDX-License-Identifier: GPL-2.0-or-later

package domain

import (
	"slices"
	"strings"
	"time"
)

// MinSourceFolderScanInterval is the shortest Config.SourceFolderScanInterval that the config load accepts.
const MinSourceFolderScanInterval = time.Minute

type Client struct {
	Type     string       `yaml:"type" env:"TYPE"`
	Host     string       `yaml:"host" env:"HOST" secret:"true"`
	Port     int          `yaml:"port" env:"PORT"`
	Username string       `yaml:"username" env:"USERNAME"`
	Password string       `yaml:"password" env:"PASSWORD" secret:"true"`
	APIKey   string       `yaml:"apiKey" env:"APIKEY" secret:"true"`
	Import   ImportPolicy `yaml:"import"`
	// Inventory limits the torrents that seasonpackarr reads from the client. qBittorrent only.
	Inventory InventoryScope `yaml:"inventory"`
	// SourceFolders holds the absolute paths of the source folders. Their episode files join the inventory of the client.
	SourceFolders []string `yaml:"sourceFolders" env:"SOURCE_FOLDERS"`
}

// Clone copies the lists, so the copy shares no memory with c.
func (c Client) Clone() Client {
	clone := c
	clone.Import.Tags = slices.Clone(c.Import.Tags)
	clone.Inventory = c.Inventory.Clone()
	clone.SourceFolders = slices.Clone(c.SourceFolders)
	return clone
}

// Equal reports whether both client configs have the same value in each field. Nil and empty lists are equal.
func (c Client) Equal(other Client) bool {
	return c.Type == other.Type &&
		c.Host == other.Host &&
		c.Port == other.Port &&
		c.Username == other.Username &&
		c.Password == other.Password &&
		c.APIKey == other.APIKey &&
		c.Import.SavePath == other.Import.SavePath &&
		slices.Equal(c.Import.Tags, other.Import.Tags) &&
		c.Import.Category == other.Import.Category &&
		c.Import.DownloadPath == other.Import.DownloadPath &&
		c.Import.ContentLayout == other.Import.ContentLayout &&
		c.Inventory.Equal(other.Inventory) &&
		slices.Equal(c.SourceFolders, other.SourceFolders)
}

// InventoryScope selects the torrents of the inventory. A torrent is in the
// scope when it has an include category or an include tag, or when the scope
// has no includes, and it has no exclude category and no exclude tag. An
// exclude always wins. An empty scope selects every torrent. The scope never
// applies to the import.
type InventoryScope struct {
	IncludeCategories []string `yaml:"includeCategories" env:"INVENTORY_INCLUDE_CATEGORIES"`
	IncludeTags       []string `yaml:"includeTags" env:"INVENTORY_INCLUDE_TAGS"`
	ExcludeCategories []string `yaml:"excludeCategories" env:"INVENTORY_EXCLUDE_CATEGORIES"`
	ExcludeTags       []string `yaml:"excludeTags" env:"INVENTORY_EXCLUDE_TAGS"`
}

// Clone copies the lists, so the copy shares no memory with s.
func (s InventoryScope) Clone() InventoryScope {
	return InventoryScope{
		IncludeCategories: slices.Clone(s.IncludeCategories),
		IncludeTags:       slices.Clone(s.IncludeTags),
		ExcludeCategories: slices.Clone(s.ExcludeCategories),
		ExcludeTags:       slices.Clone(s.ExcludeTags),
	}
}

// Equal reports whether both scopes have the same lists. Nil and empty lists are equal.
func (s InventoryScope) Equal(other InventoryScope) bool {
	return slices.Equal(s.IncludeCategories, other.IncludeCategories) &&
		slices.Equal(s.IncludeTags, other.IncludeTags) &&
		slices.Equal(s.ExcludeCategories, other.ExcludeCategories) &&
		slices.Equal(s.ExcludeTags, other.ExcludeTags)
}

// Key returns the same text for equal scopes, for use as a map key.
func (s InventoryScope) Key() string {
	// A NUL byte cannot be part of a qBittorrent category or tag.
	return strings.Join([]string{
		strings.Join(s.IncludeCategories, "\x00"),
		strings.Join(s.IncludeTags, "\x00"),
		strings.Join(s.ExcludeCategories, "\x00"),
		strings.Join(s.ExcludeTags, "\x00"),
	}, "\x01")
}

// IsSet reports whether the scope limits the inventory.
func (s InventoryScope) IsSet() bool {
	return s.HasIncludes() || len(s.ExcludeCategories) > 0 || len(s.ExcludeTags) > 0
}

// HasIncludes reports whether the scope selects only the torrents with an include category or tag.
func (s InventoryScope) HasIncludes() bool {
	return len(s.IncludeCategories) > 0 || len(s.IncludeTags) > 0
}

// IncludesTag reports whether the tag is an include tag.
func (s InventoryScope) IncludesTag(tag string) bool {
	return slices.Contains(s.IncludeTags, tag)
}

// ExcludesCategory reports whether the category is an exclude category. It
// matches the exact name only, so it does not exclude subcategories.
func (s InventoryScope) ExcludesCategory(category string) bool {
	return slices.Contains(s.ExcludeCategories, category)
}

// ExcludesTag reports whether the tag is an exclude tag.
func (s InventoryScope) ExcludesTag(tag string) bool {
	return slices.Contains(s.ExcludeTags, tag)
}

// Selects reports whether a torrent with the category and tags is surely in
// the scope. It matches exact names. qBittorrent can also read the "/"
// subcategories of an include category: always from 5.2, before only when subcategories are on.
func (s InventoryScope) Selects(category string, tags []string) bool {
	if s.ExcludesCategory(category) || slices.ContainsFunc(tags, s.ExcludesTag) {
		return false
	}
	return !s.HasIncludes() || slices.Contains(s.IncludeCategories, category) || slices.ContainsFunc(tags, s.IncludesTag)
}

// ImportPolicy controls how /api/import re-imports a matched season pack back
// into the torrent client after the local episodes have been hardlinked.
//
// SavePath is shared by all clients. Tags apply to qBittorrent and Transmission.
// Deluge accepts at most one tag as its Label plugin label. Category,
// DownloadPath and ContentLayout are qBittorrent-only. A correctly imported
// torrent is always started once its data has been checked.
type ImportPolicy struct {
	// SavePath is the final import destination. When set it is used both as the
	// hardlink root and as the client's save/download directory. Optional for
	// qBittorrent (follows its automatic-management and manual category-path
	// preferences) and for Transmission (falls back to the session download
	// dir). Deluge requires an explicit path.
	SavePath string `yaml:"savePath" env:"IMPORT_SAVE_PATH"`
	// Tags are applied to the imported torrent (qBittorrent tags / Transmission
	// labels). Deluge accepts at most one entry as its Label plugin label.
	Tags []string `yaml:"tags" env:"IMPORT_TAGS"`

	// Category is the qBittorrent category to add the torrent with; also used to
	// resolve the import root when SavePath is empty. qBittorrent only.
	Category string `yaml:"category" env:"IMPORT_CATEGORY"`
	// DownloadPath is qBittorrent's temporary (incomplete) download path. It is
	// never used as the final import destination. qBittorrent only.
	DownloadPath string `yaml:"downloadPath" env:"IMPORT_DOWNLOAD_PATH"`
	// ContentLayout overrides the qBittorrent content layout
	// ("subfolder" | "nosubfolder" | "original"). Empty defers to the
	// qBittorrent default. qBittorrent only.
	ContentLayout string `yaml:"contentLayout" env:"IMPORT_CONTENT_LAYOUT"`
}

type FuzzyMatching struct {
	SkipRepackCompare  bool `yaml:"skipRepackCompare" env:"FUZZY_MATCHING_SKIP_REPACK_COMPARE"`
	SimplifyHdrCompare bool `yaml:"simplifyHdrCompare" env:"FUZZY_MATCHING_SIMPLIFY_HDR_COMPARE"`
	SimplifyWebCompare bool `yaml:"simplifyWebCompare" env:"FUZZY_MATCHING_SIMPLIFY_WEB_COMPARE"`
	SkipYearCompare    bool `yaml:"skipYearCompare" env:"FUZZY_MATCHING_SKIP_YEAR_COMPARE"`
}

type Notifications struct {
	NotificationLevel []string `yaml:"notificationLevel" env:"NOTIFICATIONS_NOTIFICATION_LEVEL" default:"MATCH,ERROR"`
	Discord           string   `yaml:"discord" env:"NOTIFICATIONS_DISCORD" secret:"true"`
	// Shoutrrr holds one Shoutrrr URL for each notification destination other than the Discord webhook.
	// Whitespace separates the URLs in the variable, because a Shoutrrr URL can hold commas, such as Telegram chats=a,b.
	Shoutrrr []string `yaml:"shoutrrr" env:"NOTIFICATIONS_SHOUTRRR" sep:"whitespace" secret:"true"`
}

// Search configures Prowlarr search and opt-in RSS monitoring.
type Search struct {
	IndexerIDs      []int  `yaml:"indexerIDs" env:"SEARCH_INDEXER_IDS"`
	ProwlarrURL     string `yaml:"prowlarrURL" env:"SEARCH_PROWLARR_URL"`
	APIKey          string `yaml:"apiKey" env:"SEARCH_API_KEY" secret:"true"`
	RSSInterval     string `yaml:"rssInterval" env:"SEARCH_RSS_INTERVAL" default:"0s"`
	RequestInterval string `yaml:"requestInterval" env:"SEARCH_REQUEST_INTERVAL" default:"10s"`
}

// Config is the service config. Each setting declares its keys in tags on its field:
//   - yaml: the config.yaml name.
//   - env: the variable name after SEASONPACKARR__, or after SEASONPACKARR__CLIENTS_<NAME>_ for a Client field.
//     Struct and map fields are groups and have no env tag. env:"-" marks a field that no variable sets.
//   - default: the default as variable text, for example "MATCH,ERROR" for a list. Client fields have no defaults.
//   - sep: "whitespace" for a list variable that whitespace separates. Other lists use commas.
//   - secret: "true" marks a secret setting that also accepts a _FILE environment variable whose value is a file path.
//
// The config package reads the tags once at package start and panics on a bad tag.
// Clone, Client.Equal, and Client.Clone stay hand-written, so a new field must be added there too.
type Config struct {
	// The runtime sets these fields. The yaml "-" tags keep config.yaml from setting
	// them, so the config load rejects them as unknown keys.
	Version            string             `yaml:"-" koanf:"-" env:"-"`
	ConfigPath         string             `yaml:"-" koanf:"-" env:"-"`
	Host               string             `yaml:"host" env:"HOST" default:"0.0.0.0"`
	Port               int                `yaml:"port" env:"PORT" default:"42069"`
	Clients            map[string]*Client `yaml:"clients"`
	LogPath            string             `yaml:"logPath" env:"LOG_PATH"`
	LogLevel           string             `yaml:"logLevel" env:"LOG_LEVEL" default:"DEBUG"`
	LogMaxSize         int                `yaml:"logMaxSize" env:"LOG_MAX_SIZE" default:"50"`
	LogMaxBackups      int                `yaml:"logMaxBackups" env:"LOG_MAX_BACKUPS" default:"3"`
	SmartMode          bool               `yaml:"smartMode" env:"SMART_MODE"`
	SmartModeThreshold float32            `yaml:"smartModeThreshold" env:"SMART_MODE_THRESHOLD" default:"0.75"`
	// SourceFolderScanInterval is the time between two scans of the source folders, as duration text.
	SourceFolderScanInterval string        `yaml:"sourceFolderScanInterval" env:"SOURCE_FOLDER_SCAN_INTERVAL" default:"15m"`
	FuzzyMatching            FuzzyMatching `yaml:"fuzzyMatching"`
	APIToken                 string        `yaml:"apiToken" env:"API_TOKEN" secret:"true"`
	Notifications            Notifications `yaml:"notifications"`
	Search                   Search        `yaml:"search"`
}

// Clone copies the lists, the client map, and each client, so the copy shares no memory with c.
// The copy always has a client map, and a nil client stays nil.
func (c Config) Clone() Config {
	clone := c
	clone.Search.IndexerIDs = slices.Clone(c.Search.IndexerIDs)
	clone.Clients = make(map[string]*Client, len(c.Clients))
	for name, client := range c.Clients {
		if client == nil {
			clone.Clients[name] = nil
			continue
		}
		clone.Clients[name] = new(client.Clone())
	}
	clone.Notifications.NotificationLevel = slices.Clone(c.Notifications.NotificationLevel)
	clone.Notifications.Shoutrrr = slices.Clone(c.Notifications.Shoutrrr)
	return clone
}

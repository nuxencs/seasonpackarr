// Copyright (c) 2023 - 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package placement

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nuxencs/seasonpackarr/internal/torrents"

	"github.com/autobrr/go-torrent/bencode"
	"github.com/autobrr/go-torrent/metainfo"
	zerologpkgerrors "github.com/rs/zerolog/pkgerrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	packName = "Show.S01.1080p.WEB-DL.H.264-RlsGrp"
	episode1 = "Show.S01E01.1080p.WEB-DL.H.264-RlsGrp.mkv"
	episode2 = "Show.S01E02.1080p.WEB-DL.H.264-RlsGrp.mkv"
)

// newInfo parses a torrent with the given metadata, so each test gets its
// torrent info through the parse, as production does.
func newInfo(t *testing.T, raw metainfo.Info) torrents.Info {
	t.Helper()

	raw.PieceLength = 256 * 1024
	infoBytes, err := bencode.Marshal(raw)
	require.NoError(t, err)
	var torrent bytes.Buffer
	require.NoError(t, (&metainfo.MetaInfo{InfoBytes: infoBytes}).Write(&torrent))

	info, err := torrents.ParseInfo(torrent.Bytes())
	require.NoError(t, err)
	return info
}

// newPackInfo is a directory torrent with two episodes of 7 bytes each.
func newPackInfo(t *testing.T) torrents.Info {
	t.Helper()
	return newInfo(t, metainfo.Info{
		Name: packName,
		Files: []metainfo.FileInfo{
			{Path: []string{episode1}, Length: 7},
			{Path: []string{episode2}, Length: 7},
		},
	})
}

// writeSource writes a reusable episode of 7 bytes outside of the import root.
func writeSource(t *testing.T, dir, name string) string {
	t.Helper()
	source := filepath.Join(dir, name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(source, []byte("episode"), 0o644))
	return source
}

func requireSameFile(t *testing.T, want, got string) {
	t.Helper()
	wantInfo, err := os.Stat(want)
	require.NoError(t, err)
	gotInfo, err := os.Stat(got)
	require.NoError(t, err)
	require.True(t, os.SameFile(wantInfo, gotInfo), "%s is not a hardlink to %s", got, want)
}

func TestLink_PutsFilesInPackFolder(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "import")
	source1 := writeSource(t, filepath.Join(dir, "library"), "one.mkv")
	source2 := writeSource(t, filepath.Join(dir, "library"), "two.mkv")

	outcomes := New(newPackInfo(t), PackFolderDestination(root)).Link([]PlannedLink{
		{Source: source1, TorrentPath: episode1},
		{Source: source2, TorrentPath: episode2},
	})

	target1 := filepath.Join(root, packName, episode1)
	target2 := filepath.Join(root, packName, episode2)
	require.Equal(t, []Outcome{
		{Status: Linked, Target: target1},
		{Status: Linked, Target: target2},
	}, outcomes)
	requireSameFile(t, source1, target1)
	requireSameFile(t, source2, target2)
}

func TestLink_PutsFilesBelowRootForFlatLayout(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "import")
	source := writeSource(t, filepath.Join(dir, "library"), "one.mkv")

	outcomes := New(newPackInfo(t), FlatDestination(root)).Link([]PlannedLink{{Source: source, TorrentPath: episode1}})

	target := filepath.Join(root, episode1)
	require.Equal(t, []Outcome{{Status: Linked, Target: target}}, outcomes)
	requireSameFile(t, source, target)
	assert.NoDirExists(t, filepath.Join(root, packName))
}

func TestDestination(t *testing.T) {
	assert.Equal(t, PackFolderDestination("/data/tv"), PackFolderDestination("/data/tv"))
	assert.Equal(t, FlatDestination("/data/tv"), FlatDestination("/data/tv"))
	assert.NotEqual(t, PackFolderDestination("/data/tv"), FlatDestination("/data/tv"))
	assert.NotEqual(t, FlatDestination("/data/tv"), FlatDestination("/data/movies"))
	assert.Equal(t, "/data/tv", FlatDestination("/data/tv").Root())
	assert.Equal(t, "/data/tv", PackFolderDestination("/data/tv").Root())
}

func TestLink_ReusesExistingHardlink(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "import")
	source := writeSource(t, filepath.Join(dir, "library"), "one.mkv")
	placed := New(newPackInfo(t), PackFolderDestination(root))
	links := []PlannedLink{{Source: source, TorrentPath: episode1}}
	target := filepath.Join(root, packName, episode1)
	want := []Outcome{{Status: Linked, Target: target}}

	require.Equal(t, want, placed.Link(links))
	require.Equal(t, want, placed.Link(links))

	requireSameFile(t, source, target)
}

// A source folder can overlap the import root, so a source can be at its own hardlink target. The link keeps the file
// as it is and counts it as linked.
func TestLink_KeepsSourceAtItsOwnHardlinkTarget(t *testing.T) {
	root := filepath.Join(t.TempDir(), "import")
	source := writeSource(t, filepath.Join(root, packName), episode1)
	before, err := os.Stat(source)
	require.NoError(t, err)

	outcomes := New(newPackInfo(t), PackFolderDestination(root)).Link([]PlannedLink{{Source: source, TorrentPath: episode1}})

	require.Equal(t, []Outcome{{Status: Linked, Target: source}}, outcomes)
	after, err := os.Stat(source)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))
	contents, err := os.ReadFile(source)
	require.NoError(t, err)
	require.Equal(t, []byte("episode"), contents)
}

func TestLink_KeepsOtherFileAtHardlinkTarget(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "import")
	source := writeSource(t, filepath.Join(dir, "library"), "one.mkv")
	target := filepath.Join(root, packName, episode1)
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	require.NoError(t, os.WriteFile(target, []byte("different"), 0o644))

	outcomes := New(newPackInfo(t), PackFolderDestination(root)).Link([]PlannedLink{{Source: source, TorrentPath: episode1}})

	require.Len(t, outcomes, 1)
	assert.Equal(t, Failed, outcomes[0].Status)
	assert.ErrorIs(t, outcomes[0].Err, fs.ErrExist)
	assert.Empty(t, outcomes[0].Target)
	content, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "different", string(content))
}

// TestLink_StaysBelowImportRoot: a prepared folder below the import root must
// not redirect a hardlink to another place on disk (issue #290).
func TestLink_StaysBelowImportRoot(t *testing.T) {
	newDirs := func(t *testing.T) (root, outside, source string) {
		t.Helper()
		dir := t.TempDir()
		root = filepath.Join(dir, "import")
		outside = filepath.Join(dir, "outside")
		require.NoError(t, os.Mkdir(root, 0o755))
		require.NoError(t, os.Mkdir(outside, 0o755))
		return root, outside, writeSource(t, filepath.Join(dir, "library"), "one.mkv")
	}
	links := func(source string) []PlannedLink {
		return []PlannedLink{{Source: source, TorrentPath: episode1}}
	}

	t.Run("symlinked pack folder that leaves the root", func(t *testing.T) {
		root, outside, source := newDirs(t)
		require.NoError(t, os.Symlink(outside, filepath.Join(root, packName)))

		outcomes := New(newPackInfo(t), PackFolderDestination(root)).Link(links(source))

		require.Len(t, outcomes, 1)
		assert.Equal(t, Failed, outcomes[0].Status)
		assert.Error(t, outcomes[0].Err)
		assert.NoFileExists(t, filepath.Join(outside, episode1))
	})

	t.Run("symlinked subfolder that leaves the root", func(t *testing.T) {
		root, outside, source := newDirs(t)
		require.NoError(t, os.Mkdir(filepath.Join(root, packName), 0o755))
		require.NoError(t, os.Symlink(outside, filepath.Join(root, packName, "Extras")))
		info := newInfo(t, metainfo.Info{
			Name:  packName,
			Files: []metainfo.FileInfo{{Path: []string{"Extras", episode1}, Length: 7}},
		})

		outcomes := New(info, PackFolderDestination(root)).Link([]PlannedLink{{Source: source, TorrentPath: "Extras/" + episode1}})

		require.Len(t, outcomes, 1)
		assert.Equal(t, Failed, outcomes[0].Status)
		assert.Error(t, outcomes[0].Err)
		assert.NoFileExists(t, filepath.Join(outside, episode1))
	})

	t.Run("relative symlink that stays below the root", func(t *testing.T) {
		root, _, source := newDirs(t)
		require.NoError(t, os.Mkdir(filepath.Join(root, "real"), 0o755))
		require.NoError(t, os.Symlink("real", filepath.Join(root, packName)))

		outcomes := New(newPackInfo(t), PackFolderDestination(root)).Link(links(source))

		require.Equal(t, []Outcome{{Status: Linked, Target: filepath.Join(root, packName, episode1)}}, outcomes)
		requireSameFile(t, source, filepath.Join(root, "real", episode1))
	})

	t.Run("import root that is a symlink", func(t *testing.T) {
		realRoot, _, source := newDirs(t)
		root := filepath.Join(filepath.Dir(realRoot), "link")
		require.NoError(t, os.Symlink(realRoot, root))

		outcomes := New(newPackInfo(t), PackFolderDestination(root)).Link(links(source))

		require.Equal(t, []Outcome{{Status: Linked, Target: filepath.Join(root, packName, episode1)}}, outcomes)
		requireSameFile(t, source, filepath.Join(realRoot, packName, episode1))
	})
}

func TestLink_ReportsMissingSourceAndLinksTheOthers(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "import")
	missing := filepath.Join(dir, "library", "gone.mkv")
	source := writeSource(t, filepath.Join(dir, "library"), "two.mkv")

	outcomes := New(newPackInfo(t), PackFolderDestination(root)).Link([]PlannedLink{
		{Source: missing, TorrentPath: episode1},
		{Source: source, TorrentPath: episode2},
	})

	require.Len(t, outcomes, 2)
	assert.Equal(t, SourceMissing, outcomes[0].Status)
	assert.Empty(t, outcomes[0].Target)
	// The error of the link call keeps its identity for the operator log.
	assert.ErrorIs(t, outcomes[0].Err, fs.ErrNotExist)
	_, ok := errors.AsType[*os.LinkError](outcomes[0].Err)
	assert.True(t, ok)
	assert.NoFileExists(t, filepath.Join(root, packName, episode1))

	target := filepath.Join(root, packName, episode2)
	assert.Equal(t, Outcome{Status: Linked, Target: target}, outcomes[1])
	requireSameFile(t, source, target)
}

// TestLink_RemovesOnlyFoldersThatItMadeWhenNoLinkWorks: a failed import must not leave an empty pack folder in the
// download folder of the client. A folder from before the call stays, also when it is empty.
func TestLink_RemovesOnlyFoldersThatItMadeWhenNoLinkWorks(t *testing.T) {
	const extra = "Extras/Show.S01E02.1080p.WEB-DL.H.264-RlsGrp.mkv"
	info := newInfo(t, metainfo.Info{
		Name: packName,
		Files: []metainfo.FileInfo{
			{Path: []string{episode1}, Length: 7},
			{Path: []string{"Extras", "Show.S01E02.1080p.WEB-DL.H.264-RlsGrp.mkv"}, Length: 7},
		},
	})
	links := func(dir string) []PlannedLink {
		return []PlannedLink{
			{Source: filepath.Join(dir, "library", "gone1.mkv"), TorrentPath: episode1},
			{Source: filepath.Join(dir, "library", "gone2.mkv"), TorrentPath: extra},
		}
	}

	t.Run("new pack folder", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "import")

		outcomes := New(info, PackFolderDestination(root)).Link(links(dir))

		assert.Equal(t, SourceMissing, outcomes[0].Status)
		assert.Equal(t, SourceMissing, outcomes[1].Status)
		assert.NoDirExists(t, filepath.Join(root, packName))
		assert.DirExists(t, root, "the import root is the folder of the operator")
	})
	t.Run("pack folder from before", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "import")
		require.NoError(t, os.MkdirAll(filepath.Join(root, packName), 0o755))

		New(info, PackFolderDestination(root)).Link(links(dir))

		assert.DirExists(t, filepath.Join(root, packName))
		assert.NoDirExists(t, filepath.Join(root, packName, "Extras"))
	})
	t.Run("one link works", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "import")
		planned := links(dir)
		planned[0].Source = writeSource(t, filepath.Join(dir, "library"), "one.mkv")

		outcomes := New(info, PackFolderDestination(root)).Link(planned)

		require.Equal(t, Linked, outcomes[0].Status)
		requireSameFile(t, planned[0].Source, filepath.Join(root, packName, episode1))
		assert.DirExists(t, filepath.Join(root, packName, "Extras"), "the client download uses the folders")
	})
}

// TestLink_RefusesPathThatIsNoFileOfTorrent: each hardlink target is a file of
// the validated torrent, also when a caller gives another path (issue #290).
func TestLink_RefusesPathThatIsNoFileOfTorrent(t *testing.T) {
	tests := map[string]string{
		"other file name":                           "Show.S01E03.1080p.WEB-DL.H.264-RlsGrp.mkv",
		"parent elements":                           "../../outside/" + episode1,
		"new folder below the parent of the root":   "../../created/" + episode1,
		"file of the torrent behind parent element": "Extras/../" + episode1,
		"absolute path":                             "/" + episode1,
		"empty path":                                "",
	}
	for name, torrentPath := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "import")
			outside := filepath.Join(dir, "outside")
			require.NoError(t, os.Mkdir(outside, 0o755))
			source := writeSource(t, filepath.Join(dir, "library"), "one.mkv")

			outcomes := New(newPackInfo(t), PackFolderDestination(root)).Link([]PlannedLink{{Source: source, TorrentPath: torrentPath}})

			require.Len(t, outcomes, 1)
			assert.Equal(t, Failed, outcomes[0].Status)
			assert.ErrorContains(t, outcomes[0].Err, "is not a file of torrent")
			assert.Empty(t, outcomes[0].Target)
			assert.NoFileExists(t, filepath.Join(outside, episode1))
			assert.NoDirExists(t, filepath.Join(dir, "created"))
			assert.NoDirExists(t, filepath.Join(root, packName))
		})
	}
}

func TestPlacement_RejectsSingleFileTorrent(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "import")
	source := writeSource(t, filepath.Join(dir, "library"), "one.mkv")
	info := newInfo(t, metainfo.Info{Name: episode1, Length: 7})

	for name, destination := range map[string]Destination{
		"pack folder": PackFolderDestination(root),
		"flat":        FlatDestination(root),
	} {
		t.Run(name, func(t *testing.T) {
			placed := New(info, destination)

			outcomes := placed.Link([]PlannedLink{{Source: source, TorrentPath: episode1}})

			require.Len(t, outcomes, 1)
			assert.Equal(t, Failed, outcomes[0].Status)
			assert.ErrorContains(t, outcomes[0].Err, "not a directory torrent")
			assert.NoDirExists(t, root)

			// The one file is at the place where a client puts it, with its size.
			require.NoError(t, os.MkdirAll(root, 0o755))
			require.NoError(t, os.Link(source, filepath.Join(root, episode1)))
			assert.False(t, placed.Complete())
			require.NoError(t, os.RemoveAll(root))
		})
	}
}

func TestLink_GivesEachLinkTheErrorOfImportRoot(t *testing.T) {
	dir := t.TempDir()
	// A file where the parent folder of the import root must be.
	blocker := filepath.Join(dir, "blocker")
	require.NoError(t, os.WriteFile(blocker, nil, 0o644))
	source := writeSource(t, filepath.Join(dir, "library"), "one.mkv")
	missing := filepath.Join(dir, "library", "gone.mkv")

	outcomes := New(newPackInfo(t), PackFolderDestination(filepath.Join(blocker, "import"))).Link([]PlannedLink{
		{Source: source, TorrentPath: episode1},
		{Source: missing, TorrentPath: episode2},
	})

	require.Len(t, outcomes, 2)
	require.Error(t, outcomes[0].Err)
	assert.Equal(t, Outcome{Err: outcomes[0].Err}, outcomes[0])
	assert.Equal(t, outcomes[0], outcomes[1], "a failure of the import root is no fact about one source")
}

func TestComplete(t *testing.T) {
	// newPack writes both episodes of the pack with their size of 7 bytes.
	newPack := func(t *testing.T) (root, packDir string) {
		t.Helper()
		root = filepath.Join(t.TempDir(), "import")
		packDir = filepath.Join(root, packName)
		writeSource(t, packDir, episode1)
		writeSource(t, packDir, episode2)
		return root, packDir
	}

	t.Run("all files present", func(t *testing.T) {
		root, _ := newPack(t)

		assert.True(t, New(newPackInfo(t), PackFolderDestination(root)).Complete())
	})

	t.Run("all files present in flat layout", func(t *testing.T) {
		_, packDir := newPack(t)

		assert.True(t, New(newPackInfo(t), FlatDestination(packDir)).Complete())
		assert.False(t, New(newPackInfo(t), PackFolderDestination(packDir)).Complete())
	})

	t.Run("one file missing", func(t *testing.T) {
		root, packDir := newPack(t)
		require.NoError(t, os.Remove(filepath.Join(packDir, episode2)))

		assert.False(t, New(newPackInfo(t), PackFolderDestination(root)).Complete())
	})

	t.Run("one file with another size", func(t *testing.T) {
		root, packDir := newPack(t)
		require.NoError(t, os.WriteFile(filepath.Join(packDir, episode2), []byte("short"), 0o644))

		assert.False(t, New(newPackInfo(t), PackFolderDestination(root)).Complete())
	})

	t.Run("padding file that is not on disk", func(t *testing.T) {
		root, _ := newPack(t)
		info := newInfo(t, metainfo.Info{
			Name: packName,
			Files: []metainfo.FileInfo{
				{Path: []string{episode1}, Length: 7},
				{Path: []string{".pad", "1017"}, Length: 1017, Attr: "p"},
				{Path: []string{episode2}, Length: 7},
			},
		})

		assert.True(t, New(info, PackFolderDestination(root)).Complete())
	})

	t.Run("hardlink target that is not a regular file", func(t *testing.T) {
		root, packDir := newPack(t)
		require.NoError(t, os.Remove(filepath.Join(packDir, episode2)))
		require.NoError(t, os.Mkdir(filepath.Join(packDir, episode2), 0o755))
		// The torrent expects the size that the folder has, so only its file type is wrong.
		stat, err := os.Stat(filepath.Join(packDir, episode2))
		require.NoError(t, err)
		info := newInfo(t, metainfo.Info{
			Name: packName,
			Files: []metainfo.FileInfo{
				{Path: []string{episode1}, Length: 7},
				{Path: []string{episode2}, Length: stat.Size()},
			},
		})

		assert.False(t, New(info, PackFolderDestination(root)).Complete())
	})

	t.Run("import root that is not on disk", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "import")

		assert.False(t, New(newPackInfo(t), PackFolderDestination(root)).Complete())
		assert.NoDirExists(t, root, "the completeness check must change nothing on disk")
	})
}

// TestComplete_StaysBelowImportRoot: the completeness check must refuse the
// symlinks that Link refuses. A client skips its full data check only for data
// that seasonpackarr can read below the import root (issue #351).
func TestComplete_StaysBelowImportRoot(t *testing.T) {
	newDirs := func(t *testing.T) (root, outside string) {
		t.Helper()
		dir := t.TempDir()
		root = filepath.Join(dir, "import")
		outside = filepath.Join(dir, "outside")
		require.NoError(t, os.Mkdir(root, 0o755))
		require.NoError(t, os.Mkdir(outside, 0o755))
		return root, outside
	}
	// writePack writes both episodes of the pack with their size of 7 bytes.
	writePack := func(t *testing.T, packDir string) {
		t.Helper()
		writeSource(t, packDir, episode1)
		writeSource(t, packDir, episode2)
	}

	t.Run("symlinked pack folder that leaves the root", func(t *testing.T) {
		root, outside := newDirs(t)
		writePack(t, outside)
		require.NoError(t, os.Symlink(outside, filepath.Join(root, packName)))

		assert.False(t, New(newPackInfo(t), PackFolderDestination(root)).Complete())
	})

	t.Run("symlinked subfolder that leaves the root", func(t *testing.T) {
		root, outside := newDirs(t)
		writeSource(t, outside, episode1)
		require.NoError(t, os.Mkdir(filepath.Join(root, packName), 0o755))
		require.NoError(t, os.Symlink(outside, filepath.Join(root, packName, "Extras")))
		info := newInfo(t, metainfo.Info{
			Name:  packName,
			Files: []metainfo.FileInfo{{Path: []string{"Extras", episode1}, Length: 7}},
		})

		assert.False(t, New(info, PackFolderDestination(root)).Complete())
	})

	t.Run("symlinked file that leaves the root", func(t *testing.T) {
		root, outside := newDirs(t)
		packDir := filepath.Join(root, packName)
		writeSource(t, packDir, episode1)
		require.NoError(t, os.Symlink(writeSource(t, outside, episode2), filepath.Join(packDir, episode2)))

		assert.False(t, New(newPackInfo(t), PackFolderDestination(root)).Complete())
	})

	t.Run("relative symlink that stays below the root", func(t *testing.T) {
		root, _ := newDirs(t)
		writePack(t, filepath.Join(root, "real"))
		require.NoError(t, os.Symlink("real", filepath.Join(root, packName)))

		assert.True(t, New(newPackInfo(t), PackFolderDestination(root)).Complete())
	})

	t.Run("import root that is a symlink", func(t *testing.T) {
		realRoot, _ := newDirs(t)
		writePack(t, filepath.Join(realRoot, packName))
		root := filepath.Join(filepath.Dir(realRoot), "link")
		require.NoError(t, os.Symlink(realRoot, root))

		assert.True(t, New(newPackInfo(t), PackFolderDestination(root)).Complete())
	})
}

// TestPlacement_RefusesRelativeImportRoot: a relative import root points below
// the working directory of seasonpackarr, while the client reads the same value
// relative to its own working directory (issue #351).
func TestPlacement_RefusesRelativeImportRoot(t *testing.T) {
	tests := map[string]string{
		"folder name":               "import",
		"current directory element": "." + string(filepath.Separator) + "import",
		"parent element":            filepath.Join("..", "import"),
		"empty path":                "",
	}
	for name, root := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			workDir := filepath.Join(dir, "work")
			require.NoError(t, os.Mkdir(workDir, 0o755))
			t.Chdir(workDir)
			source1 := writeSource(t, filepath.Join(dir, "library"), "one.mkv")
			source2 := writeSource(t, filepath.Join(dir, "library"), "two.mkv")
			placed := New(newPackInfo(t), PackFolderDestination(root))

			outcomes := placed.Link([]PlannedLink{
				{Source: source1, TorrentPath: episode1},
				{Source: source2, TorrentPath: episode2},
			})

			require.Len(t, outcomes, 2)
			assert.ErrorContains(t, outcomes[0].Err, "is not an absolute path")
			assert.Equal(t, Outcome{Err: outcomes[0].Err}, outcomes[0])
			assert.Equal(t, outcomes[0], outcomes[1])
			assert.Empty(t, dirNames(t, workDir), "nothing must appear below the working directory")
			assert.Equal(t, []string{"library", "work"}, dirNames(t, dir))

			// The pack is at the place that the relative path names, with its sizes.
			packDir := filepath.Join(workDir, root, packName)
			writeSource(t, packDir, episode1)
			writeSource(t, packDir, episode2)
			assert.False(t, placed.Complete())
		})
	}
}

// dirNames returns the sorted names of the entries directly below dir.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestLink_MakesNothingWithoutLinks(t *testing.T) {
	root := filepath.Join(t.TempDir(), "import")

	outcomes := New(newPackInfo(t), PackFolderDestination(root)).Link(nil)

	assert.Empty(t, outcomes)
	assert.NoDirExists(t, root)
}

func TestLinkError_NamesDifferentFilesystems(t *testing.T) {
	err := linkError(&os.LinkError{Op: "link", Old: "/data/tv/a.mkv", New: "/import/a.mkv", Err: errNotSameDevice})

	require.ErrorIs(t, err, ErrDifferentFilesystems)
	require.ErrorIs(t, err, errNotSameDevice)
	require.ErrorContains(t, err, "the hardlink source and the import root are on different filesystems")

	other := &os.LinkError{Op: "link", Err: fs.ErrPermission}
	require.Equal(t, error(other), linkError(other))
}

// The test needs a second filesystem. Linux has /dev/shm as tmpfs, so the test runs in CI.
func TestLink_FailsBetweenTwoFilesystems(t *testing.T) {
	sourceDir, err := os.MkdirTemp("/dev/shm", "placement-")
	if err != nil {
		t.Skip("no /dev/shm for a second filesystem")
	}
	t.Cleanup(func() { _ = os.RemoveAll(sourceDir) })
	root := filepath.Join(t.TempDir(), "import")
	require.NoError(t, os.MkdirAll(root, 0o755))
	source := writeSource(t, sourceDir, "one.mkv")
	// A probe link that works shows one filesystem.
	if os.Link(source, filepath.Join(root, "probe.mkv")) == nil {
		t.Skip("/dev/shm is on the filesystem of the temporary folder")
	}

	outcomes := New(newPackInfo(t), PackFolderDestination(root)).Link([]PlannedLink{{Source: source, TorrentPath: episode1}})

	require.Equal(t, Failed, outcomes[0].Status)
	require.ErrorIs(t, outcomes[0].Err, ErrDifferentFilesystems)
	require.NoFileExists(t, filepath.Join(root, packName, episode1))
	require.NoDirExists(t, filepath.Join(root, packName), "a failed link must not leave an empty pack folder")
}

// TestLink_CleanupKeepsFolderOfConcurrentLink: two clients can share an import root, and their imports to the same pack
// can run at the same time. The cleanup of a call with no link must not remove the folder that the other call links
// into.
func TestLink_CleanupKeepsFolderOfConcurrentLink(t *testing.T) {
	info := newPackInfo(t)
	for range 300 {
		dir := t.TempDir()
		root := filepath.Join(dir, "import")
		source := writeSource(t, filepath.Join(dir, "library"), "one.mkv")
		missing := []PlannedLink{{Source: filepath.Join(dir, "library", "gone.mkv"), TorrentPath: episode1}}
		present := []PlannedLink{{Source: source, TorrentPath: episode2}}

		var wg sync.WaitGroup
		var outcomes []Outcome
		wg.Go(func() { New(info, PackFolderDestination(root)).Link(missing) })
		wg.Go(func() { outcomes = New(info, PackFolderDestination(root)).Link(present) })
		wg.Wait()

		require.Equal(t, Linked, outcomes[0].Status, outcomes[0].Err)
	}
}

// TestLink_OtherImportRootDoesNotWait: a stalled filesystem must not block imports to an unrelated import root. The
// test holds the lock of one root, as a stalled link stage does.
func TestLink_OtherImportRootDoesNotWait(t *testing.T) {
	dir := t.TempDir()
	unlock, err := importRoots.lock(t.Context(), filepath.Join(dir, "stalled"))
	require.NoError(t, err)
	defer unlock()
	source := writeSource(t, filepath.Join(dir, "library"), "one.mkv")
	// newPackInfo uses require, so it runs on the test goroutine.
	placement := New(newPackInfo(t), PackFolderDestination(filepath.Join(dir, "import")))

	done := make(chan []Outcome)
	go func() { done <- placement.Link([]PlannedLink{{Source: source, TorrentPath: episode1}}) }()

	select {
	case outcomes := <-done:
		assert.Equal(t, Linked, outcomes[0].Status, outcomes[0].Err)
	case <-time.After(10 * time.Second):
		t.Fatal("the link stage waits for the lock of another import root")
	}
}

func TestLinkAttempt_RollbackPreservesReplacedTarget(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "import")
	source1 := writeSource(t, filepath.Join(dir, "library"), "one.mkv")
	source2 := writeSource(t, filepath.Join(dir, "library"), "two.mkv")
	attempt := New(newPackInfo(t), PackFolderDestination(root)).BeginLinks(t.Context())
	t.Cleanup(attempt.Keep)
	outcomes := attempt.Link([]PlannedLink{
		{Source: source1, TorrentPath: episode1},
		{Source: source2, TorrentPath: episode2},
	})
	require.Equal(t, Linked, outcomes[0].Status, outcomes[0].Err)
	require.Equal(t, Linked, outcomes[1].Status, outcomes[1].Err)
	packDir := filepath.Join(root, packName)
	target1 := filepath.Join(packDir, episode1)
	target2 := filepath.Join(packDir, episode2)
	require.NoError(t, os.Remove(target1))
	require.NoError(t, os.WriteFile(target1, []byte("replacement"), 0o644))

	require.NoError(t, attempt.Rollback())

	contents, err := os.ReadFile(target1)
	require.NoError(t, err)
	assert.Equal(t, "replacement", string(contents))
	assert.NoFileExists(t, target2, "remove the other hardlink created by this attempt")
	assert.DirExists(t, packDir, "preserve a created folder that is no longer empty")
}

func TestLinkAttempt_RollbackPreservesNonEmptyAndPreExistingFolders(t *testing.T) {
	t.Run("external file in created pack folder", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "import")
		source := writeSource(t, filepath.Join(dir, "library"), "one.mkv")
		attempt := New(newPackInfo(t), PackFolderDestination(root)).BeginLinks(t.Context())
		t.Cleanup(attempt.Keep)
		outcomes := attempt.Link([]PlannedLink{{Source: source, TorrentPath: episode1}})
		require.Equal(t, Linked, outcomes[0].Status, outcomes[0].Err)

		packDir := filepath.Join(root, packName)
		otherFile := filepath.Join(packDir, "notes.txt")
		require.NoError(t, os.WriteFile(otherFile, []byte("keep"), 0o644))

		require.NoError(t, attempt.Rollback())

		assert.NoFileExists(t, filepath.Join(packDir, episode1))
		assert.FileExists(t, otherFile)
		assert.DirExists(t, packDir)
	})

	t.Run("nested created folder under pre-existing pack folder", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "import")
		packDir := filepath.Join(root, packName)
		require.NoError(t, os.MkdirAll(packDir, 0o755))
		source := writeSource(t, filepath.Join(dir, "library"), "one.mkv")
		info := newInfo(t, metainfo.Info{
			Name:  packName,
			Files: []metainfo.FileInfo{{Path: []string{"Extras", episode1}, Length: 7}},
		})
		attempt := New(info, PackFolderDestination(root)).BeginLinks(t.Context())
		t.Cleanup(attempt.Keep)
		outcomes := attempt.Link([]PlannedLink{{Source: source, TorrentPath: "Extras/" + episode1}})
		require.Equal(t, Linked, outcomes[0].Status, outcomes[0].Err)

		require.NoError(t, attempt.Rollback())

		assert.NoDirExists(t, filepath.Join(packDir, "Extras"))
		assert.DirExists(t, packDir, "preserve a pre-existing empty pack folder")
	})
}

func TestLinkAttempt_RollbackCapturesStackTraceOnUnexpectedError(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("read-only directory permissions do not block unlink on Windows or as root")
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "import")
	source := writeSource(t, filepath.Join(dir, "library"), "one.mkv")
	attempt := New(newPackInfo(t), PackFolderDestination(root)).BeginLinks(t.Context())
	t.Cleanup(attempt.Keep)
	outcomes := attempt.Link([]PlannedLink{{Source: source, TorrentPath: episode1}})
	require.Equal(t, Linked, outcomes[0].Status, outcomes[0].Err)

	packDir := filepath.Join(root, packName)
	require.NoError(t, os.Chmod(packDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(packDir, 0o755) })

	err := attempt.Rollback()

	require.ErrorIs(t, err, fs.ErrPermission)
	assert.NotErrorIs(t, err, fs.ErrExist, "do not add a cascading non-empty directory error")
	assert.NotNil(t, zerologpkgerrors.MarshalStack(err))
}

func TestLinkAttempt_OverlappingDestinationsWaitForRollback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "import")
		source := writeSource(t, filepath.Join(dir, "library"), "one.mkv")
		info := newPackInfo(t)
		links := []PlannedLink{{Source: source, TorrentPath: episode1}}
		first := New(info, PackFolderDestination(root)).BeginLinks(t.Context())
		defer first.Keep()
		require.Equal(t, Linked, first.Link(links)[0].Status)

		packRoot := filepath.Join(root, packName)
		flat := New(info, FlatDestination(packRoot))
		done := make(chan []Outcome, 1)
		go func() { done <- flat.Link(links) }()
		synctest.Wait()
		require.Empty(t, done, "the flat import must wait while the pack-folder import can roll back")

		require.NoError(t, first.Rollback())
		outcomes := <-done
		require.Equal(t, Linked, outcomes[0].Status, outcomes[0].Err)
		requireSameFile(t, source, filepath.Join(packRoot, episode1))
	})
}

func TestLinkAttempt_CanceledWaitPreservesActiveAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "import")
		source := writeSource(t, filepath.Join(dir, "library"), "one.mkv")
		info := newPackInfo(t)
		first := New(info, FlatDestination(root)).BeginLinks(t.Context())
		defer first.Keep()
		require.Equal(t, Linked, first.Link([]PlannedLink{{Source: source, TorrentPath: episode1}})[0].Status)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		nested := filepath.Join(root, "nested")
		second := New(info, FlatDestination(nested)).BeginLinks(ctx)
		defer second.Keep()
		done := make(chan []Outcome, 1)
		go func() { done <- second.Link([]PlannedLink{{Source: source, TorrentPath: episode1}}) }()
		synctest.Wait()
		require.Empty(t, done)
		assert.NoDirExists(t, nested, "waiting must not create an import root")

		cancel()
		synctest.Wait()
		select {
		case outcomes := <-done:
			assert.ErrorIs(t, outcomes[0].Err, context.Canceled)
		default:
			t.Error("the wait did not end after cancellation")
		}
		assert.NoDirExists(t, nested)
		requireSameFile(t, source, filepath.Join(root, episode1))
	})
}

func TestResolveImportRoot_ResolvesSymlinkAboveMissingDirectory(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "import")
	require.NoError(t, os.Mkdir(root, 0o755))
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)

	resolved, err := resolveImportRoot(filepath.Join(alias, "missing", "pack"))

	require.NoError(t, err)
	assert.Equal(t, filepath.Join(canonicalRoot, "missing", "pack"), resolved)
	assert.NoDirExists(t, resolved)
}

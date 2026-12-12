// Copyright (c) 2023 - 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

// Package placement puts a season pack on disk. It builds each hardlink target
// below the import root, and no other package joins an import root with a
// pack name or a file path of a torrent.
package placement

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/nuxencs/seasonpackarr/internal/errtrace"
	"github.com/nuxencs/seasonpackarr/internal/torrents"
)

// Destination is the import root of a torrent client plus the layout that the
// client expects below it. Two destinations with the same root and layout are
// equal. The root must be an absolute path. With a relative root, each link
// fails and the pack data is not complete.
type Destination struct {
	root       string
	packFolder bool
}

// PackFolderDestination is a destination whose files go into the pack folder
// below root.
func PackFolderDestination(root string) Destination {
	return Destination{root: root, packFolder: true}
}

// FlatDestination is a destination whose files go directly below root, for a
// client layout without a subfolder.
func FlatDestination(root string) Destination {
	return Destination{root: root}
}

// Root returns the import root. The client import must use it as its save
// path, so that the client reads the files where Link put them.
func (d Destination) Root() string {
	return d.root
}

// PlannedLink is one hardlink that an import plan asks for.
type PlannedLink struct {
	// Source is the path on disk of the reusable episode.
	Source string
	// TorrentPath is the path of the file in the torrent, as torrents.File gives it.
	TorrentPath string
}

// LinkStatus is the result class of one planned hardlink.
type LinkStatus int

const (
	// Failed is the zero value, so an outcome that was never set is no success.
	Failed LinkStatus = iota
	// Linked means that the hardlink target is a hardlink to the source. The
	// link is new or is from an earlier attempt.
	Linked
	// SourceMissing means that the link failed and the source is not on disk.
	// The inventory that gave the source is then out of date.
	SourceMissing
)

// Outcome is the result of one planned hardlink.
type Outcome struct {
	Status LinkStatus
	// Target is the hardlink target. It is set only when Status is Linked.
	Target string
	// Err is set unless Status is Linked.
	Err error
}

// ErrDifferentFilesystems is the cause of a failed link whose source and import root are on different filesystems. A
// hardlink cannot cross a filesystem, so a source folder or a torrent save path must be on the filesystem of the
// import root.
var ErrDifferentFilesystems = errors.New("the hardlink source and the import root are on different filesystems")

// Placement is one torrent at one destination.
type Placement struct {
	info        torrents.Info
	destination Destination
}

// New binds a validated torrent info to a destination. It reads nothing from disk.
func New(info torrents.Info, destination Destination) Placement {
	return Placement{info: info, destination: destination}
}

// importRootLocks holds one *sync.Mutex for each import root. Two clients can
// share an import root, and the cleanup of one link stage must not remove a
// folder that another stage made or found and is about to link into. A lock for
// each root keeps a stalled filesystem from blocking the stages of other roots.
// The config gives few import roots, so the map does not grow without bound.
var importRootLocks sync.Map

// lockImportRoot locks the import root and returns the unlock function.
func lockImportRoot(root string) func() {
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	lock, _ := importRootLocks.LoadOrStore(filepath.Clean(root), new(sync.Mutex))
	mu := lock.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// Link makes the planned hardlinks and returns one outcome for each link in
// input order. A failure of the import root gives each link the same error.
// Link calls for one import root run one at a time.
func (p Placement) Link(links []PlannedLink) []Outcome {
	attempt := p.BeginLinks()
	defer attempt.Keep()
	return attempt.Link(links)
}

// LinkAttempt tracks the entries created before the torrent client takes over.
// It holds the import root lock across batches, including an import plan refresh.
type LinkAttempt struct {
	placement Placement
	root      *os.Root
	unlock    func()
	created   []createdEntry
}

type createdEntry struct {
	path string
	info fs.FileInfo
}

// BeginLinks starts a link attempt. The caller must finish it with Keep or Rollback.
func (p Placement) BeginLinks() *LinkAttempt {
	return &LinkAttempt{placement: p}
}

// Keep leaves the links in place and releases the import root.
func (a *LinkAttempt) Keep() {
	if a.root != nil {
		_ = a.root.Close()
		a.root = nil
		a.created = nil
		a.unlock()
	}
}

// Rollback removes entries created by this attempt that still identify the same
// file. It is safe to call after Keep, when the client may already own the pack.
func (a *LinkAttempt) Rollback() error {
	if a.root == nil {
		return nil
	}
	defer a.Keep()
	return a.removeCreated(0)
}

// Link makes another batch of links within the same attempt.
func (a *LinkAttempt) Link(links []PlannedLink) []Outcome {
	outcomes := make([]Outcome, len(links))
	failAll := func(err error) []Outcome {
		for index := range outcomes {
			outcomes[index] = Outcome{Err: err}
		}
		return outcomes
	}

	// Without a link there is no reason to make the import root.
	if len(links) == 0 {
		return outcomes
	}
	// A single-file torrent has no pack folder, and the import plan stops before it.
	if !a.placement.info.IsDir() {
		return failAll(errtrace.WithStack(fmt.Errorf("torrent %q is not a directory torrent", a.placement.info.Name())))
	}
	if a.root == nil {
		root, err := a.placement.openRoot(true)
		if err != nil {
			return failAll(err)
		}
		a.unlock = lockImportRoot(a.placement.destination.root)
		a.root = root
	}

	files := make(map[string]struct{})
	for file := range a.placement.info.Files() {
		files[file.Path] = struct{}{}
	}
	firstCreated := len(a.created)
	linked := false
	for index, link := range links {
		if _, ok := files[link.TorrentPath]; !ok {
			outcomes[index] = Outcome{Err: errtrace.WithStack(
				fmt.Errorf("%q is not a file of torrent %q", link.TorrentPath, a.placement.info.Name()),
			)}
			continue
		}
		outcomes[index] = a.link(link)
		linked = linked || outcomes[index].Status == Linked
	}
	if !linked {
		if err := a.removeCreated(firstCreated); err != nil {
			outcomes[0].Err = errors.Join(outcomes[0].Err, err)
		}
	}
	return outcomes
}

// Complete reports whether each file of the torrent that is not a padding file
// is a regular file with the expected size at its hardlink target. A client
// skips its full data check only for complete data, so any doubt gives false.
// It reads through os.Root, as Link does, so a hardlink target behind a symlink
// that Link refuses is not complete. It makes nothing on disk.
func (p Placement) Complete() bool {
	if !p.info.IsDir() {
		return false
	}
	rootDir, err := p.openRoot(false)
	if err != nil {
		return false
	}
	defer func() { _ = rootDir.Close() }()

	for file := range p.info.Files() {
		if file.Padding {
			continue
		}
		stat, err := rootDir.Stat(p.target(file.Path).rel)
		if err != nil || !stat.Mode().IsRegular() || stat.Size() != file.Size {
			return false
		}
	}
	return true
}

// openRoot opens the import root, and makes it first when create is set. The
// operator sets the root, so it can be new and can be a symlink. A relative root
// is refused: it names a folder below the working directory of seasonpackarr,
// and the client reads the same value relative to its own working directory.
func (p Placement) openRoot(create bool) (*os.Root, error) {
	root := p.destination.root
	if !filepath.IsAbs(root) {
		return nil, errtrace.WithStack(fmt.Errorf("import root %q is not an absolute path", root))
	}
	if create {
		if err := os.MkdirAll(root, 0o755); err != nil {
			return nil, errtrace.WithStack(err)
		}
	}
	rootDir, err := os.OpenRoot(root)
	if err != nil {
		return nil, errtrace.WithStack(err)
	}
	return rootDir, nil
}

func (a *LinkAttempt) link(link PlannedLink) Outcome {
	target := a.placement.target(link.TorrentPath)
	if err := a.hardlink(link.Source, target); err != nil {
		if _, statErr := os.Stat(link.Source); errors.Is(statErr, fs.ErrNotExist) {
			return Outcome{Status: SourceMissing, Err: err}
		}
		return Outcome{Err: err}
	}
	return Outcome{Status: Linked, Target: target.path}
}

// hardlinkTarget is one hardlink target in the two forms that a link needs.
type hardlinkTarget struct {
	// rel is relative to the import root, for the calls through os.Root.
	rel string
	// path is the import root joined with rel.
	path string
}

// target is the one place that joins the import root, the pack folder, and the
// path of a file in the torrent. The name and the path passed the check of the
// parse, so the result stays below the root.
func (p Placement) target(torrentPath string) hardlinkTarget {
	rel := filepath.FromSlash(torrentPath)
	if p.destination.packFolder {
		rel = filepath.Join(p.info.Name(), rel)
	}
	return hardlinkTarget{rel: rel, path: filepath.Join(p.destination.root, rel)}
}

// hardlink links source to target below rootDir. os.Root makes the target
// folders and rejects symlinks that leave the root. The link call uses the
// full path because os.Root requires both names to be below the root.
func (a *LinkAttempt) hardlink(source string, target hardlinkTarget) error {
	if err := a.makeFolders(filepath.Dir(target.rel)); err != nil {
		return errtrace.WithStack(err)
	}

	// A hardlink from an earlier attempt is also success, but another file at
	// the target stays a conflict.
	err := os.Link(source, target.path)
	if err == nil {
		info, err := a.root.Lstat(target.rel)
		if err != nil {
			return errtrace.WithStack(err)
		}
		a.created = append(a.created, createdEntry{path: target.rel, info: info})
		return nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return errtrace.WithStack(linkError(err))
	}

	sourceInfo, sourceErr := os.Stat(source)
	if sourceErr != nil {
		return errtrace.WithStack(sourceErr)
	}
	targetInfo, targetErr := os.Stat(target.path)
	if targetErr != nil {
		return errtrace.WithStack(targetErr)
	}
	if !os.SameFile(sourceInfo, targetInfo) {
		return errtrace.WithStack(err)
	}
	return nil
}

// makeFolders records only the directories created by this attempt.
func (a *LinkAttempt) makeFolders(rel string) error {
	var folder string
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		folder = filepath.Join(folder, part)
		err := a.root.Mkdir(folder, 0o755)
		switch {
		case err == nil:
			info, err := a.root.Lstat(folder)
			if err != nil {
				return err
			}
			if info.IsDir() {
				a.created = append(a.created, createdEntry{path: folder, info: info})
			}
		case !errors.Is(err, fs.ErrExist):
			return err
		}
	}
	// Mkdir does not resolve a name that exists, so a symlink that leaves the root gives "exists". MkdirAll resolves
	// each folder and rejects it.
	return a.root.MkdirAll(rel, 0o755)
}

// removeCreated walks backward so a directory is removed only after its links.
func (a *LinkAttempt) removeCreated(start int) error {
	var failures []error
	for index := len(a.created) - 1; index >= start; index-- {
		entry := a.created[index]
		info, err := a.root.Lstat(entry.path)
		if err == nil {
			if !os.SameFile(info, entry.info) {
				continue
			}
			err = a.root.Remove(entry.path)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			failures = append(failures, err)
		}
	}
	a.created = a.created[:start]
	return errors.Join(failures...)
}

// linkError names the cause of a failed link between two filesystems, because the text of the system is not clear
// about it.
func linkError(err error) error {
	if errors.Is(err, errNotSameDevice) {
		return fmt.Errorf("%w: %w", ErrDifferentFilesystems, err)
	}
	return err
}

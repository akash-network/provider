package inventory

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/fsnotify/fsnotify"
)

// configFileWatch keeps the configured parent, the resolved target's parent,
// and the current file identity watched. Directory watches survive replacement;
// the direct watch also sees writes through other links to the same file.
type configFileWatch struct {
	watcher *fsnotify.Watcher
	file    string
	target  string
	info    os.FileInfo
}

func newConfigFileWatch(watcher *fsnotify.Watcher, file string) (*configFileWatch, error) {
	abs, err := filepath.Abs(file)
	if err != nil {
		return nil, err
	}
	// Resolve parent aliases (such as /var on macOS) so the watch list
	// cannot contain two names for the same parent directory.
	dir, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return nil, err
	}
	w := &configFileWatch{watcher: watcher, file: filepath.Join(dir, filepath.Base(abs))}
	if err := watcher.Add(dir); err != nil {
		return nil, err
	}
	if _, err := w.refresh(); err != nil {
		return nil, err
	}
	return w, nil
}

// refresh reconciles the watches after the configured path or target changes.
// A path can retain its name while referring to a new inode.
func (w *configFileWatch) refresh() (bool, error) {
	target, err := filepath.EvalSymlinks(w.file)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(target)
	if err != nil {
		return false, err
	}

	dir := filepath.Dir(w.file)
	targetDir := filepath.Dir(target)
	changed := w.info == nil || target != w.target || !os.SameFile(w.info, info)
	current := w.watcher.WatchList()
	// Re-arm an inode watch when the path's identity changed, even when
	// fsnotify still lists the old watch under that same name.
	for _, watched := range current {
		if watched == dir || watched == targetDir || (watched == target && !changed) {
			continue
		}
		if err := w.watcher.Remove(watched); err != nil &&
			!errors.Is(err, fsnotify.ErrNonExistentWatch) && !errors.Is(err, syscall.EINVAL) {
			return false, err
		}
	}

	for _, wanted := range []string{dir, targetDir, target} {
		if slices.Contains(w.watcher.WatchList(), wanted) {
			continue
		}
		if err := w.watcher.Add(wanted); err != nil {
			return false, err
		}
	}
	w.target = target
	w.info = info
	return changed || !slices.Contains(current, target), nil
}

func (w *configFileWatch) matches(evt fsnotify.Event) bool {
	name := filepath.Clean(evt.Name)
	// ConfigMap projections update ..data instead of the visible file link.
	return name == w.file || name == w.target || name == filepath.Join(filepath.Dir(w.file), "..data")
}

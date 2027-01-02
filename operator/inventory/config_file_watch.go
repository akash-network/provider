package inventory

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/fsnotify/fsnotify"
)

type configWatchSet interface {
	Add(string) error
	Remove(string) error
	WatchList() []string
}

// configFileWatch keeps the configured parent, the resolved target's parent,
// and the current file identity watched. Directory watches survive replacement;
// the direct watch also sees writes through other links to the same file.
type configFileWatch struct {
	watcher       configWatchSet
	configured    string
	file          string
	target        string
	info          os.FileInfo
	onAuxWatchErr func(error)
}

func newConfigFileWatch(watcher configWatchSet, file string, onAuxWatchErr func(error)) (*configFileWatch, error) {
	abs, err := filepath.Abs(file)
	if err != nil {
		return nil, err
	}
	w := &configFileWatch{watcher: watcher, configured: abs, onAuxWatchErr: onAuxWatchErr}
	if _, err := w.refresh(); err != nil {
		return nil, err
	}
	return w, nil
}

// refresh reconciles the watches after the configured path or target changes.
// A path can retain its name while referring to a new inode.
func (w *configFileWatch) refresh() (bool, error) {
	// Resolve the configured parent on every refresh. Its symlink may
	// now point to a different directory; canonical names also prevent
	// duplicate watches for aliases such as /var on macOS.
	dir, err := filepath.EvalSymlinks(filepath.Dir(w.configured))
	if err != nil {
		return false, err
	}
	file := filepath.Join(dir, filepath.Base(w.configured))
	target, err := filepath.EvalSymlinks(file)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(target)
	if err != nil {
		return false, err
	}

	targetDir := filepath.Dir(target)
	changed := w.info == nil || file != w.file || target != w.target || !os.SameFile(w.info, info)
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

	// The configured directory and direct file watches are required.
	for _, wanted := range []string{dir, target} {
		if slices.Contains(w.watcher.WatchList(), wanted) {
			continue
		}
		if err := w.watcher.Add(wanted); err != nil {
			return false, err
		}
	}
	// The extra target-parent watch improves notification latency for
	// replacements. If registration fails, the required file watch and
	// periodic identity reconciliation still monitor the configured file.
	// Try again when the identity changes, not on every unchanged tick.
	rearmed := changed || !slices.Contains(current, target)
	if targetDir != dir && rearmed && !slices.Contains(w.watcher.WatchList(), targetDir) {
		if err := w.watcher.Add(targetDir); err != nil && w.onAuxWatchErr != nil {
			w.onAuxWatchErr(err)
		}
	}

	w.file = file
	w.target = target
	w.info = info
	return rearmed, nil
}

func (w *configFileWatch) matches(evt fsnotify.Event) bool {
	name := filepath.Clean(evt.Name)
	// ConfigMap projections update ..data instead of the visible file link.
	return name == w.file || name == w.target || name == filepath.Join(filepath.Dir(w.file), "..data")
}

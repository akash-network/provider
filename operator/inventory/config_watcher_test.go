package inventory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"github.com/troian/pubsub"
	"pkg.akt.dev/go/util/ctxlog"

	"github.com/akash-network/provider/tools/fromctx"
	"github.com/akash-network/provider/tools/logging/logtest"
)

func TestConfigWatcherReload(t *testing.T) {
	tests := []struct {
		name string
		save func(t *testing.T, file string, revision int)
	}{
		{"in place", func(t *testing.T, file string, revision int) {
			require.NoError(t, os.WriteFile(file, configRevision(revision), 0600))
		}},
		{"atomic save", atomicConfigSave},
		{"symlink target write", func(t *testing.T, file string, revision int) {
			target := filepath.Join(filepath.Dir(filepath.Dir(file)), "target.yaml")
			require.NoError(t, os.WriteFile(target, configRevision(revision), 0600))
			if revision == 0 {
				require.NoError(t, os.Symlink(target, file))
			}
		}},
		{"external symlink target atomic save", func(t *testing.T, file string, revision int) {
			target := filepath.Join(filepath.Dir(filepath.Dir(file)), "target.yaml")
			atomicConfigSave(t, target, revision)
			if revision == 0 {
				require.NoError(t, os.Symlink(target, file))
			}
		}},
		{"symlink retarget and write", func(t *testing.T, file string, revision int) {
			dir := filepath.Dir(filepath.Dir(file))
			if revision == 0 {
				target := filepath.Join(dir, "initial.yaml")
				require.NoError(t, os.WriteFile(target, configRevision(revision), 0600))
				require.NoError(t, os.Symlink(target, file))
				return
			}

			target := filepath.Join(dir, "updated.yaml")
			require.NoError(t, os.WriteFile(target, configRevision(revision), 0600))
			if revision == 1 {
				next := file + ".tmp"
				require.NoError(t, os.Symlink(target, next))
				require.NoError(t, os.Rename(next, file))
			}
		}},
		{"hard link write", func(t *testing.T, file string, revision int) {
			alias := filepath.Join(filepath.Dir(filepath.Dir(file)), "alias.yaml")
			if revision == 0 {
				require.NoError(t, os.WriteFile(file, configRevision(revision), 0600))
				require.NoError(t, os.Link(file, alias))
				return
			}
			require.NoError(t, os.WriteFile(alias, configRevision(revision), 0600))
		}},
		{"hard link after replacement", func(t *testing.T, file string, revision int) {
			alias := filepath.Join(filepath.Dir(filepath.Dir(file)), "alias.yaml")
			switch revision {
			case 0:
				require.NoError(t, os.WriteFile(file, configRevision(revision), 0600))
			case 1:
				atomicConfigSave(t, file, revision)
				require.NoError(t, os.Link(file, alias))
			case 2:
				require.NoError(t, os.WriteFile(alias, configRevision(revision), 0600))
			}
		}},
		{"symlinked parent retarget and write", func(t *testing.T, file string, revision int) {
			parent := filepath.Dir(file)
			root := filepath.Dir(parent)
			if revision == 0 {
				targetDir := filepath.Join(root, "initial-parent")
				require.NoError(t, os.Mkdir(targetDir, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(targetDir, filepath.Base(file)), configRevision(revision), 0600))
				require.NoError(t, os.Remove(parent))
				require.NoError(t, os.Symlink(targetDir, parent))
				return
			}

			targetDir := filepath.Join(root, "updated-parent")
			if revision == 1 {
				require.NoError(t, os.Mkdir(targetDir, 0700))
			}
			require.NoError(t, os.WriteFile(filepath.Join(targetDir, filepath.Base(file)), configRevision(revision), 0600))
			if revision == 1 {
				next := parent + ".tmp"
				require.NoError(t, os.Symlink(targetDir, next))
				require.NoError(t, os.Rename(next, parent))
			}
		}},
		{"nested symlinked directory swaps", func(t *testing.T, file string, revision int) {
			parent := filepath.Dir(file)
			root := filepath.Dir(parent)
			current := filepath.Join(root, fmt.Sprintf("revision-%d", revision))
			require.NoError(t, os.MkdirAll(filepath.Join(current, "sub"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(current, "sub", filepath.Base(file)), configRevision(revision), 0600))
			next := filepath.Join(root, "..data_tmp")
			require.NoError(t, os.Symlink(filepath.Base(current), next))
			require.NoError(t, os.Rename(next, filepath.Join(root, "..data")))
			if revision == 0 {
				require.NoError(t, os.Remove(parent))
				require.NoError(t, os.Symlink(filepath.Join("..data", "sub"), parent))
				return
			}

			previous := filepath.Join(root, fmt.Sprintf("revision-%d", revision-1))
			require.NoError(t, os.Remove(filepath.Join(previous, "sub", filepath.Base(file))))
			require.NoError(t, os.Remove(filepath.Join(previous, "sub")))
			require.NoError(t, os.Remove(previous))
		}},
		{"symlink swap", func(t *testing.T, file string, revision int) {
			dir := filepath.Dir(file)
			current := filepath.Join(dir, fmt.Sprintf("revision-%d", revision))
			require.NoError(t, os.Mkdir(current, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(current, filepath.Base(file)), configRevision(revision), 0600))
			next := filepath.Join(dir, "..data_tmp")
			require.NoError(t, os.Symlink(filepath.Base(current), next))
			require.NoError(t, os.Rename(next, filepath.Join(dir, "..data")))
			if revision == 0 {
				require.NoError(t, os.Symlink(filepath.Join("..data", filepath.Base(file)), file))
				return
			}
			previous := filepath.Join(dir, fmt.Sprintf("revision-%d", revision-1))
			require.NoError(t, os.Remove(filepath.Join(previous, filepath.Base(file))))
			require.NoError(t, os.Remove(previous))
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "config")
			require.NoError(t, os.Mkdir(dir, 0700))
			file := filepath.Join(dir, "config.yaml")
			tt.save(t, file, 0)

			updates := startConfigWatcher(t, file)

			awaitRevision := func(revision int) {
				t.Helper()
				require.Eventuallyf(t, func() bool {
					select {
					case msg := <-updates:
						return msg.(Config).Version.String() == fmt.Sprintf("1.0.0+revision.%d", revision)
					default:
						return false
					}
				}, 5*time.Second, 10*time.Millisecond, "configuration revision %d was not published", revision)
			}

			awaitRevision(0)
			for revision := 1; revision <= 2; revision++ {
				tt.save(t, file, revision)
				awaitRevision(revision)
			}
		})
	}
}

func configRevision(revision int) []byte {
	return []byte(fmt.Sprintf("version: v1.0.0+revision.%d\n", revision))
}

func atomicConfigSave(t *testing.T, file string, revision int) {
	t.Helper()
	next := file + ".tmp"
	require.NoError(t, os.WriteFile(next, configRevision(revision), 0600))
	require.NoError(t, os.Rename(next, file))
}

func TestConfigFileWatchReconcilesTargets(t *testing.T) {
	t.Run("stable parent", func(t *testing.T) { testConfigFileWatchReconcilesTargets(t, false) })
	t.Run("linked parent", func(t *testing.T) { testConfigFileWatchReconcilesTargets(t, true) })
}

func testConfigFileWatchReconcilesTargets(t *testing.T, linkedParent bool) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dir := filepath.Join(root, "config")
	if !linkedParent {
		require.NoError(t, os.Mkdir(dir, 0700))
	}
	file := filepath.Join(dir, "config.yaml")
	watcher, err := fsnotify.NewWatcher()
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case _, ok := <-watcher.Events:
				if !ok {
					return
				}
			case _, ok := <-watcher.Errors:
				if !ok {
					return
				}
			}
		}
	}()
	t.Cleanup(func() {
		require.NoError(t, watcher.Close())
		<-done
	})

	var fileWatch *configFileWatch
	for revision := 0; revision < 3; revision++ {
		targetDir := filepath.Join(root, fmt.Sprintf("target-%d", revision))
		require.NoError(t, os.Mkdir(targetDir, 0700))
		target := filepath.Join(targetDir, "target.yaml")
		require.NoError(t, os.WriteFile(target, configRevision(revision), 0600))

		watchDir := dir
		if linkedParent {
			watchDir = filepath.Join(root, fmt.Sprintf("parent-%d", revision))
			require.NoError(t, os.Mkdir(watchDir, 0700))
		}
		watchedFile := filepath.Join(watchDir, filepath.Base(file))
		next := watchedFile + ".tmp"
		require.NoError(t, os.Symlink(target, next))
		require.NoError(t, os.Rename(next, watchedFile))
		if linkedParent {
			nextDir := dir + ".tmp"
			require.NoError(t, os.Symlink(watchDir, nextDir))
			require.NoError(t, os.Rename(nextDir, dir))
		}
		if fileWatch == nil {
			fileWatch, err = newConfigFileWatch(watcher, file, nil)
			require.NoError(t, err)
		} else {
			changed, err := fileWatch.refresh()
			require.NoError(t, err)
			require.True(t, changed)
		}
		require.ElementsMatch(t, []string{watchDir, targetDir, target}, watcher.WatchList())

		// An unchanged file should not request another reload or add watches.
		changed, err := fileWatch.refresh()
		require.NoError(t, err)
		require.False(t, changed)
		require.ElementsMatch(t, []string{watchDir, targetDir, target}, watcher.WatchList())
	}
}

func startConfigWatcher(t *testing.T, file string) <-chan interface{} {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set(FlagConfig, file)

	ctx, cancel := context.WithCancel(context.Background())
	bus := pubsub.New(ctx, 100)
	ctx = context.WithValue(ctx, fromctx.CtxKeyPubSub, bus)
	ctx = ctxlog.WithLogger(ctx, logtest.New())

	updates := bus.Sub(topicInventoryConfig)
	done := make(chan error, 1)
	go func() { done <- configWatcher(ctx, file) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Error("configuration watcher did not stop")
		}
	})

	return updates
}

func TestConfigWatcherIdle(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(file, configRevision(0), 0600))
	updates := startConfigWatcher(t, file)
	select {
	case msg := <-updates:
		require.Equal(t, "1.0.0+revision.0", msg.(Config).Version.String())
	case <-time.After(5 * time.Second):
		t.Fatal("initial configuration was not published")
	}

	// Reconciliation should not publish again when the path and file
	// identity remain unchanged across two timer ticks.
	select {
	case msg := <-updates:
		t.Fatalf("idle configuration watcher published an unexpected update: %v", msg)
	case <-time.After(2500 * time.Millisecond):
	}
}

type configWatchSetStub struct {
	paths    map[string]struct{}
	failPath string
	failErr  error
}

func (w *configWatchSetStub) Add(path string) error {
	if path == w.failPath {
		return w.failErr
	}
	w.paths[path] = struct{}{}
	return nil
}

func (w *configWatchSetStub) Remove(path string) error {
	delete(w.paths, path)
	return nil
}

func (w *configWatchSetStub) WatchList() []string {
	paths := make([]string, 0, len(w.paths))
	for path := range w.paths {
		paths = append(paths, path)
	}
	return paths
}

func TestConfigFileWatchRegistrationErrors(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dir := filepath.Join(root, "config")
	targetDir := filepath.Join(root, "target")
	require.NoError(t, os.Mkdir(dir, 0700))
	require.NoError(t, os.Mkdir(targetDir, 0700))
	file := filepath.Join(dir, "config.yaml")
	target := filepath.Join(targetDir, "target.yaml")
	require.NoError(t, os.WriteFile(target, configRevision(0), 0600))
	require.NoError(t, os.Symlink(target, file))

	// Exercise the registration error contract with a stub, not changes
	// to filesystem permissions.
	registrationErr := errors.New("watch registration unavailable")
	newStub := func(failPath string) *configWatchSetStub {
		return &configWatchSetStub{paths: make(map[string]struct{}), failPath: failPath, failErr: registrationErr}
	}

	t.Run("auxiliary watch", func(t *testing.T) {
		watcher := newStub(targetDir)
		var reported []error
		fileWatch, err := newConfigFileWatch(watcher, file, func(err error) {
			reported = append(reported, err)
		})
		require.NoError(t, err)
		require.Equal(t, []error{registrationErr}, reported)
		require.ElementsMatch(t, []string{dir, target}, watcher.WatchList())

		changed, err := fileWatch.refresh()
		require.NoError(t, err)
		require.False(t, changed)
		require.Len(t, reported, 1)

		atomicConfigSave(t, target, 1)
		changed, err = fileWatch.refresh()
		require.NoError(t, err)
		require.True(t, changed)
		require.Len(t, reported, 2)
		require.ElementsMatch(t, []string{dir, target}, watcher.WatchList())

		// On the next valid replacement, retry the auxiliary registration.
		watcher.failPath = ""
		atomicConfigSave(t, target, 2)
		changed, err = fileWatch.refresh()
		require.NoError(t, err)
		require.True(t, changed)
		require.Len(t, reported, 2)
		require.ElementsMatch(t, []string{dir, targetDir, target}, watcher.WatchList())
	})

	for _, requiredPath := range []string{dir, target} {
		t.Run("required "+filepath.Base(requiredPath), func(t *testing.T) {
			watcher := newStub(requiredPath)
			_, err := newConfigFileWatch(watcher, file, nil)
			require.ErrorIs(t, err, registrationErr)
		})
	}
}

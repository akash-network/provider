package inventory

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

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
		{"atomic save", func(t *testing.T, file string, revision int) {
			next := file + ".tmp"
			require.NoError(t, os.WriteFile(next, configRevision(revision), 0600))
			require.NoError(t, os.Rename(next, file))
		}},
		{"symlink target write", func(t *testing.T, file string, revision int) {
			target := filepath.Join(filepath.Dir(filepath.Dir(file)), "target.yaml")
			require.NoError(t, os.WriteFile(target, configRevision(revision), 0600))
			if revision == 0 {
				require.NoError(t, os.Symlink(target, file))
			}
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

			awaitRevision := func(revision int) {
				t.Helper()
				require.Eventually(t, func() bool {
					select {
					case msg := <-updates:
						return msg.(Config).Version.String() == fmt.Sprintf("1.0.0+revision.%d", revision)
					default:
						return false
					}
				}, 5*time.Second, 10*time.Millisecond)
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

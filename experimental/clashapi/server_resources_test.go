package clashapi

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/require"
)

func createExternalUIArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for name, content := range files {
		entry, err := writer.Create(name)
		require.NoError(t, err)
		_, err = entry.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	return archive.Bytes()
}

func TestDownloadExternalUIZIPRejectsTraversal(t *testing.T) {
	server := &Server{ctx: context.Background()}
	output := t.TempDir()
	archive := createExternalUIArchive(t, map[string]string{
		"ui/index.html":       "safe",
		"ui/../../escaped.js": "unsafe",
	})

	err := server.downloadZIP(bytes.NewReader(archive), output)
	require.Error(t, err)
	_, statErr := os.Stat(filepath.Join(filepath.Dir(output), "escaped.js"))
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestInstallExternalUIPreservesCurrentVersionOnInvalidArchive(t *testing.T) {
	root := t.TempDir()
	output := filepath.Join(root, "ui")
	require.NoError(t, os.Mkdir(output, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(output, "index.html"), []byte("current"), 0o644))
	server := &Server{ctx: context.Background(), externalUI: output}

	err := server.installExternalUI(bytes.NewReader([]byte("not a zip archive")))
	require.Error(t, err)
	content, readErr := os.ReadFile(filepath.Join(output, "index.html"))
	require.NoError(t, readErr)
	require.Equal(t, "current", string(content))
}

func TestInstallExternalUIReplacesCurrentVersion(t *testing.T) {
	root := t.TempDir()
	output := filepath.Join(root, "ui")
	require.NoError(t, os.Mkdir(output, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(output, "index.html"), []byte("old"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(output, "old.html"), []byte("old"), 0o644))
	server := &Server{ctx: context.Background(), externalUI: output}
	archive := createExternalUIArchive(t, map[string]string{"ui/index.html": "new"})

	require.NoError(t, server.installExternalUI(bytes.NewReader(archive)))
	content, err := os.ReadFile(filepath.Join(output, "index.html"))
	require.NoError(t, err)
	require.Equal(t, "new", string(content))
	_, err = os.Stat(filepath.Join(output, "old.html"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestInstallExternalUICleansUpStaleDirectories(t *testing.T) {
	root := t.TempDir()
	output := filepath.Join(root, "ui")
	staleBackup := filepath.Join(root, ".external-ui-backup-stale")
	staleUpdate := filepath.Join(root, ".external-ui-update-stale")
	require.NoError(t, os.MkdirAll(staleBackup, 0o755))
	require.NoError(t, os.MkdirAll(staleUpdate, 0o755))

	server := &Server{ctx: context.Background(), externalUI: output}
	archive := createExternalUIArchive(t, map[string]string{"ui/index.html": "fresh"})
	require.NoError(t, server.installExternalUI(bytes.NewReader(archive)))

	_, err := os.Stat(staleBackup)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(staleUpdate)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestRecoverExternalUIFromBackupWhenPrimaryMissing(t *testing.T) {
	root := t.TempDir()
	output := filepath.Join(root, "ui")
	backup := filepath.Join(root, ".external-ui-backup-1")
	staleUpdate := filepath.Join(root, ".external-ui-update-1")
	require.NoError(t, os.MkdirAll(backup, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(backup, "index.html"), []byte("recovered"), 0o644))
	require.NoError(t, os.MkdirAll(staleUpdate, 0o755))

	server := &Server{ctx: context.Background(), externalUI: output}

	// Before recovery, cleanup without includeBackups must preserve backup.
	server.cleanupExternalUIDirs(context.Background(), root, false)
	_, err := os.Stat(backup)
	require.NoError(t, err)
	_, err = os.Stat(staleUpdate)
	require.ErrorIs(t, err, os.ErrNotExist)

	// Recovery restores the backup into output when primary UI is missing.
	require.NoError(t, server.recoverExternalUI(context.Background()))
	content, err := os.ReadFile(filepath.Join(output, "index.html"))
	require.NoError(t, err)
	require.Equal(t, "recovered", string(content))
	_, err = os.Stat(backup)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestRecoverExternalUISelectsLatestTransaction(t *testing.T) {
	root := t.TempDir()
	output := filepath.Join(root, "ui")
	require.NoError(t, os.MkdirAll(output, 0o755))

	olderBackup := filepath.Join(root, ".external-ui-backup-00000000000000001000-a")
	newerBackup := filepath.Join(root, ".external-ui-backup-00000000000000002000-b")
	require.NoError(t, os.MkdirAll(olderBackup, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(olderBackup, "index.html"), []byte("older"), 0o644))
	require.NoError(t, os.MkdirAll(newerBackup, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(newerBackup, "index.html"), []byte("newer"), 0o644))

	server := &Server{ctx: context.Background(), externalUI: output}
	require.NoError(t, server.recoverExternalUI(context.Background()))

	content, err := os.ReadFile(filepath.Join(output, "index.html"))
	require.NoError(t, err)
	require.Equal(t, "newer", string(content))
	_, err = os.Stat(olderBackup)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(newerBackup)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestInstallExternalUIRejectsArchiveWithoutIndexHTML(t *testing.T) {
	root := t.TempDir()
	output := filepath.Join(root, "ui")
	require.NoError(t, os.MkdirAll(output, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(output, "index.html"), []byte("existing"), 0o644))

	server := &Server{ctx: context.Background(), externalUI: output}
	archive := createExternalUIArchive(t, map[string]string{"ui/app.js": "console.log(1)"})
	err := server.installExternalUI(bytes.NewReader(archive))
	require.Error(t, err)

	content, readErr := os.ReadFile(filepath.Join(output, "index.html"))
	require.NoError(t, readErr)
	require.Equal(t, "existing", string(content))
}

func TestCheckAndDownloadExternalUIAcceptance(t *testing.T) {
	archive := createExternalUIArchive(t, map[string]string{"ui/index.html": "downloaded"})
	var requests atomic.Int32
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(archive)
	}))
	defer httpServer.Close()

	newTestServer := func(output string) *Server {
		ctx := service.ContextWith[adapter.HTTPClientManager](context.Background(), &uiTestHTTPClientManager{
			transport: &uiTestTransport{RoundTripper: http.DefaultTransport},
		})
		return &Server{
			ctx:                   ctx,
			logger:                log.NewNOPFactory().NewLogger("clashapi"),
			externalUI:            output,
			externalUIDownloadURL: httpServer.URL,
		}
	}

	t.Run("empty primary without backup triggers download", func(t *testing.T) {
		requests.Store(0)
		root := t.TempDir()
		output := filepath.Join(root, "ui")
		require.NoError(t, os.MkdirAll(output, 0o755))

		server := newTestServer(output)
		require.NoError(t, server.checkAndDownloadExternalUI(context.Background(), false))
		require.EqualValues(t, 1, requests.Load())

		content, err := os.ReadFile(filepath.Join(output, "index.html"))
		require.NoError(t, err)
		require.Equal(t, "downloaded", string(content))
	})

	t.Run("empty primary with valid backup recovers without download", func(t *testing.T) {
		requests.Store(0)
		root := t.TempDir()
		output := filepath.Join(root, "ui")
		require.NoError(t, os.MkdirAll(output, 0o755))
		backup := filepath.Join(root, ".external-ui-backup-00000000000000001000-000001-a")
		require.NoError(t, os.MkdirAll(backup, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(backup, "index.html"), []byte("from-backup"), 0o644))

		server := newTestServer(output)
		require.NoError(t, server.checkAndDownloadExternalUI(context.Background(), false))
		require.EqualValues(t, 0, requests.Load())

		content, err := os.ReadFile(filepath.Join(output, "index.html"))
		require.NoError(t, err)
		require.Equal(t, "from-backup", string(content))
	})

	t.Run("unrelated files are never removed", func(t *testing.T) {
		for _, withBackup := range []bool{false, true} {
			requests.Store(0)
			root := t.TempDir()
			output := filepath.Join(root, "ui")
			userFile := filepath.Join(output, "important.txt")
			require.NoError(t, os.MkdirAll(output, 0o755))
			require.NoError(t, os.WriteFile(userFile, []byte("user data"), 0o644))
			if withBackup {
				backup := filepath.Join(root, ".external-ui-backup-00000000000000001000-000001-a")
				require.NoError(t, os.MkdirAll(backup, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(backup, "index.html"), []byte("from-backup"), 0o644))
			}

			server := newTestServer(output)
			require.ErrorContains(t, server.checkAndDownloadExternalUI(context.Background(), true), "refusing to replace")
			require.Error(t, server.installExternalUI(bytes.NewReader(archive)))
			require.EqualValues(t, 0, requests.Load())
			content, err := os.ReadFile(userFile)
			require.NoError(t, err)
			require.Equal(t, "user data", string(content))
		}
	})

	t.Run("valid primary skips download when update is false", func(t *testing.T) {
		requests.Store(0)
		root := t.TempDir()
		output := filepath.Join(root, "ui")
		require.NoError(t, os.MkdirAll(output, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(output, "index.html"), []byte("valid"), 0o644))

		server := newTestServer(output)
		require.NoError(t, server.checkAndDownloadExternalUI(context.Background(), false))
		require.EqualValues(t, 0, requests.Load())
	})
}

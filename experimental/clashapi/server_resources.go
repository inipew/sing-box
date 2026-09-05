package clashapi

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/filemanager"
)

const (
	maxExternalUIDownloadSize = 32 * 1024 * 1024
	maxExternalUIExtractSize  = 128 * 1024 * 1024
)

var externalUIBackupSeq atomic.Uint64

func (s *Server) checkAndDownloadExternalUI(ctx context.Context, update bool) error {
	s.externalUIAccess.Lock()
	defer s.externalUIAccess.Unlock()
	if s.externalUI == "" {
		return nil
	}
	if err := s.recoverExternalUI(ctx); err != nil {
		if s.logger != nil {
			s.logger.Error("recover external UI error: ", err)
		}
		return err
	}
	valid := s.isValidExternalUIDir(ctx, s.externalUI)
	if valid && s.lastUpdated.IsZero() {
		info, err := filemanager.Stat(ctx, s.externalUI)
		if err != nil {
			return E.Cause(err, "stat external UI directory")
		}
		s.lastUpdated = info.ModTime()
	}
	if !valid || update {
		if !valid && s.lastEtag != "" {
			s.lastEtag = ""
		}
		err := s.downloadExternalUI(ctx)
		if err != nil {
			if s.logger != nil {
				s.logger.Error("download external UI error: ", err)
			}
			return err
		}
	}
	return nil
}

func (s *Server) downloadExternalUI(ctx context.Context) error {
	var downloadURL string
	if s.externalUIDownloadURL != "" {
		downloadURL = s.externalUIDownloadURL
	} else {
		downloadURL = "https://github.com/MetaCubeX/Yacd-meta/archive/gh-pages.zip"
	}
	transport, err := s.resolveExternalUITransport()
	if err != nil {
		return E.Cause(err, "create external UI http client")
	}
	httpClient := &http.Client{Transport: transport}
	defer httpClient.CloseIdleConnections()
	s.logger.Info("downloading external UI")
	request, err := http.NewRequest("GET", downloadURL, nil)
	if err != nil {
		return err
	}
	if s.lastEtag != "" {
		request.Header.Set("If-None-Match", s.lastEtag)
	}
	response, err := httpClient.Do(request.WithContext(ctx))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusNotModified:
		s.lastUpdated = time.Now()
		if err = os.Chtimes(filemanager.BasePath(s.ctx, s.externalUI), s.lastUpdated, s.lastUpdated); err != nil {
			s.logger.Warn("update external UI timestamp: ", err)
		}
		if s.cacheFile != nil {
			if savedExternalUI := s.cacheFile.LoadExternalUI("ExternalUI"); savedExternalUI != nil {
				savedExternalUI.LastUpdated = s.lastUpdated
				err = s.cacheFile.SaveExternalUI("ExternalUI", savedExternalUI)
				if err != nil {
					s.logger.Error("save external UI updated time: ", err)
					return nil
				}
			}
		}
		s.logger.Info("update external UI: not modified")
		return nil
	default:
		return E.New("download external UI failed: ", response.Status)
	}
	err = s.installExternalUI(response.Body)
	if err != nil {
		return err
	}
	eTagHeader := response.Header.Get("Etag")
	if eTagHeader != "" {
		s.lastEtag = eTagHeader
	}
	s.lastUpdated = time.Now()
	if s.cacheFile != nil {
		err = s.cacheFile.SaveExternalUI("ExternalUI", &adapter.SavedBinary{
			LastEtag:    s.lastEtag,
			LastUpdated: s.lastUpdated,
		})
		if err != nil {
			s.logger.Error("save external UI cache file: ", err)
		}
	}
	s.logger.Info("updated external UI")
	return nil
}

func (s *Server) installExternalUI(body io.Reader) error {
	if err := s.checkExternalUIReplaceable(s.ctx); err != nil {
		return err
	}
	parentDirectory := filepath.Dir(s.externalUI)
	if err := filemanager.MkdirAll(s.ctx, parentDirectory, 0o755); err != nil {
		return E.Cause(err, "create external UI parent directory")
	}
	s.cleanupExternalUIDirs(s.ctx, parentDirectory, false)
	resolvedParent := filemanager.BasePath(s.ctx, parentDirectory)
	stagingDirectory, err := os.MkdirTemp(resolvedParent, ".external-ui-update-")
	if err != nil {
		return E.Cause(err, "create external UI staging directory")
	}
	defer filemanager.RemoveAll(s.ctx, stagingDirectory)
	if err = s.downloadZIP(body, stagingDirectory); err != nil {
		return err
	}
	if !s.isValidExternalUIDir(s.ctx, stagingDirectory) {
		return E.New("external UI archive is missing readable index.html")
	}

	// Best-effort ordering across restarts using wall-clock nanoseconds + process-monotonic sequence.
	backupPrefix := fmt.Sprintf(".external-ui-backup-%020d-%06d-", time.Now().UnixNano(), externalUIBackupSeq.Add(1))
	backupDirectory, err := os.MkdirTemp(resolvedParent, backupPrefix)
	if err != nil {
		return E.Cause(err, "reserve external UI backup path")
	}
	if err = filemanager.Remove(s.ctx, backupDirectory); err != nil {
		return E.Cause(err, "prepare external UI backup path")
	}
	hasPrevious := false
	if s.isValidExternalUIDir(s.ctx, s.externalUI) {
		if err = filemanager.Rename(s.ctx, s.externalUI, backupDirectory); err != nil {
			return E.Cause(err, "backup external UI directory")
		}
		hasPrevious = true
	} else if _, statErr := filemanager.Stat(s.ctx, s.externalUI); statErr == nil {
		// Non-recursive on purpose: only an empty directory may be removed.
		if err = filemanager.Remove(s.ctx, s.externalUI); err != nil {
			return E.Cause(err, "remove empty external UI directory")
		}
	} else if !os.IsNotExist(statErr) {
		return E.Cause(statErr, "stat external UI directory")
	}
	if err = filemanager.Rename(s.ctx, stagingDirectory, s.externalUI); err != nil {
		if hasPrevious {
			if rollbackErr := filemanager.Rename(s.ctx, backupDirectory, s.externalUI); rollbackErr != nil {
				return E.Errors(E.Cause(err, "install external UI directory"), E.Cause(rollbackErr, "restore previous external UI directory"))
			}
		}
		return E.Cause(err, "install external UI directory")
	}
	if hasPrevious {
		if err = filemanager.RemoveAll(s.ctx, backupDirectory); err != nil {
			s.logger.Warn("remove previous external UI directory: ", err)
		}
	}
	s.cleanupExternalUIDirs(s.ctx, parentDirectory, true)
	return nil
}

func (s *Server) isValidExternalUIDir(ctx context.Context, dir string) bool {
	indexPath := filepath.Join(dir, "index.html")
	info, err := filemanager.Stat(ctx, indexPath)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	indexFile, err := filemanager.Open(ctx, indexPath)
	if err != nil {
		return false
	}
	_ = indexFile.Close()
	return true
}

// checkExternalUIReplaceable refuses to replace a non-empty path that is not an external UI,
// since it may be a misconfigured path that contains unrelated user files.
func (s *Server) checkExternalUIReplaceable(ctx context.Context) error {
	if s.isValidExternalUIDir(ctx, s.externalUI) {
		return nil
	}
	info, err := filemanager.Stat(ctx, s.externalUI)
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return E.Cause(err, "stat external UI directory")
	}
	if !info.IsDir() {
		return E.New("external UI path is not a directory: ", s.externalUI)
	}
	entries, err := filemanager.ReadDir(ctx, s.externalUI)
	if err != nil {
		return E.Cause(err, "read external UI directory")
	}
	if len(entries) > 0 {
		return E.New("external UI directory is not empty and has no readable index.html, refusing to replace it: ", s.externalUI)
	}
	return nil
}

func (s *Server) recoverExternalUI(ctx context.Context) error {
	parentDirectory := filepath.Dir(s.externalUI)
	if s.isValidExternalUIDir(ctx, s.externalUI) {
		s.cleanupExternalUIDirs(ctx, parentDirectory, true)
		return nil
	}

	if err := s.checkExternalUIReplaceable(ctx); err != nil {
		return err
	}
	_, statErr := filemanager.Stat(ctx, s.externalUI)
	if statErr != nil && !os.IsNotExist(statErr) {
		return E.Cause(statErr, "stat external UI directory")
	}

	parentEntries, readParentErr := filemanager.ReadDir(ctx, parentDirectory)
	if readParentErr != nil {
		if os.IsNotExist(readParentErr) {
			return nil
		}
		return E.Cause(readParentErr, "read external UI parent directory")
	}

	var (
		latestBackupName string
		latestBackupPath string
	)
	for _, entry := range parentEntries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), ".external-ui-backup-") {
			continue
		}
		candidatePath := filepath.Join(parentDirectory, entry.Name())
		if !s.isValidExternalUIDir(ctx, candidatePath) {
			continue
		}
		if latestBackupPath == "" || entry.Name() > latestBackupName {
			latestBackupName = entry.Name()
			latestBackupPath = candidatePath
		}
	}

	if latestBackupPath == "" {
		s.cleanupExternalUIDirs(ctx, parentDirectory, false)
		return nil
	}

	if statErr == nil {
		if removeErr := filemanager.Remove(ctx, s.externalUI); removeErr != nil {
			return E.Cause(removeErr, "remove empty external UI directory before recovery")
		}
	}
	if renameErr := filemanager.Rename(ctx, latestBackupPath, s.externalUI); renameErr != nil {
		return E.Cause(renameErr, "recover external UI from backup")
	}
	if s.logger != nil {
		s.logger.Info("recovered external UI from backup")
	}
	s.cleanupExternalUIDirs(ctx, parentDirectory, true)
	return nil
}

func (s *Server) cleanupExternalUIDirs(ctx context.Context, parentDirectory string, includeBackups bool) {
	entries, err := filemanager.ReadDir(ctx, parentDirectory)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		isUpdate := strings.HasPrefix(name, ".external-ui-update-")
		isBackup := includeBackups && strings.HasPrefix(name, ".external-ui-backup-")
		if isUpdate || isBackup {
			stalePath := filepath.Join(parentDirectory, name)
			if removeErr := filemanager.RemoveAll(ctx, stalePath); removeErr != nil && s.logger != nil {
				s.logger.Warn("remove stale external UI directory: ", removeErr)
			}
		}
	}
}

func (s *Server) resolveExternalUITransport() (adapter.HTTPTransport, error) {
	httpClientManager := service.FromContext[adapter.HTTPClientManager](s.ctx)
	contextLogger := s.logger.(log.ContextLogger)
	if s.externalUIHTTPClient != nil && !s.externalUIHTTPClient.IsEmpty() {
		if s.externalUIDownloadDetour != "" { //nolint:staticcheck
			return nil, E.New("external_ui_http_client is conflict with deprecated external_ui_download_detour field")
		}
		return httpClientManager.ResolveTransport(s.ctx, contextLogger, *s.externalUIHTTPClient)
	}
	if s.externalUIDownloadDetour != "" { //nolint:staticcheck
		return httpClientManager.ResolveTransport(s.ctx, contextLogger, option.HTTPClientOptions{
			DialerOptions: option.DialerOptions{
				Detour: option.OutboundReference{Tag: s.externalUIDownloadDetour}, //nolint:staticcheck
			},
			DisableEmptyDirectCheck: true,
		})
	}
	defaultTransport := httpClientManager.DefaultTransport()
	if defaultTransport == nil {
		return nil, E.New("default http client transport is not initialized")
	}
	return defaultTransport, nil
}

func (s *Server) downloadZIP(body io.Reader, output string) error {
	tempFile, err := filemanager.CreateTemp(s.ctx, "external-ui.zip")
	if err != nil {
		return err
	}
	defer filemanager.Remove(s.ctx, tempFile.Name())
	written, err := io.Copy(tempFile, io.LimitReader(body, maxExternalUIDownloadSize+1))
	closeErr := tempFile.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if written > maxExternalUIDownloadSize {
		return E.New("external UI archive exceeds maximum size")
	}
	reader, err := zip.OpenReader(tempFile.Name())
	if err != nil {
		return err
	}
	defer reader.Close()
	trimDir := zipIsInSingleDirectory(reader.File)
	var extractedSize uint64
	for _, file := range reader.File {
		if file.FileInfo().IsDir() {
			continue
		}
		if file.FileInfo().Mode()&os.ModeSymlink != 0 {
			return E.New("external UI archive contains symlink: ", file.Name)
		}
		if file.UncompressedSize64 > maxExternalUIExtractSize-extractedSize {
			return E.New("external UI archive exceeds maximum extracted size")
		}
		extractedSize += file.UncompressedSize64
		pathElements := strings.Split(file.Name, "/")
		if trimDir {
			pathElements = pathElements[1:]
		}
		if len(pathElements) == 0 {
			return E.New("external UI archive contains empty path")
		}
		relativePath := filepath.Join(pathElements...)
		if !filepath.IsLocal(relativePath) || relativePath == "." {
			return E.New("invalid external UI archive entry: ", file.Name)
		}
		savePath := filepath.Join(output, relativePath)
		err = filemanager.MkdirAll(s.ctx, filepath.Dir(savePath), 0o755)
		if err != nil {
			return err
		}
		err = downloadZIPEntry(s.ctx, file, savePath)
		if err != nil {
			return err
		}
	}
	return nil
}

func downloadZIPEntry(ctx context.Context, zipFile *zip.File, savePath string) error {
	saveFile, err := filemanager.Create(ctx, savePath)
	if err != nil {
		return err
	}
	defer saveFile.Close()
	reader, err := zipFile.Open()
	if err != nil {
		return err
	}
	defer reader.Close()
	return common.Error(io.Copy(saveFile, reader))
}

func zipIsInSingleDirectory(files []*zip.File) bool {
	var singleDirectory string
	for _, file := range files {
		if file.FileInfo().IsDir() {
			continue
		}
		pathElements := strings.Split(file.Name, "/")
		if len(pathElements) < 2 {
			return false
		}
		if singleDirectory == "" {
			singleDirectory = pathElements[0]
		} else if singleDirectory != pathElements[0] {
			return false
		}
	}
	return singleDirectory != ""
}

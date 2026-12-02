package api

import (
	"context"
	"os"
	"path/filepath"

	"github.com/pixia1234/super-clipboard/backend/internal/storage"
)

// All file creation/publication and deletion use the same path key. A stale
// victim or directory snapshot never grants permission to unlink a file.
func (a *App) removeUnreferencedFile(path string) error {
	if path == "" {
		return nil
	}
	unlock, err := a.uploadLocks.acquire(context.Background(), pathKey(path), true, false, nil)
	if err != nil {
		return err
	}
	defer unlock()
	return a.removeUnreferencedFileLocked(path)
}

func (a *App) removeUnreferencedFileLocked(path string) error {
	referenced, err := a.Repo.IsFileReferenced(path)
	if err != nil {
		return err
	}
	if referenced {
		return nil
	}
	return storage.RemoveUploadFile(path)
}

// Legacy directories are traversed by individual file, never RemoveAll:
// imported databases may reference a file even under an old temporary name.
func (a *App) sweepLegacyUploadFiles(root string) {
	var dirs []string
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if entry.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		if err := a.removeUnreferencedFile(path); err != nil {
			a.logger.Printf("WARN:    unable to remove legacy upload file %s: %v", path, err)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = a.removeUnreferencedFile(dirs[i])
	}
}

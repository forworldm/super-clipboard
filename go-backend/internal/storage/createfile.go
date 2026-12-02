package storage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const FileCreateAttempts = 64

var ErrFileCollision = errors.New("unable to allocate a unique storage name")
var ErrStorageNameTooLong = errors.New("storage filename exceeds 255 bytes")

// CreateUploadFile is exclusive creation, unlike the legacy resize helper.
func CreateUploadFile(path string, size int64) error {
	if size < 0 {
		return errors.New("invalid file size")
	}
	return createNewFile(path, func(f *os.File) error {
		return f.Truncate(size)
	})
}

func CreateDataFile(path string, data []byte) error {
	return createNewFile(path, func(f *os.File) error {
		n, err := f.Write(data)
		if err == nil && n != len(data) {
			return io.ErrShortWrite
		}
		return err
	})
}

func createNewFile(path string, write func(*os.File) error) (err error) {
	if path == "" {
		return errors.New("storage path is required")
	}
	if len(filepath.Base(path)) > 255 {
		return ErrStorageNameTooLong
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("unable to create storage file: %w", err)
	}
	// Only this successful O_EXCL grants cleanup rights. EEXIST never gets here.
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(path)
		}
	}()
	if err = write(f); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return syncStorageDirectory(filepath.Dir(path))
}

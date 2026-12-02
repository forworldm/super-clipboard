// Package storage is the Go port of backend/storage.py.
package storage

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/pixia1234/super-clipboard/backend/internal/apperr"
	"github.com/pixia1234/super-clipboard/backend/internal/models"
)

// extensionByMime reproduces the subset of Python's mimetypes.guess_extension
// that matters for browser uploads.
var extensionByMime = map[string]string{
	"application/json":            ".json",
	"application/octet-stream":    ".bin",
	"application/pdf":             ".pdf",
	"application/zip":             ".zip",
	"application/gzip":            ".gz",
	"application/x-tar":           ".tar",
	"application/x-7z-compressed": ".7z",
	"application/x-sh":            ".sh",
	"application/javascript":      ".js",
	"application/xml":             ".xml",
	"application/vnd.ms-excel":    ".xls",
	"application/msword":          ".doc",
	"image/png":                   ".png",
	"image/jpeg":                  ".jpg",
	"image/gif":                   ".gif",
	"image/webp":                  ".webp",
	"image/svg+xml":               ".svg",
	"image/bmp":                   ".bmp",
	"image/x-icon":                ".ico",
	"text/plain":                  ".txt",
	"text/html":                   ".html",
	"text/css":                    ".css",
	"text/csv":                    ".csv",
	"text/markdown":               ".md",
	"video/mp4":                   ".mp4",
	"video/webm":                  ".webm",
	"audio/mpeg":                  ".mp3",
	"audio/wav":                   ".wav",
	"audio/ogg":                   ".ogg",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   ".docx",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         ".xlsx",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": ".pptx",
}

// GuessExtension mirrors `mimetypes.guess_extension(mime) or ""`.
func GuessExtension(mime string) string {
	if ext, ok := extensionByMime[strings.ToLower(strings.TrimSpace(mime))]; ok {
		return ext
	}
	return ""
}

// ParseDataURL mirrors `_parse_data_url`: it returns the declared mime type and
// the decoded payload, raising ValueError equivalents on malformed input.
func ParseDataURL(dataURL string) (string, []byte, error) {
	if !strings.HasPrefix(dataURL, "data:") {
		return "", nil, &apperr.ValueError{Message: "无效的文件数据 URL"}
	}
	idx := strings.Index(dataURL, ",")
	if idx < 0 {
		return "", nil, &apperr.ValueError{Message: "无效的文件数据 URL"}
	}
	header := dataURL[:idx]
	encoded := dataURL[idx+1:]

	mime := header
	if semicolon := strings.Index(mime, ";"); semicolon >= 0 {
		mime = mime[:semicolon]
	}
	mime = strings.TrimSpace(mime[len("data:"):])
	if mime == "" {
		mime = "application/octet-stream"
	}

	payload, err := decodeBase64Loose(encoded)
	if err != nil {
		return "", nil, &apperr.ValueError{Message: "文件数据解码失败"}
	}
	return mime, payload, nil
}

// decodeBase64Loose reproduces Python's `base64.b64decode` default behaviour:
// characters outside the alphabet are discarded before decoding and missing
// padding is tolerated.
func decodeBase64Loose(encoded string) ([]byte, error) {
	cleaned := make([]byte, 0, len(encoded))
	for i := 0; i < len(encoded); i++ {
		c := encoded[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '=' {
			cleaned = append(cleaned, c)
		}
	}
	if data, err := base64.StdEncoding.DecodeString(string(cleaned)); err == nil {
		return data, nil
	}
	if data, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(string(cleaned), "=")); err == nil {
		return data, nil
	}
	if data, err := base64.URLEncoding.DecodeString(string(cleaned)); err == nil {
		return data, nil
	}
	return nil, fmt.Errorf("invalid base64 payload")
}

// StoreDataURL mirrors `store_data_url`: it decodes the data URL, writes it into
// dir and returns the StoredFile metadata persisted alongside the clip.
func StoreDataURL(dir string, filename string, dataURL string) (*models.StoredFile, error) {
	stored, release, err := StoreDataURLGuarded(dir, filename, dataURL, func(string) (func(), error) {
		return func() {}, nil
	})
	if release != nil {
		release()
	}
	return stored, err
}

// StoreDataURLGuarded keeps the chosen path locked through DB publication.
// acquire only coordinates file identity; storage has no database dependency.
// The caller must release the returned guard on every path.
func StoreDataURLGuarded(dir, filename, dataURL string, acquire func(string) (func(), error)) (*models.StoredFile, func(), error) {
	mime, data, err := ParseDataURL(dataURL)
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(filename) == "" {
		filename = "uploaded"
	}
	for attempt := 0; attempt < FileCreateAttempts; attempt++ {
		_, path := FinalStoragePathAt(dir, filename, mime, time.Now().UTC().Add(time.Duration(attempt)*time.Microsecond))
		release, err := acquire(path)
		if err != nil {
			return nil, nil, err
		}
		err = CreateDataFile(path, data)
		if err == nil {
			return &models.StoredFile{Name: filename, Size: int64(len(data)), Mime: mime, Path: path}, release, nil
		}
		release()
		if !errors.Is(err, os.ErrExist) {
			return nil, nil, err
		}
	}
	return nil, nil, ErrFileCollision
}

package repository

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/pixia1234/super-clipboard/backend/internal/apperr"
	"github.com/pixia1234/super-clipboard/backend/internal/models"
)

// CreateOrGetUploadSessionWithQuota publishes a reservation and its owner in
// one short transaction. Disk probes must already have happened outside r.mu.
// Expired keys are returned to the API for coordinated cleanup, never hidden.
func (r *ClipRepository) CreateOrGetUploadSessionWithQuota(params CreateUploadSessionParams, quotaLimit int64, sessionLimit int, diskErr error) (*UploadSession, bool, error) {
	fresh, err := r.normalizeUploadParams(params)
	if err != nil {
		return nil, false, err
	}
	if params.ID != "" {
		fresh.ID = params.ID
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	tx, err := r.db.Begin()
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback() //nolint:errcheck
	if fresh.RequestID != "" {
		existing, err := scanUploadSession(tx.QueryRow("SELECT "+uploadColumns+" FROM upload_sessions WHERE environment_id = ? AND request_id = ?", fresh.EnvironmentID, fresh.RequestID).Scan)
		if err == nil {
			if !existing.AcceptsReplay(nowUnix()) {
				return nil, false, &SessionUnavailableError{Session: existing}
			}
			return existing, false, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, false, err
		}
	}
	if sessionLimit > 0 {
		var holding int64
		if err := tx.QueryRow("SELECT COUNT(*) FROM upload_sessions WHERE " + reservationsHeldPredicate).Scan(&holding); err != nil {
			return nil, false, err
		}
		if holding >= int64(sessionLimit) {
			return nil, false, &apperr.StorageError{Code: apperr.StorageCodeSessionLimit, Active: holding, Limit: int64(sessionLimit), Message: fmt.Sprintf("活动上传会话数已达上限：%d / %d，请完成或取消进行中的上传后重试", holding, sessionLimit)}
		}
	}
	if err := r.reserveUploadQuotaTx(tx, fresh.FileSize, quotaLimit); err != nil {
		return nil, false, err
	}
	if diskErr != nil {
		return nil, false, diskErr
	}
	if _, err := tx.Exec(`INSERT INTO upload_sessions (`+uploadColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, 0, ?, ?, ?, ?)`,
		fresh.ID, fresh.Filename, fresh.FileSize, fresh.MimeType, fresh.ChunkSize, fresh.TotalChunks,
		fresh.Status, fresh.EnvironmentID, fresh.CreatedAt, fresh.UpdatedAt, fresh.ExpiresAt,
		nullIfEmpty(fresh.StagedPath), nullIfEmpty(fresh.RequestID), nullInt64Zero(fresh.ClipExpiresAt),
		nullIntPtr(fresh.ClipMaxDownloads), nullStringPtr(fresh.ClipAccessCode), nullStringPtr(fresh.ClipAccessToken)); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return fresh, true, nil
}

func (r *ClipRepository) reserveUploadQuotaTx(tx *sql.Tx, size, limit int64) error {
	if size < 0 || limit < 0 {
		return errors.New("invalid upload quota reservation")
	}
	// Subtraction avoids integer overflow in reserved_bytes + size.
	res, err := tx.Exec(`UPDATE upload_quota SET reserved_bytes = reserved_bytes + ?, updated_at = ?
		WHERE id = 1 AND reserved_bytes >= 0 AND reserved_bytes <= 9223372036854775807 - ?
		AND (? = 0 OR reserved_bytes <= ? - ?)`, size, nowUnix(), size, limit, limit, size)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 1 {
		return nil
	}
	var used int64
	if err := tx.QueryRow("SELECT reserved_bytes FROM upload_quota WHERE id = 1").Scan(&used); err != nil {
		return err
	}
	return &apperr.StorageError{Code: apperr.StorageCodeQuota, Requested: size, Used: used, Limit: limit, Message: fmt.Sprintf("上传配额不足：已预留 %d 字节，再预留 %d 字节将超出总量配额 %d 字节", used, size, limit)}
}

// PrepareChunkWrite invalidates the old receipt DURABLY before any byte is
// overwritten. FULL SQLite synchronous mode is part of this ordering protocol.
// The caller must hold the upload's shared lifecycle and exclusive chunk lock.
func (r *ClipRepository) PrepareChunkWrite(uploadID string, index int, size int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	s, err := scanUploadSession(tx.QueryRow("SELECT "+uploadColumns+" FROM upload_sessions WHERE id = ?", uploadID).Scan)
	if err != nil {
		return err
	}
	if s.Status != UploadStatusActive {
		return ErrUploadAlreadyCompleted
	}
	if s.IsExpired(nowUnix()) {
		return &SessionExpiredError{Session: s}
	}
	want, ok := s.ExpectedChunkSize(index)
	if !ok {
		return ErrChunkIndexOutOfRange
	}
	if want != size {
		return &ChunkSizeMismatchError{Index: index, Got: size, Want: want}
	}
	if err := checkUploadFileWritable(tx, s.ID, s.StagedPath); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM upload_chunks WHERE upload_id = ? AND chunk_index = ?", uploadID, index); err != nil {
		return err
	}
	return tx.Commit()
}

var ErrUploadFileOwned = errors.New("upload file is already owned by a clip")
var ErrUploadFileShared = errors.New("upload file is referenced by another upload")

type uploadFileQuerier interface {
	QueryRow(string, ...interface{}) *sql.Row
}

// CheckUploadFileWritable must be called under the application's path guard.
// O_EXCL protects new files, but upgraded databases may contain shared paths.
func (r *ClipRepository) CheckUploadFileWritable(uploadID, path string) error {
	return checkUploadFileWritable(r.db, uploadID, path)
}

func checkUploadFileWritable(q uploadFileQuerier, uploadID, path string) error {
	if path == "" {
		return nil // Legacy repository-only sessions may have no container.
	}
	var clipOwner, otherUpload bool
	if err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM clips WHERE file_path = ?),
		EXISTS(SELECT 1 FROM upload_sessions WHERE staged_path = ? AND id <> ?)`,
		path, path, uploadID).Scan(&clipOwner, &otherUpload); err != nil {
		return err
	}
	if clipOwner {
		return ErrUploadFileOwned
	}
	if otherUpload {
		return ErrUploadFileShared
	}
	return nil
}

// CompleteUploadWithClip atomically transfers ownership and quota. No caller
// can observe a committed clip without its completed idempotency record.
func (r *ClipRepository) CompleteUploadWithClip(uploadID string) (*models.Clip, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	s, err := scanUploadSession(tx.QueryRow("SELECT "+uploadColumns+" FROM upload_sessions WHERE id = ?", uploadID).Scan)
	if err != nil {
		return nil, err
	}
	if s.Status != UploadStatusCompleting {
		return nil, &SessionUnavailableError{Session: s}
	}
	if s.IsExpired(nowUnix()) {
		return nil, &SessionExpiredError{Session: s}
	}
	var received int
	if err := tx.QueryRow("SELECT COUNT(*) FROM upload_chunks WHERE upload_id = ?", s.ID).Scan(&received); err != nil {
		return nil, err
	}
	if received != s.TotalChunks {
		return nil, &MissingChunksError{}
	}
	if err := checkUploadFileWritable(tx, s.ID, s.StagedPath); err != nil {
		return nil, err
	}
	if s.ClipAccessToken != nil && *s.ClipAccessToken != "" {
		var owner string
		var expiry int64
		err := tx.QueryRow("SELECT owner_id, expires_at FROM tokens WHERE token = ?", *s.ClipAccessToken).Scan(&owner, &expiry)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, apperr.NewValueErrorCode(apperr.CodeTokenNotRegistered, "持久 Token 未注册，请重新保存")
		}
		if err != nil {
			return nil, err
		}
		if owner != s.EnvironmentID {
			return nil, apperr.NewValueErrorCode(apperr.CodeTokenOccupied, "持久 Token 已被其他设备占用，请稍后重试")
		}
		if expiry <= nowUnix() {
			return nil, apperr.NewValueErrorCode(apperr.CodeTokenExpired, "持久 Token 已过期，请重新生成")
		}
	}
	clip, err := r.createClipTx(tx, CreateClipParams{
		ClipType: models.ClipTypeFile, ExpiresAtMs: s.ClipExpiresAt, MaxDownloads: s.ClipMaxDownloads,
		AccessCode: s.ClipAccessCode, AccessToken: s.ClipAccessToken, EnvironmentID: s.EnvironmentID,
		StoredFile: &models.StoredFile{Name: s.Filename, Path: s.StagedPath, Size: s.FileSize, Mime: s.MimeType},
	})
	if err != nil {
		return nil, err
	}
	if err := r.finishUploadTx(tx, s, clip.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return clip, nil
}

func (r *ClipRepository) finishUploadTx(tx *sql.Tx, s *UploadSession, clipID string) error {
	now := nowUnix()
	res, err := tx.Exec(`UPDATE upload_sessions SET status = ?, clip_id = ?, updated_at = ?, expires_at = ? WHERE id = ? AND status = ?`,
		UploadStatusCompleted, clipID, now, completedExpiry(now, s.ExpiresAt, r.settings.EffectiveCompletedUploadTTL()), s.ID, s.Status)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return &SessionUnavailableError{Session: s}
	}

	_, err = r.releaseQuotaTx(tx, s.ID, s.FileSize)
	return err
}

// CountReceivedChunks avoids materializing indices for the opt-in summary
// response. SQLite still scans the covering index; benchmarks must precede a
// derived counter migration.
func (r *ClipRepository) CountReceivedChunks(uploadID string) (int, error) {
	var count int
	err := r.db.QueryRow("SELECT COUNT(*) FROM upload_chunks WHERE upload_id = ?", uploadID).Scan(&count)
	return count, err
}

// IsFileReferenced is one current snapshot of BOTH ownership tables. Callers
// must also hold their path coordinator across this check and unlink.
func (r *ClipRepository) IsFileReferenced(path string) (bool, error) {
	var referenced bool
	err := r.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM upload_sessions WHERE staged_path = ?)
		OR EXISTS(SELECT 1 FROM clips WHERE file_path = ?)`, path, path).Scan(&referenced)
	return referenced, err
}

func (r *ClipRepository) IsClipFile(path string) (bool, error) {
	var referenced bool
	err := r.db.QueryRow("SELECT EXISTS(SELECT 1 FROM clips WHERE file_path = ?)", path).Scan(&referenced)
	return referenced, err
}

// ChunkReceipt is the read-back for an uncertain receipt commit.
func (r *ClipRepository) ChunkReceipt(id string, index int) (size int64, exists bool, err error) {
	err = r.db.QueryRow("SELECT size FROM upload_chunks WHERE upload_id = ? AND chunk_index = ?", id, index).Scan(&size)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return size, err == nil, err
}

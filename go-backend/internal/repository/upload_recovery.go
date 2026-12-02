package repository

import (
	"os"

	"github.com/pixia1234/super-clipboard/backend/internal/models"
)

// recoverUploadSessions is startup-only, before serving requests or purging
// clips. In particular it also recognizes old ACTIVE rows whose clip committed
// before the old non-atomic completion marker. Ambiguous ownership is frozen.
func (r *ClipRepository) recoverUploadSessions() ([]StuckCompleting, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	rows, err := tx.Query("SELECT "+uploadColumns+" FROM upload_sessions WHERE status IN (?, ?)", UploadStatusActive, UploadStatusCompleting)
	if err != nil {
		return nil, err
	}
	var sessions []*UploadSession
	for rows.Next() {
		s, err := scanUploadSession(rows.Scan)
		if err != nil {
			rows.Close()
			return nil, err
		}
		sessions = append(sessions, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var recovered []StuckCompleting
	for _, s := range sessions {
		clips, err := tx.Query("SELECT "+clipColumns+" FROM clips WHERE file_path = ? LIMIT 2", s.StagedPath)
		if err != nil {
			return nil, err
		}
		var matches []*models.Clip
		for clips.Next() {
			clip, err := scanClip(clips.Scan)
			if err != nil {
				clips.Close()
				return nil, err
			}
			matches = append(matches, clip)
		}
		clips.Close()
		if err := clips.Err(); err != nil {
			return nil, err
		}
		var owners int
		if s.StagedPath != "" {
			if err := tx.QueryRow("SELECT COUNT(*) FROM upload_sessions WHERE staged_path = ?", s.StagedPath).Scan(&owners); err != nil {
				return nil, err
			}
		}
		if len(matches) == 0 && owners <= 1 {
			if s.Status == UploadStatusCompleting {
				if _, err := tx.Exec("UPDATE upload_sessions SET status = ?, updated_at = ? WHERE id = ?", UploadStatusActive, nowUnix(), s.ID); err != nil {
					return nil, err
				}
				recovered = append(recovered, StuckCompleting{UploadID: s.ID, StagedPath: s.StagedPath})
			}
			continue
		}
		result := StuckCompleting{UploadID: s.ID, StagedPath: s.StagedPath}
		if len(matches) == 1 && owners == 1 && r.matchesUploadClip(s, matches[0]) {
			if err := r.finishUploadTx(tx, s, matches[0].ID); err != nil {
				return nil, err
			}
			result.RecoveredClipID = matches[0].ID
		} else {
			// Quarantine every ambiguous owner, even without a published clip.
			// Receipts cannot identify whose bytes survived an old collision.
			// Clear them durably so later recovery cannot trust them after the
			// competing references have expired or been removed.
			if _, err := tx.Exec("UPDATE upload_sessions SET status = ?, updated_at = ? WHERE id = ?", UploadStatusCompleting, nowUnix(), s.ID); err != nil {
				return nil, err
			}
			if _, err := tx.Exec("DELETE FROM upload_chunks WHERE upload_id = ?", s.ID); err != nil {
				return nil, err
			}
			result.Conflict = true
		}
		recovered = append(recovered, result)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return recovered, nil
}

func (r *ClipRepository) matchesUploadClip(s *UploadSession, c *models.Clip) bool {
	return s.StagedPath != "" && c.Type == models.ClipTypeFile && c.StoredFile != nil &&
		c.StoredFile.Path == s.StagedPath && c.StoredFile.Size == s.FileSize &&
		c.StoredFile.Name == s.Filename && c.StoredFile.Mime == s.MimeType &&
		c.EnvironmentID == s.EnvironmentID && c.ExpiresAt.Unix() == s.ClipExpiresAt/1000 &&
		c.CreatedAt.Unix() >= s.CreatedAt && c.MaxDownloads == r.SanitizeMaxDownloads(s.ClipMaxDownloads) &&
		sameString(s.ClipAccessCode, c.AccessCode) && sameString(s.ClipAccessToken, c.AccessToken)
}

func sameString(a, b *string) bool {
	value := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	return value(a) == value(b)
}

// SetFileRemover installs application path coordination before serving. The
// repository continues to do all slow removal outside its database mutex.
func (r *ClipRepository) SetFileRemover(remove func(string) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removeFile = remove
}

func (r *ClipRepository) removeUnreferenced(path string) error {
	r.mu.Lock()
	remove := r.removeFile
	r.mu.Unlock()
	if remove != nil {
		return remove(path)
	}
	// Standalone repository callers have no concurrent file creators. Even
	// there, preserve legacy files shared with another clip or upload.
	referenced, err := r.IsFileReferenced(path)
	if err != nil || referenced {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

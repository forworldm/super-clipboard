package repository

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/pixia1234/super-clipboard/backend/internal/config"
)

// Count is intentionally measured against full indexed enumeration. It avoids
// allocation/encoding of indices, but is not advertised as constant-time SQL.
func BenchmarkUploadProgressQueries(b *testing.B) {
	for _, total := range []int{16, 256, 4096} {
		b.Run(fmt.Sprintf("chunks=%d", total), func(b *testing.B) {
			dir := b.TempDir()
			s := config.Defaults()
			s.DatabasePath = filepath.Join(dir, "progress.db")
			repo, err := NewClipRepository(s)
			if err != nil {
				b.Fatal(err)
			}
			defer repo.Close()
			session, err := repo.CreateUploadSession(atomicUploadParams("benchmark", int64(total*1024)))
			if err != nil {
				b.Fatal(err)
			}
			tx, err := repo.db.Begin()
			if err != nil {
				b.Fatal(err)
			}
			defer tx.Rollback()
			for i := 0; i < total; i++ {
				if _, err := tx.Exec("INSERT INTO upload_chunks (upload_id, chunk_index, size, received_at) VALUES (?, ?, 1024, ?)", session.ID, i, nowUnix()); err != nil {
					b.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				b.Fatal(err)
			}
			b.Run("full", func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					if _, err := repo.ListReceivedChunks(session.ID); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("summary-count", func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					if _, err := repo.CountReceivedChunks(session.ID); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}

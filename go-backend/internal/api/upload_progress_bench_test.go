package api

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/pixia1234/super-clipboard/backend/internal/schemas"
)

func BenchmarkUploadProgressEncoding(b *testing.B) {
	for _, total := range []int{16, 256, 4096} {
		indices := allChunkIndices(total)
		responses := map[string]interface{}{
			"full":    schemas.UploadChunkResponse{UploadID: "benchmark", Index: total - 1, ReceivedCount: total, TotalChunks: total, ReceivedChunks: indices, Complete: true},
			"summary": schemas.UploadChunkSummaryResponse{Progress: "summary", UploadID: "benchmark", Index: total - 1, ReceivedCount: total, TotalChunks: total, Complete: true},
		}
		for mode, response := range responses {
			b.Run(fmt.Sprintf("%s/chunks=%d", mode, total), func(b *testing.B) {
				encoded, err := json.Marshal(response)
				if err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				b.ReportMetric(float64(len(encoded)), "bytes/response")
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if _, err := json.Marshal(response); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

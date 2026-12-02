package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pixia1234/super-clipboard/backend/internal/apperr"
	"github.com/pixia1234/super-clipboard/backend/internal/repository"
	"github.com/pixia1234/super-clipboard/backend/internal/schemas"
	"github.com/pixia1234/super-clipboard/backend/internal/storage"
	"github.com/pixia1234/super-clipboard/backend/internal/utils"
)

// ---------------------------------------------------------------------------
// Chunked uploads: POST /api/uploads/init, PUT .../chunks/{index},
// GET /api/uploads/{id}, POST .../complete, DELETE /api/uploads/{id}.
//
// Protocol guarantees:
//   - uploadId / chunkSize / totalChunks are server-generated (init).
//   - ONE file per upload, pre-allocated by INIT at its FINAL path with
//     truncate(fileSize) (sparse: no bytes are consumed until written). Because
//     fileSize and chunkSize are known at init, every chunk's [start, end) byte
//     range is known too, so PUT writes its bytes directly into that range with
//     WriteAt and COMPLETE has nothing to merge -- no temp copy, no double disk
//     usage, no blocking assembly step.
//   - A receipt is invalidated before overwrite, then published only after
//     the new range is synced. A shared lifecycle lock plus an exclusive chunk
//     lock covers the protocol; COMPLETE and cleanup take lifecycle exclusively.
//   - Independent uploads and independent ranges do not share slow I/O locks.
// ---------------------------------------------------------------------------

func uploadIDFromRequest(r *http.Request) string {
	// Route registers {id}; be tolerant to {upload_id} naming too.
	if v := routeParam(r, "id"); v != "" {
		return v
	}
	return routeParam(r, "upload_id")
}

// expireUploadNow deletes an expired session (DB under short lock, file outside)
// under the caller's exclusive lifecycle guard.
func (a *App) expireUploadNow(session *repository.UploadSession) {
	if session == nil {
		return
	}
	aborted, err := a.Repo.AbortUploadSession(session.ID)
	if err != nil {
		// Already gone or completed-with-clip: nothing to do.
		return
	}
	// Historical split commits may still own a clip; recheck actual references.
	if aborted.StagedPath != "" && aborted.ClipID == "" {
		if err := a.removeUnreferencedFile(aborted.StagedPath); err != nil {
			a.logger.Printf("WARN:    unable to remove expired upload file: %v", err)
		}
	}
}

// loadUploadState reads no progress indices. Callers hold lifecycle protection;
// only exclusive callers may synchronously clean an expired session.
func (a *App) loadUploadState(w http.ResponseWriter, uploadID string) (*repository.UploadSession, bool, bool) {
	trimmed := strings.TrimSpace(uploadID)
	if trimmed == "" {
		writeError(w, newHTTPError(http.StatusNotFound, "上传会话不存在"))
		return nil, false, false
	}
	s, err := a.Repo.GetUploadSession(trimmed)
	if err != nil {
		writeError(w, err)
		return nil, false, false
	}
	if s == nil {
		writeError(w, newHTTPError(http.StatusNotFound, "上传会话不存在"))
		return nil, false, false
	}
	// Completed rows remain replayable until actually purged. Expiry only
	// closes the resume window of an unfinished upload.
	if !s.AcceptsReplay(time.Now().UTC().Unix()) {
		writeError(w, newHTTPError(http.StatusGone, "上传会话已过期，请重新上传"))
		return nil, false, true
	}
	return s, true, false
}

// ensureUploadStorage guarantees the session's byte container exists with the
// exact declared length under exclusive lifecycle ownership. Clear receipts
// before changing the container, and never rebuild a clip-owned path.
func (a *App) ensureUploadStorage(session *repository.UploadSession) (bool, error) {
	if session == nil || session.StagedPath == "" {
		return false, errors.New("upload session has no storage path")
	}
	unlock, err := a.uploadLocks.acquire(context.Background(), pathKey(session.StagedPath), true, false, nil)
	if err != nil {
		return false, err
	}
	defer unlock()
	if err := a.Repo.CheckUploadFileWritable(session.ID, session.StagedPath); err != nil {
		return false, err
	}
	size, exists, err := storage.VerifyFileSize(session.StagedPath)
	if err != nil {
		return false, err
	}
	if exists && size == session.FileSize {
		return false, nil
	}
	// Clearing after truncate would leave a crash window with stale receipts.
	if err := a.Repo.ClearChunkReceipts(session.ID); err != nil {
		return false, err
	}
	if exists {
		err = storage.ResetFile(session.StagedPath, session.FileSize)
	} else {
		err = storage.CreateUploadFile(session.StagedPath, session.FileSize)
	}
	return err == nil, err
}

// allChunkIndices returns [0, totalChunks) as a list (used when the whole upload
// has to be re-sent).
func allChunkIndices(total int) []int {
	if total <= 0 {
		return []int{}
	}
	out := make([]int, 0, total)
	for i := 0; i < total; i++ {
		out = append(out, i)
	}
	return out
}

func toMillis(unixSec int64) int64 { return unixSec * 1000 }

// verifyCaptcha mirrors the captcha gate in handleCreateClip. It performs the
// (network) verification call; callers invoke it BEFORE any storage is
// consumed by the request.
func (a *App) verifyCaptcha(w http.ResponseWriter, r *http.Request, token *string, provider *string) bool {
	if !a.Settings.CaptchaEnabled() {
		return true
	}
	if !a.Settings.HasCaptchaSecret() {
		writeError(w, newHTTPError(http.StatusInternalServerError, "验证码服务未正确配置"))
		return false
	}
	clientIP := utils.ExtractClientIP(r)
	// 避免代理导致的内网地址与浏览器求解 IP 不一致
	if utils.IsPrivateAddress(clientIP) {
		clientIP = ""
	}
	if err := utils.VerifyCaptchaToken(r.Context(), token, utils.CaptchaOptions{
		Provider:    a.Settings.CaptchaProvider,
		Secret:      a.Settings.CaptchaSecret,
		RemoteIP:    clientIP,
		Timeout:     time.Duration(a.Settings.CaptchaTimeoutSeconds * float64(time.Second)),
		BypassToken: a.Settings.CaptchaBypassToken,
		Client:      a.client,
	}); err != nil {
		writeError(w, err)
		return false
	}
	return true
}

// freeDiskSpace probes the free bytes of the volume holding path. Tests inject
// a deterministic probe through App.freeBytesFn; production uses statfs.
func (a *App) freeDiskSpace(path string) (int64, error) {
	if a.freeBytesFn != nil {
		return a.freeBytesFn(path)
	}
	return defaultFreeDiskBytes(path)
}

// preallocateUploadFile materialises the session's byte container at its final
// path and length. Tests replace App.preallocateUploadFn to exercise the failure
// path (row committed, container missing).
func (a *App) preallocateUploadFile(path string, size int64) error {
	if a.preallocateUploadFn != nil {
		return a.preallocateUploadFn(path, size)
	}
	return storage.CreateUploadFile(path, size)
}

// checkDiskWatermark renders a typed 507 when the storage volume dropped below
// MinFreeDiskBytes. It reports false once the response has been written.
func (a *App) checkDiskWatermark(w http.ResponseWriter) bool {
	minFree := a.Settings.EffectiveMinFreeDiskBytes()
	if minFree <= 0 {
		return true // watermark disabled
	}
	free, err := a.freeDiskSpace(a.Settings.FileStorageDir)
	if err != nil {
		// Unknown free space must not stop the service: the upload quota ledger
		// still bounds total consumption.
		a.logger.Printf("WARN:    unable to read free disk space: %v", err)
		return true
	}
	if err := repository.CheckDiskWatermark(free, minFree); err != nil {
		writeError(w, err)
		return false
	}
	return true
}

// POST /api/uploads/init
//
// Ordering matters: fast idempotent replay first (a retried init must not be
// blocked by the already-consumed captcha token), then captcha BEFORE any
// session/disk is created (unverified clients can never consume storage),
// then the global storage gates (session cap, quota reservation, disk
// watermark), then a race-safe insert keyed on (environment, requestId).
//
// The byte container is created here, at its final path: truncate(fileSize)
// fixes the total length while the file is already in place, so later PUTs write
// in-range and COMPLETE only has to insert the clip row.
func (a *App) handleInitUpload(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(r)
	if err != nil {
		writeError(w, err)
		return
	}
	req, validationError := schemas.ParseUploadInitRequest(body)
	if validationError != nil {
		writeError(w, validationError)
		return
	}
	if req.FileSize > a.Settings.MaxFileSizeBytes {
		writeError(w, newHTTPError(http.StatusBadRequest, "文件体积超过限制"))
		return
	}
	if req.FileSize < 0 {
		writeError(w, newHTTPError(http.StatusBadRequest, "文件大小无效"))
		return
	}

	initUnlock := func() {}
	if req.RequestID != "" {
		initUnlock, err = a.uploadLocks.acquire(r.Context(), "init:"+strings.TrimSpace(req.EnvironmentID)+"\x00"+strings.TrimSpace(req.RequestID), true, false, nil)
		if err != nil {
			return
		}
		defer initUnlock()
	}
	// Idempotent replay: an existing live session for (env, requestId) is
	// returned as-is (200 + its receivedChunks). Highly desired: network retry
	// of init never allocates a second file or leaks a session row.
	if req.RequestID != "" {
		existing, err := a.Repo.GetUploadSessionByRequestID(req.EnvironmentID, req.RequestID)
		if err != nil {
			writeError(w, err)
			return
		}
		if existing != nil {
			unlock, lockErr := a.uploadLocks.acquire(r.Context(), "session:"+existing.ID, true, false, nil)
			if lockErr != nil {
				return
			}
			defer unlock()
			existing, err = a.Repo.GetUploadSession(existing.ID)
			if err != nil {
				writeError(w, err)
				return
			}
			if existing == nil {
				writeError(w, newHTTPError(http.StatusConflict, "上传会话已更新，请重试"))
				return
			}
			// Ignore expires_at for a finished session: it is replayable until
			// its row is actually purged, so a retried init can never open a
			// second session (and a second clip) for the same requestId.
			if existing.AcceptsReplay(time.Now().UTC().Unix()) {
				unlock()
				initUnlock()
				a.writeUploadInit(w, existing, http.StatusOK)
				return
			}
			// Expired key: purge row AND file so a fresh session can reuse the
			// idempotency slot without orphaning old bytes.
			a.expireUploadNow(existing)
		}
	}

	// Clip-param business rules (format already enforced by ParseUploadInitRequest)
	// run before captcha/quota so a bad expiresAt never consumes storage.
	// Every upload becomes a clip, so they always apply; idempotent replays above
	// skip them so a live session is returned as-is.
	if !time.UnixMilli(req.ExpiresAt).UTC().After(time.Now().UTC()) {
		writeError(w, newHTTPError(http.StatusBadRequest, "过期时间必须晚于当前时间"))
		return
	}

	// Captcha gate: verified once, up-front, before a single byte can be stored.
	// Turnstile tokens are single-use & short-lived, so they belong at init.
	if !a.verifyCaptcha(w, r, req.CaptchaToken, req.CaptchaProvider) {
		return
	}

	// Clip business rules (token ownership, access-code uniqueness against
	// already-inserted clips) run after captcha and BEFORE quota reservation
	// so a doomed init never consumes storage. Concurrent inits with the same
	// unused code can still race at complete; that path rolls back.
	if req.AccessToken != nil && *req.AccessToken != "" {
		if err := a.ensureAccessTokenOwner(*req.AccessToken, req.EnvironmentID); err != nil {
			writeError(w, err)
			return
		}
	}
	if req.AccessCode != nil && *req.AccessCode != "" {
		existing, err := a.Repo.GetClipByCode(*req.AccessCode)
		if err != nil {
			writeError(w, err)
			return
		}
		if existing != nil {
			writeError(w, newHTTPError(http.StatusConflict, "直链码已存在，请刷新后再试"))
			return
		}
	}

	// Probe outside repository locks. The transaction preserves cap -> quota ->
	// watermark error priority and rechecks idempotency before all three gates.
	var diskErr error
	if min := a.Settings.EffectiveMinFreeDiskBytes(); min > 0 {
		free, probeErr := a.freeDiskSpace(a.Settings.FileStorageDir)
		if probeErr != nil {
			a.logger.Printf("WARN:    unable to read free disk space: %v", probeErr)
		} else {
			diskErr = repository.CheckDiskWatermark(free, min)
		}
	}
	id := uuid.NewString()
	unlock, err := a.uploadLocks.acquire(r.Context(), "session:"+id, true, false, nil)
	if err != nil {
		return
	}
	defer unlock()
	for attempt := 0; attempt < storage.FileCreateAttempts; attempt++ {
		_, path := storage.FinalStoragePathAt(a.Settings.FileStorageDir, req.Filename, req.MimeType, time.Now().UTC().Add(time.Duration(attempt)*time.Microsecond))
		pathUnlock, err := a.uploadLocks.acquire(r.Context(), pathKey(path), true, false, nil)
		if err != nil {
			return
		}
		session, created, err := a.Repo.CreateOrGetUploadSessionWithQuota(repository.CreateUploadSessionParams{
			ID: id, Filename: req.Filename, FileSize: req.FileSize, MimeType: req.MimeType,
			EnvironmentID: req.EnvironmentID, RequestID: req.RequestID, StagedPath: path,
			ChunkSize: a.Settings.EffectiveChunkSize(), TTLSeconds: a.Settings.EffectiveUploadTTL(),
			ClipExpiresAt: req.ExpiresAt, ClipMaxDownloads: req.MaxDownloads,
			ClipAccessCode: req.AccessCode, ClipAccessToken: req.AccessToken,
		}, a.Settings.EffectiveUploadQuota(), a.Settings.EffectiveMaxActiveUploadSessions(), diskErr)
		if err != nil {
			fresh, readErr := a.Repo.GetUploadSession(id)
			if readErr != nil {
				pathUnlock()
				writeError(w, readErr)
				return
			}
			if fresh != nil && fresh.StagedPath == path {
				session, created, err = fresh, true, nil
			}
		}
		if err != nil {
			pathUnlock()
			var unavailable *repository.SessionUnavailableError
			if errors.As(err, &unavailable) {
				writeError(w, newHTTPError(http.StatusConflict, "上一个上传会话仍在处理中，请稍后重试"))
			} else {
				writeError(w, err)
			}
			return
		}
		if !created {
			pathUnlock()
			// Also cover callers that published the normalized DB key after our
			// fast lookup. Wait for the winning initializer, not just its row.
			replayUnlock, lockErr := a.uploadLocks.acquire(r.Context(), "session:"+session.ID, true, false, nil)
			if lockErr != nil {
				return
			}
			defer replayUnlock()
			fresh, readErr := a.Repo.GetUploadSession(session.ID)
			if readErr != nil {
				writeError(w, readErr)
				return
			}
			if fresh == nil || !fresh.AcceptsReplay(time.Now().UTC().Unix()) {
				writeError(w, newHTTPError(http.StatusConflict, "上传会话已更新，请重试"))
				return
			}
			replayUnlock()
			unlock()
			initUnlock()
			a.writeUploadInit(w, fresh, http.StatusOK)
			return
		}
		createErr := a.preallocateUploadFile(path, session.FileSize)
		if createErr != nil {
			_, abortErr := a.Repo.AbortUploadSession(session.ID)
			pathUnlock()
			if abortErr != nil {
				a.logger.Printf("ERROR:    unable to roll back failed init %s: %v", session.ID, abortErr)
				writeError(w, abortErr)
				return
			}
			// Exclusive creation cleans up only files it actually created.
			// In particular EEXIST never grants cleanup or truncate rights.
			if errors.Is(createErr, os.ErrExist) {
				continue
			}
			a.logger.Printf("ERROR:    unable to pre-allocate upload file: %v", createErr)
			writeError(w, newHTTPError(http.StatusInternalServerError, "无法创建上传文件，请重试"))
			return
		}
		pathUnlock()
		unlock()
		initUnlock()
		a.writeUploadInit(w, session, http.StatusCreated)
		return
	}
	writeError(w, storage.ErrFileCollision)
}

func (a *App) writeUploadInit(w http.ResponseWriter, session *repository.UploadSession, status int) {
	received, err := a.Repo.ListReceivedChunks(session.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, status, schemas.UploadInitResponse{
		UploadID: session.ID, ChunkSize: session.ChunkSize, TotalChunks: session.TotalChunks,
		FileSize: session.FileSize, Filename: session.Filename, MimeType: session.MimeType,
		ExpiresAt: toMillis(session.ExpiresAt), Status: session.Status, ReceivedChunks: received,
	})
}

// PUT /api/uploads/{id}/chunks/{index} -- raw chunk bytes.
//
// The payload is written straight into its byte range of the pre-allocated file
// (offset = index * chunkSize, length = expected chunk size). Sizes are enforced
// twice: a Content-Length that disagrees with the range is refused before any
// IO, and a body that delivers a different length is refused while streaming.
// Only a fully written, fsynced range is recorded in the database.
func (a *App) handlePutChunk(w http.ResponseWriter, r *http.Request) {
	uploadID := strings.TrimSpace(uploadIDFromRequest(r))
	index, err := strconv.Atoi(strings.TrimSpace(routeParam(r, "index")))
	if uploadID == "" || err != nil || index < 0 {
		rejectChunkRequest(w, r, newHTTPError(http.StatusBadRequest, "分片序号无效"))
		return
	}
	progress := r.URL.Query().Get("progress")
	if progress != "" && progress != "full" && progress != "summary" {
		rejectChunkRequest(w, r, newHTTPError(http.StatusBadRequest, "进度模式无效"))
		return
	}
	idle, total, global, perUpload := a.Settings.EffectiveUploadLimits()
	leave, admitted := a.chunkAdmission.enter(uploadID, global, perUpload)
	if !admitted {
		rejectChunkRequest(w, r, &apperr.UploadLimitError{})
		return
	}
	defer leave()
	if r.Body == nil {
		rejectChunkRequest(w, r, newHTTPError(http.StatusBadRequest, "分片内容缺失"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(total)*time.Second)
	defer cancel()
	body, finishBody := startChunkBody(ctx, w, r.Body, time.Duration(idle)*time.Second, time.Duration(total)*time.Second)
	defer finishBody()

	// Rebuilds require exclusive lifecycle ownership. Never upgrade from a
	// shared permit: release, acquire exclusively, re-read, repair, then retry.
	var session *repository.UploadSession
	var release func()
	for {
		release, err = a.uploadLocks.acquire(ctx, "session:"+uploadID, false, false, cancel)
		if err != nil {
			a.writeChunkIOError(w, err)
			return
		}
		var ok bool
		session, ok, _ = a.loadUploadState(w, uploadID)
		if !ok {
			release()
			return
		}
		if session.Status != repository.UploadStatusActive {
			release()
			writeError(w, newHTTPError(http.StatusConflict, "上传已完成或正在完成"))
			return
		}
		if index >= session.TotalChunks || session.StagedPath == "" {
			release()
			writeError(w, newHTTPError(http.StatusBadRequest, "分片序号超出范围或上传缺少文件路径"))
			return
		}
		size, exists, statErr := storage.VerifyFileSize(session.StagedPath)
		if statErr != nil {
			release()
			writeError(w, statErr)
			return
		}
		if exists && size == session.FileSize {
			break
		}
		release()
		exclusive, lockErr := a.uploadLocks.acquire(ctx, "session:"+uploadID, true, false, nil)
		if lockErr != nil {
			a.writeChunkIOError(w, lockErr)
			return
		}
		fresh, ok, _ := a.loadUploadState(w, uploadID)
		if !ok {
			exclusive()
			return
		}
		if fresh.Status != repository.UploadStatusActive {
			exclusive()
			writeError(w, newHTTPError(http.StatusConflict, "上传已完成或正在完成"))
			return
		}
		_, repairErr := a.ensureUploadStorage(fresh)
		exclusive()
		if repairErr != nil {
			a.writeChunkIOError(w, repairErr)
			return
		}
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	expected, _ := session.ExpectedChunkSize(index)
	offset, _ := session.ChunkOffset(index)
	if r.ContentLength > expected {
		writeError(w, newHTTPError(http.StatusRequestEntityTooLarge, "分片体积超过限制"))
		return
	}
	if r.ContentLength >= 0 && r.ContentLength != expected {
		writeError(w, newHTTPError(http.StatusBadRequest, "分片大小不匹配，请重传该分片"))
		return
	}
	if !a.checkDiskWatermark(w) {
		return
	}
	chunkUnlock, err := a.uploadLocks.acquire(ctx, fmt.Sprintf("chunk:%s/%d", session.ID, index), true, false, nil)
	if err != nil {
		a.writeChunkIOError(w, err)
		return
	}
	defer func() {
		if chunkUnlock != nil {
			chunkUnlock()
		}
	}()
	pathUnlock, err := a.uploadLocks.acquire(ctx, pathKey(session.StagedPath), false, false, nil)
	if err != nil {
		a.writeChunkIOError(w, err)
		return
	}
	defer func() {
		if pathUnlock != nil {
			pathUnlock()
		}
	}()
	if err := ctx.Err(); err != nil {
		a.writeChunkIOError(w, err)
		return
	}
	if err := a.Repo.PrepareChunkWrite(session.ID, index, expected); err != nil {
		a.writeChunkIOError(w, err)
		return
	}
	writeChunk := a.writeChunkFn
	if writeChunk == nil {
		writeChunk = storage.WriteChunkRange
	}
	written, err := writeChunk(session.StagedPath, offset, expected, body)
	if err != nil {
		// A socket read timeout makes net/http cancel the connection context
		// as a side effect. Do not let that secondary cancellation rewrite the
		// real cause into 409; a locally interrupted read still maps to the
		// cancellation status.
		if ctx.Err() != nil && !body.TimedOut() {
			err = ctx.Err()
		}
		a.writeChunkIOError(w, err)
		return
	}
	if written != expected {
		writeError(w, newHTTPError(http.StatusBadRequest, fmt.Sprintf("分片大小不匹配：第 %d 块应为 %d 字节，实际收到 %d 字节，请重传该分片", index, expected, written)))
		return
	}
	if err := ctx.Err(); err != nil {
		a.writeChunkIOError(w, err)
		return
	}
	if err := a.Repo.MarkChunkReceived(session.ID, index, written); err != nil {
		// Bytes are synced. Resolve an uncertain commit, never blindly delete.
		size, exists, readErr := a.Repo.ChunkReceipt(session.ID, index)
		if readErr != nil {
			writeError(w, readErr)
			return
		}
		if !exists || size != expected {
			a.logger.Printf("ERROR:    unable to record chunk %s/%d: %v", session.ID, index, err)
			a.writeChunkIOError(w, err)
			return
		}
	}
	finishWrites := func() {
		pathUnlock()
		pathUnlock = nil
		chunkUnlock()
		chunkUnlock = nil
		release()
		release = nil
	}
	if progress == "summary" {
		count, err := a.Repo.CountReceivedChunks(session.ID)
		if err != nil {
			writeError(w, err)
			return
		}
		finishWrites()
		writeJSON(w, http.StatusOK, schemas.UploadChunkSummaryResponse{
			Progress: "summary", UploadID: session.ID, Index: index,
			ReceivedCount: count, TotalChunks: session.TotalChunks, Complete: count == session.TotalChunks,
		})
		return
	}
	updated, err := a.Repo.ListReceivedChunks(session.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	finishWrites()
	writeJSON(w, http.StatusOK, schemas.UploadChunkResponse{
		UploadID: session.ID, Index: index, ReceivedCount: len(updated),
		TotalChunks: session.TotalChunks, ReceivedChunks: updated, Complete: len(updated) == session.TotalChunks,
	})
}

func (a *App) writeChunkIOError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, storage.ErrChunkTooLarge):
		writeError(w, newHTTPError(http.StatusRequestEntityTooLarge, "分片体积超过限制"))
	case errors.Is(err, context.DeadlineExceeded), isChunkTimeout(err):
		a.logger.Printf("WARN:    upload body timed out")
		writeError(w, newHTTPError(http.StatusRequestTimeout, "上传读取超时，请重试"))
	case errors.Is(err, context.Canceled):
		writeError(w, newHTTPError(http.StatusConflict, "上传已取消，请重新查询会话"))
	case errors.Is(err, repository.ErrUploadFileShared):
		writeError(w, newHTTPError(http.StatusConflict, "上传文件存在归属冲突，请重新上传"))
	case errors.Is(err, repository.ErrUploadAlreadyCompleted), errors.Is(err, repository.ErrUploadFileOwned):
		writeError(w, newHTTPError(http.StatusConflict, "上传已完成或文件已交付"))
	case errors.Is(err, sql.ErrNoRows):
		writeError(w, newHTTPError(http.StatusNotFound, "上传会话不存在"))
	default:
		var expired *repository.SessionExpiredError
		if errors.As(err, &expired) {
			writeError(w, newHTTPError(http.StatusGone, "上传会话已过期，请重新上传"))
			return
		}
		writeError(w, err)
	}
}

// GET /api/uploads/{id} -- resume info. The response is computed from the
// database alone: upload_chunks is the single source of truth for progress.
func (a *App) handleGetUpload(w http.ResponseWriter, r *http.Request) {
	uploadID := strings.TrimSpace(uploadIDFromRequest(r))
	unlock, err := a.uploadLocks.acquire(r.Context(), "session:"+uploadID, false, false, nil)
	if err != nil {
		return
	}
	defer unlock()
	session, ok, expired := a.loadUploadState(w, uploadID)
	if expired {
		// A resume query must not wait for active body reads. Upgrade only
		// for destructive expiration, after releasing the shared permit.
		unlock()
		cleanupUnlock, lockErr := a.uploadLocks.acquire(r.Context(), "session:"+uploadID, true, true, nil)
		if lockErr != nil {
			return
		}
		defer cleanupUnlock()
		if s, readErr := a.Repo.GetUploadSession(uploadID); readErr == nil && s != nil && !s.AcceptsReplay(time.Now().UTC().Unix()) {
			a.expireUploadNow(s)
		}
	}
	var received []int
	if ok {
		received, err = a.Repo.ListReceivedChunks(uploadID)
		if err != nil {
			writeError(w, err)
			return
		}
	}
	if !ok {
		return
	}
	missing := repository.MissingChunks(session.TotalChunks, received)
	if missing == nil {
		missing = []int{}
	}
	if received == nil {
		received = []int{}
	}
	unlock()
	writeJSON(w, http.StatusOK, schemas.UploadInfoResponse{
		UploadID: session.ID, Filename: session.Filename, FileSize: session.FileSize,
		MimeType: session.MimeType, ChunkSize: session.ChunkSize, TotalChunks: session.TotalChunks,
		ReceivedChunks: received, ReceivedCount: len(received), MissingChunks: missing,
		Status: session.Status, CreatedAt: toMillis(session.CreatedAt),
		UpdatedAt: toMillis(session.UpdatedAt), ExpiresAt: toMillis(session.ExpiresAt),
	})
}

// DELETE /api/uploads/{id} -- abort + cleanup (cancel path).
func (a *App) handleAbortUpload(w http.ResponseWriter, r *http.Request) {
	uploadID := strings.TrimSpace(uploadIDFromRequest(r))
	if uploadID == "" {
		writeError(w, newHTTPError(http.StatusNotFound, "上传会话不存在"))
		return
	}
	unlock, err := a.uploadLocks.acquire(r.Context(), "session:"+uploadID, true, true, nil)
	if err != nil {
		return
	}
	defer unlock()
	session, err := a.Repo.AbortUploadSession(uploadID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, newHTTPError(http.StatusNotFound, "上传会话不存在"))
			return
		}
		var completing *repository.SessionCompletingError
		if errors.As(err, &completing) {
			writeError(w, newHTTPError(http.StatusConflict, "上传正在完成，无法取消"))
			return
		}
		var completed *repository.SessionCompletedError
		if errors.As(err, &completed) {
			writeError(w, newHTTPError(http.StatusConflict, "上传已完成，无法取消"))
			return
		}
		writeError(w, err)
		return
	}
	// The repository lock is released, but lifecycle ownership is retained.
	// Recheck references even for historical rows with an empty clip_id.
	if session.StagedPath != "" && session.ClipID == "" {
		if err := a.removeUnreferencedFile(session.StagedPath); err != nil {
			a.logger.Printf("WARN:    unable to remove upload file: %v", err)
		}
	}
	writeJSON(w, http.StatusOK, schemas.DeleteResponse{OK: true})
}

// POST /api/uploads/{id}/complete -- turn a finished upload into a clip.
//
// There is NO assembly step anymore: INIT already created the final file at its
// final path and every PUT wrote its bytes in place, so COMPLETE only verifies
// the receipts, flips the state machine (active->completing->completed) and
// inserts the clip row pointing at the file. That keeps a large upload from
// blocking the API for the duration of a merge and removes the second full copy
// of the data from disk.
//
// The clip parameters are NOT accepted here: they were validated at init and
// frozen on the session row, so a client cannot bypass validation by sending
// different (or missing) params at complete time, and a retried complete cannot
// create a clip with different access rules than the session was booked with.
// There is no file-only mode: every session ends in a clip row.
func (a *App) handleCompleteUpload(w http.ResponseWriter, r *http.Request) {
	uploadID := strings.TrimSpace(uploadIDFromRequest(r))
	if uploadID == "" {
		writeError(w, newHTTPError(http.StatusNotFound, "上传会话不存在"))
		return
	}
	// Drain any leftover body: complete carries no parameters (older clients may
	// still send a JSON object; it is ignored, never trusted).
	if _, err := readBody(r); err != nil {
		writeError(w, err)
		return
	}

	unlock, lockErr := a.uploadLocks.acquire(r.Context(), "session:"+uploadID, true, false, nil)
	if lockErr != nil {
		return
	}
	defer unlock()
	// Fast path: already completed -> idempotent replay (covers "response lost"
	// after a successful complete; client retry must not create a 2nd clip).
	if existing, _ := a.Repo.GetUploadSession(uploadID); existing != nil && existing.Status == repository.UploadStatusCompleted {
		a.replayCompletedUpload(w, r, existing)
		return
	}

	session, ok, expired := a.loadUploadState(w, uploadID)
	if !ok {
		if expired {
			if s, _ := a.Repo.GetUploadSession(uploadID); s != nil {
				a.expireUploadNow(s)
			}
		}
		return
	}
	if session.Status == repository.UploadStatusCompleted {
		// Raced with another completer between the fast-path check and load.
		if fresh, _ := a.Repo.GetUploadSession(uploadID); fresh != nil {
			a.replayCompletedUpload(w, r, fresh)
			return
		}
		writeError(w, newHTTPError(http.StatusConflict, "上传已完成"))
		return
	}
	if session.Status == repository.UploadStatusCompleting {
		writeError(w, newHTTPError(http.StatusConflict, "上传正在完成，请稍后查询"))
		return
	}
	if session.StagedPath == "" {
		writeError(w, newHTTPError(http.StatusBadRequest, "上传会话缺少文件路径，请重新上传"))
		return
	}

	// Pre-validation of the session-frozen clip params BEFORE any state change:
	// environment + token ownership (short DB reads). Failures here leave the
	// receipts intact and resumable. Captcha and the clip field format were
	// already verified at init.
	if proceed := a.preValidateCompleteClip(w, r, session); !proceed {
		return
	}

	// Pre-flight the byte container. If it vanished (or was resized out of band)
	// every receipt became a lie: re-create the file, drop the receipts and tell
	// the client to re-send the whole upload.
	recreated, err := a.ensureUploadStorage(session)
	if err != nil {
		a.logger.Printf("ERROR:    unable to verify upload file %s: %v", session.StagedPath, err)
		if errors.Is(err, repository.ErrUploadFileOwned) || errors.Is(err, repository.ErrUploadFileShared) {
			a.writeChunkIOError(w, err)
		} else {
			writeError(w, newHTTPError(http.StatusInternalServerError, "文件校验失败，请重试"))
		}
		return
	}
	if recreated {
		a.logger.Printf("WARN:    upload file %s was missing/unsized; all receipts cleared for %s", session.StagedPath, session.ID)
		writeJSON(w, http.StatusConflict, map[string]interface{}{
			"detail":  "上传文件已丢失，请重新上传全部分片",
			"missing": allChunkIndices(session.TotalChunks),
		})
		return
	}

	// Flip active->completing (short lock, pure concurrency guard: there is no
	// long IO to protect anymore) and verify every chunk has a receipt.
	_, _, err = a.Repo.TryBeginComplete(uploadID)
	if err != nil {
		a.writeCompleteTransitionError(w, err)
		return
	}

	// The ONLY way to finish an upload is to insert the clip from the params
	// frozen at init. Concurrent completes can still collide (an accessCode
	// claimed since init, a token owner changed, the expiry that passed while
	// uploading): such a failure rolls the session back to active -- receipts and
	// bytes untouched, so the client can retry or abort -- and the typed error
	// (409 conflict / 400 value error) is surfaced.
	clip, err := a.Repo.CompleteUploadWithClip(uploadID)
	if err != nil {
		// Resolve an uncertain commit by upload ID before changing anything.
		fresh, readErr := a.Repo.GetUploadSession(uploadID)
		if readErr != nil {
			writeError(w, readErr)
			return
		}
		if fresh != nil && fresh.Status == repository.UploadStatusCompleted {
			a.replayCompletedUpload(w, r, fresh)
			return
		}
		if _, failErr := a.Repo.FailComplete(uploadID); failErr != nil {
			a.logger.Printf("ERROR:    unable to roll back complete for %s: %v", uploadID, failErr)
		}
		a.writeClipCreationError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, schemas.ClipFromModel(clip, utils.BuildBaseURL(r)))
}

// replayCompletedUpload renders the idempotent result of an already-completed
// session (retry after lost response).
func (a *App) replayCompletedUpload(w http.ResponseWriter, r *http.Request, session *repository.UploadSession) {
	// A completed session always links its clip; only rows written before the
	// clip-only model can miss it, and those cannot be replayed as a clip.
	if session.ClipID == "" {
		writeError(w, newHTTPError(http.StatusGone, "上传记录已失效，请重新上传"))
		return
	}
	clip, err := a.Repo.GetClip(session.ClipID)
	if err != nil {
		writeError(w, err)
		return
	}
	if clip == nil {
		writeError(w, newHTTPError(http.StatusGone, "文件已过期或销毁"))
		return
	}
	writeJSON(w, http.StatusOK, schemas.ClipFromModel(clip, utils.BuildBaseURL(r)))
}

func (a *App) writeCompleteTransitionError(w http.ResponseWriter, err error) {
	if errors.Is(err, repository.ErrUploadFileOwned) || errors.Is(err, repository.ErrUploadFileShared) {
		a.writeChunkIOError(w, err)
		return
	}
	var missing *repository.MissingChunksError
	if errors.As(err, &missing) {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{
			"detail":  "分片缺失，请续传后重试",
			"missing": missing.Missing,
		})
		return
	}
	var expired *repository.SessionExpiredError
	if errors.As(err, &expired) {
		if expired.Session != nil {
			a.expireUploadNow(expired.Session)
		}
		writeError(w, newHTTPError(http.StatusGone, "上传会话已过期，请重新上传"))
		return
	}
	var completed *repository.SessionCompletedError
	if errors.As(err, &completed) {
		writeError(w, newHTTPError(http.StatusConflict, "上传已完成"))
		return
	}
	var completing *repository.SessionCompletingError
	if errors.As(err, &completing) {
		writeError(w, newHTTPError(http.StatusConflict, "上传正在完成，请稍后查询"))
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, newHTTPError(http.StatusNotFound, "上传会话不存在"))
		return
	}
	writeError(w, err)
}

// preValidateCompleteClip re-checks the session-frozen clip params (owner,
// expiry, token ownership) before any state change, so a doomed complete never
// flips the session.
func (a *App) preValidateCompleteClip(w http.ResponseWriter, r *http.Request, session *repository.UploadSession) bool {
	if session.FileSize > a.Settings.MaxFileSizeBytes {
		writeError(w, newHTTPError(http.StatusBadRequest, "文件体积超过限制"))
		return false
	}
	// init requires environmentId, so these two guards only fire for rows
	// written by a pre-upgrade version. Such a session has no owner and no clip
	// params, i.e. it can never become a (reachable) clip -> ask for a re-upload
	// instead of silently producing an unreachable file.
	envID := strings.TrimSpace(session.EnvironmentID)
	if envID == "" {
		writeError(w, newHTTPError(http.StatusBadRequest, "上传会话缺少 environmentId，请重新上传"))
		return false
	}
	if session.ClipExpiresAt <= 0 {
		writeError(w, newHTTPError(http.StatusBadRequest, "上传会话缺少片段参数，请重新上传"))
		return false
	}
	if session.ClipAccessToken != nil && *session.ClipAccessToken != "" {
		if err := a.ensureAccessTokenOwner(*session.ClipAccessToken, envID); err != nil {
			writeError(w, err)
			return false
		}
	}
	return true
}

func (a *App) writeClipCreationError(w http.ResponseWriter, err error) {
	var expired *repository.SessionExpiredError
	if errors.As(err, &expired) {
		a.writeCompleteTransitionError(w, err)
		return
	}
	if errors.Is(err, repository.ErrUploadFileOwned) || errors.Is(err, repository.ErrUploadFileShared) {
		a.writeChunkIOError(w, err)
		return
	}
	var httpErr *apperr.HTTPError
	if errors.As(err, &httpErr) {
		writeError(w, httpErr)
		return
	}
	var valueError *apperr.ValueError
	if errors.As(err, &valueError) {
		status := http.StatusBadRequest
		if valueError.Code == apperr.CodeAccessCodeConflict || valueError.Code == apperr.CodeTokenOccupied {
			status = http.StatusConflict
		}
		writeError(w, newHTTPError(status, valueError.Message))
		return
	}
	writeError(w, err)
}

// ---------------------------------------------------------------------------
// Startup recovery + periodic maintenance (power-loss / timeout rollback).
// ---------------------------------------------------------------------------

// ReconcileUploadsOnStartup purges expired sessions, rolls back `completing`
// rows left by a crash, sweeps orphan storage files (and leftovers of the old
// per-chunk layout). All DB work uses short locks; all file IO runs outside
// locks. Progress itself needs no reconciliation: upload_chunks is authoritative.
func (a *App) ReconcileUploadsOnStartup() error {
	// Restore any legacy ledger drift before recovering an old split commit.
	if _, _, err := a.Repo.RecomputeUploadQuota(); err != nil {
		return err
	}
	// Historical split commits must be linked before any expiry/clip purge.
	if recovered, err := a.Repo.ResetStuckCompleting(); err != nil {
		a.logger.Printf("ERROR:    upload recovery failed: %v", err)
		// Do not destructively purge after an incomplete recovery.
		return err
	} else {
		for _, entry := range recovered {
			if entry.Conflict {
				a.logger.Printf("ERROR:    ambiguous upload ownership: upload=%s path=%s; file protected", entry.UploadID, entry.StagedPath)
			}
		}
	}
	a.purgeExpiredUploadsPeriodic()
	a.reconcileUploadQuota()
	a.reconcileClipQuota()
	return nil
}

// Candidate enumeration is always followed by a current ownership check under
// the same per-path guard used by creation and publication.
func (a *App) sweepOrphanUploadFiles() {
	names, err := storage.ListStorageFiles(a.Settings.FileStorageDir)
	if err != nil {
		a.logger.Printf("ERROR:    unable to list storage dir: %v", err)
		return
	}
	for _, name := range names {
		path := filepath.Join(a.Settings.FileStorageDir, name)
		if err := a.removeUnreferencedFile(path); err != nil {
			a.logger.Printf("WARN:    unable to sweep file %s: %v", path, err)
		}
	}
	a.sweepLegacyUploadFiles(storage.LegacyUploadRoot(a.Settings.FileStorageDir))
}

func (a *App) deleteUploadVictimFiles(victims []repository.UploadPurgeVictim) {
	for _, victim := range victims {
		if victim.StagedPath != "" {
			if err := a.removeUnreferencedFile(victim.StagedPath); err != nil {
				a.logger.Printf("WARN:    unable to remove expired upload file %s: %v", victim.StagedPath, err)
			}
		}
	}
}

// reconcileUploadQuota recomputes the reserved bytes from the sessions that
// still hold a reservation (`active` AND `completing`, i.e. quota_released = 0)
// and overwrites the ledger, then logs the result. It only fixes the counter --
// no upload file and no clip file is touched.
func (a *App) reconcileUploadQuota() {
	recomputed, previous, err := a.Repo.RecomputeUploadQuota()
	if err != nil {
		a.logger.Printf("ERROR:    upload quota reconciliation failed: %v", err)
		return
	}
	if recomputed != previous {
		a.logger.Printf("WARN:     upload quota drift corrected: reserved_bytes %d -> %d (SUM(file_size) of sessions still holding a reservation: quota_released = 0)",
			previous, recomputed)
		return
	}
	a.logger.Printf("INFO:     upload quota reconciled: reserved_bytes = %d (no drift)", recomputed)
}

// reconcileClipQuota recomputes the saved-clip bytes from the clips table and
// overwrites the ledger, then logs the result. It only fixes the counter -- no
// clip and no file is touched.
//
// Charge and release always ride along with the clip INSERT/DELETE transaction,
// so this is a belt-and-braces repair for drift left by an upgrade or a crash;
// it can never grant credit that the clips table does not back.
func (a *App) reconcileClipQuota() {
	recomputed, previous, err := a.Repo.RecomputeClipQuota()
	if err != nil {
		a.logger.Printf("ERROR:    clip storage quota reconciliation failed: %v", err)
		return
	}
	if recomputed != previous {
		a.logger.Printf("WARN:     clip storage quota drift corrected: used_bytes %d -> %d (SUM(file_size) of stored clips)",
			previous, recomputed)
		return
	}
	a.logger.Printf("INFO:     clip storage quota reconciled: used_bytes = %d (no drift)", recomputed)
}

// purgeExpiredUploadsPeriodic is called by the cleanup worker (timeout path).
func (a *App) purgeExpiredUploadsPeriodic() {
	sessions, err := a.Repo.ListUploadSessions()
	if err != nil {
		a.logger.Printf("ERROR:    upload cleanup list failed: %v", err)
		return
	}
	now := time.Now().UTC().Unix()
	for _, candidate := range sessions {
		if !candidate.IsExpired(now) {
			continue
		}
		unlock, err := a.uploadLocks.acquire(context.Background(), "session:"+candidate.ID, true, true, nil)
		if err != nil {
			continue
		}
		victims, err := a.Repo.PurgeExpiredUpload(candidate.ID, time.Now().UTC().Unix())
		if err != nil {
			a.logger.Printf("ERROR:    upload cleanup failed for %s: %v", candidate.ID, err)
		} else {
			a.deleteUploadVictimFiles(victims)
		}
		unlock()
	}
	a.sweepOrphanUploadFiles()
}

func isChunkTimeout(err error) bool {
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}

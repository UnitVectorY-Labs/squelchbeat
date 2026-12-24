package web

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/UnitVectorY-Labs/squelchbeat/internal/storage"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func (s *Server) handleAudioCallVariant(w http.ResponseWriter, r *http.Request) {
	callIDStr := r.PathValue("call_id")
	variant := r.PathValue("variant")
	if variant != "raw" && variant != "cropped" {
		http.NotFound(w, r)
		return
	}
	callID, err := uuid.Parse(callIDStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	var blobID uuid.UUID
	var expiredAt *time.Time
	err = s.pool.QueryRow(r.Context(), `
		SELECT id, expired_at FROM audio_blobs
		WHERE call_id = $1 AND variant = $2 AND is_current AND turn_id IS NULL
	`, callID, variant).Scan(&blobID, &expiredAt)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	if expiredAt != nil {
		http.Error(w, "audio expired", http.StatusGone)
		return
	}

	w.Header().Set("Cache-Control", "private, no-cache")
	target := "/audio/" + blobID.String()
	if r.URL.Query().Get("download") == "1" {
		target += "?download=1"
	}
	http.Redirect(w, r, target, http.StatusTemporaryRedirect)
}

func (s *Server) handleAudioTurn(w http.ResponseWriter, r *http.Request) {
	turnID, err := strconv.ParseInt(r.PathValue("turn_id"), 10, 64)
	if err != nil || turnID <= 0 {
		http.NotFound(w, r)
		return
	}

	// Prefer dedicated turn blob; fall back to parent call's current cropped blob (full-coverage single turn).
	var blobID uuid.UUID
	var expiredAt *time.Time
	err = s.pool.QueryRow(r.Context(), `
		SELECT COALESCE(tb.id, cb.id), COALESCE(tb.expired_at, cb.expired_at)
		FROM call_turns t
		LEFT JOIN audio_blobs tb ON tb.turn_id = t.id AND tb.variant = 'turn' AND tb.is_current
		LEFT JOIN audio_blobs cb ON cb.call_id = t.call_id AND cb.variant = 'cropped' AND cb.is_current AND cb.turn_id IS NULL
		WHERE t.id = $1 AND (tb.id IS NOT NULL OR cb.id IS NOT NULL)
	`, turnID).Scan(&blobID, &expiredAt)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	if expiredAt != nil {
		http.Error(w, "audio expired", http.StatusGone)
		return
	}

	w.Header().Set("Cache-Control", "private, no-cache")
	target := "/audio/" + blobID.String()
	if r.URL.Query().Get("download") == "1" {
		target += "?download=1"
	}
	http.Redirect(w, r, target, http.StatusTemporaryRedirect)
}

func (s *Server) handleAudioBlob(w http.ResponseWriter, r *http.Request) {
	blobID, err := uuid.Parse(r.PathValue("blob_id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}

	var backendID, objectKey, contentType string
	var sizeBytes int64
	var sha []byte
	var expiredAt *time.Time
	err = s.pool.QueryRow(r.Context(), `
		SELECT storage_backend, object_key, content_type, size_bytes, sha256, expired_at
		FROM audio_blobs
		WHERE id = $1
	`, blobID).Scan(&backendID, &objectKey, &contentType, &sizeBytes, &sha, &expiredAt)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	if expiredAt != nil {
		http.Error(w, "audio expired", http.StatusGone)
		return
	}

	store, err := s.stores.Get(backendID)
	if err != nil {
		s.logger.Error("storage backend missing for blob", "blob_id", blobID, "backend", backendID)
		http.Error(w, "storage backend unavailable", http.StatusServiceUnavailable)
		return
	}

	// Optional S3 presign redirect mode.
	if s.cfg.WebAudioMode == "presign" {
		if ps, ok := store.(storage.Presigner); ok {
			const ttl = 5 * time.Minute
			url, err := ps.PresignGet(r.Context(), objectKey, ttl)
			if err != nil {
				s.logger.Error("presign failed", "blob_id", blobID, "err", err)
				http.Error(w, "audio unavailable", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Cache-Control", "private, max-age=240")
			http.Redirect(w, r, url, http.StatusTemporaryRedirect)
			return
		}
	}

	etag := fmt.Sprintf(`"%x"`, sha)
	if contentType == "" {
		contentType = "audio/wav"
	}

	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, max-age=86400, immutable")
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="squelchbeat-%s.wav"`, blobID.String()[:8]))
	}

	// Conditional ETag check.
	if inm := r.Header.Get("If-None-Match"); inm != "" && inm == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	// Check single-range request (ignore multipart ranges and return full 200 per STORAGE.md).
	rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
	if ifRange := strings.TrimSpace(r.Header.Get("If-Range")); ifRange != "" && ifRange != etag {
		rangeHdr = ""
	}

	if rangeHdr != "" && strings.HasPrefix(rangeHdr, "bytes=") && !strings.Contains(rangeHdr, ",") {
		start, end, ok := parseSingleRange(strings.TrimPrefix(rangeHdr, "bytes="), sizeBytes)
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", sizeBytes))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, sizeBytes))
			w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
			w.WriteHeader(http.StatusPartialContent)
			return
		}
		rc, _, err := store.OpenRange(r.Context(), objectKey, start, end)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				s.logger.Error("integrity alert: audio blob missing in storage", "blob_id", blobID, "key", objectKey)
				http.Error(w, "audio object missing", http.StatusServiceUnavailable)
				return
			}
			http.Error(w, "read audio failed", http.StatusServiceUnavailable)
			return
		}
		defer func() { _ = rc.Close() }()

		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, sizeBytes))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.Copy(w, rc)
		return
	}

	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.FormatInt(sizeBytes, 10))
		w.WriteHeader(http.StatusOK)
		return
	}

	rc, _, err := store.Open(r.Context(), objectKey)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			s.logger.Error("integrity alert: audio blob missing in storage", "blob_id", blobID, "key", objectKey)
			http.Error(w, "audio object missing", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "read audio failed", http.StatusServiceUnavailable)
		return
	}
	defer func() { _ = rc.Close() }()

	w.Header().Set("Content-Length", strconv.FormatInt(sizeBytes, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func parseSingleRange(spec string, size int64) (int64, int64, bool) {
	if size <= 0 {
		return 0, 0, false
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	startStr := strings.TrimSpace(parts[0])
	endStr := strings.TrimSpace(parts[1])

	if startStr == "" {
		// Suffix range: -N
		suffix, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, false
		}
		if suffix >= size {
			return 0, size - 1, true
		}
		return size - suffix, size - 1, true
	}

	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	if endStr == "" {
		return start, size - 1, true
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || end < start {
		return 0, 0, false
	}
	if end >= size {
		end = size - 1
	}
	return start, end, true
}

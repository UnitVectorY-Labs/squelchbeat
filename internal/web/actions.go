package web

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func loadSessionKey(path string) ([]byte, error) {
	if path == "" {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		return b, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read session key file: %w", err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 16 {
		return nil, errors.New("session key must be at least 16 bytes")
	}
	return trimmed, nil
}

func parseTrustedCIDRs(cidrs []string) []*net.IPNet {
	var out []*net.IPNet
	for _, c := range cidrs {
		if _, n, err := net.ParseCIDR(c); err == nil {
			out = append(out, n)
		} else if ip := net.ParseIP(c); ip != nil {
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			out = append(out, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
		}
	}
	return out
}

func (s *Server) adminActor(r *http.Request) (string, bool) {
	if !s.cfg.WebAdminEnabled {
		return "", false
	}
	if len(s.trustedProxies) > 0 {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		ip := net.ParseIP(host)
		trusted := false
		for _, cidr := range s.trustedProxies {
			if ip != nil && cidr.Contains(ip) {
				trusted = true
				break
			}
		}
		if !trusted {
			return "", false
		}
		actor := strings.TrimSpace(r.Header.Get("X-Forwarded-User"))
		if actor == "" {
			actor = strings.TrimSpace(r.Header.Get("X-Auth-Request-User"))
		}
		if actor == "" {
			return "", false
		}
		return actor, true
	}
	return "local-admin", true
}

func (s *Server) issueCSRFToken(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie("sb-csrf"); err == nil && s.verifyCSRFToken(c.Value) {
		return c.Value
	}
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	nonceHex := hex.EncodeToString(nonce)
	mac := hmac.New(sha256.New, s.sessionKey)
	mac.Write([]byte(nonceHex))
	tok := nonceHex + "." + hex.EncodeToString(mac.Sum(nil))
	http.SetCookie(w, &http.Cookie{
		Name:     "sb-csrf",
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
		MaxAge:   86400,
	})
	return tok
}

func (s *Server) verifyCSRFToken(tok string) bool {
	parts := strings.SplitN(tok, ".", 2)
	if len(parts) != 2 {
		return false
	}
	mac := hmac.New(sha256.New, s.sessionKey)
	mac.Write([]byte(parts[0]))
	want := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(parts[1]), []byte(want))
}

func (s *Server) handleAdminReTranscribe(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(r)
	if !ok {
		http.Error(w, "operator actions disabled or unauthorized", http.StatusForbidden)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	csrf := r.FormValue("csrf_token")
	cookie, err := r.Cookie("sb-csrf")
	if err != nil || csrf == "" || csrf != cookie.Value || !s.verifyCSRFToken(csrf) {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}

	callIDStr := strings.TrimSpace(r.FormValue("call_id"))
	turnIDStr := strings.TrimSpace(r.FormValue("turn_id"))
	nonce := strings.TrimSpace(r.FormValue("action_nonce"))
	if nonce == "" {
		nonce = uuid.Must(uuid.NewV7()).String()
	}

	fpHash := sha256.Sum256([]byte("retranscribe:" + callIDStr + ":" + turnIDStr))

	tx, err := s.pool.BeginTx(r.Context(), pgx.TxOptions{})
	if err != nil {
		http.Error(w, "db error", http.StatusInternalServerError)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()

	// Idempotent action nonce check.
	var existingFP []byte
	err = tx.QueryRow(r.Context(), "SELECT request_fingerprint FROM operator_actions WHERE nonce = $1", nonce).Scan(&existingFP)
	if err == nil {
		if !bytes.Equal(existingFP, fpHash[:]) {
			http.Error(w, "action_nonce reused with different input", http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"duplicate":true}`))
		return
	}

	queued := 0
	if turnIDStr != "" {
		tid, err := strconv.ParseInt(turnIDStr, 10, 64)
		if err != nil || tid <= 0 {
			http.Error(w, "invalid turn_id", http.StatusBadRequest)
			return
		}
		var cid uuid.UUID
		var newGen int64
		err = tx.QueryRow(r.Context(), `
			UPDATE call_turns
			SET processing_generation = processing_generation + 1, stt_status = 'pending'
			WHERE id = $1 AND NOT is_dead_air
			RETURNING call_id, processing_generation
		`, tid).Scan(&cid, &newGen)
		if err != nil {
			http.Error(w, "playable turn not found", http.StatusNotFound)
			return
		}
		dedupeKey := fmt.Sprintf("stt_transcribe:%d:%d", tid, newGen)
		_, _ = tx.Exec(r.Context(), `
			INSERT INTO processing_jobs (job_type, dedupe_key, call_id, turn_id, priority, status, generation)
			VALUES ('stt_transcribe', $1, $2, $3, 50, 'queued', $4)
			ON CONFLICT DO NOTHING
		`, dedupeKey, cid, tid, newGen)
		_, _ = tx.Exec(r.Context(), "UPDATE calls SET stt_status = 'pending' WHERE id = $1", cid)
		queued = 1
	} else if callIDStr != "" {
		cid, err := uuid.Parse(callIDStr)
		if err != nil {
			http.Error(w, "invalid call_id", http.StatusBadRequest)
			return
		}
		rows, err := tx.Query(r.Context(), `
			UPDATE call_turns
			SET processing_generation = processing_generation + 1, stt_status = 'pending'
			WHERE call_id = $1 AND NOT is_dead_air
			RETURNING id, processing_generation
		`, cid)
		if err != nil {
			http.Error(w, "update turns failed", http.StatusInternalServerError)
			return
		}
		type tq struct {
			id  int64
			gen int64
		}
		var list []tq
		for rows.Next() {
			var x tq
			if err := rows.Scan(&x.id, &x.gen); err == nil {
				list = append(list, x)
			}
		}
		rows.Close()
		for _, x := range list {
			dedupeKey := fmt.Sprintf("stt_transcribe:%d:%d", x.id, x.gen)
			_, _ = tx.Exec(r.Context(), `
				INSERT INTO processing_jobs (job_type, dedupe_key, call_id, turn_id, priority, status, generation)
				VALUES ('stt_transcribe', $1, $2, $3, 50, 'queued', $4)
				ON CONFLICT DO NOTHING
			`, dedupeKey, cid, x.id, x.gen)
			queued++
		}
		if queued > 0 {
			_, _ = tx.Exec(r.Context(), "UPDATE calls SET stt_status = 'pending' WHERE id = $1", cid)
		}
	} else {
		http.Error(w, "call_id or turn_id required", http.StatusBadRequest)
		return
	}

	resJSON, _ := json.Marshal(map[string]any{"queued": queued})
	_, _ = tx.Exec(r.Context(), `
		INSERT INTO operator_actions (nonce, actor, action_type, request_fingerprint, result_json, reason, expires_at)
		VALUES ($1, $2, 'retranscribe', $3, $4, $5, now() + interval '7 days')
	`, nonce, actor, fpHash[:], resJSON, r.FormValue("reason"))

	if err := tx.Commit(r.Context()); err != nil {
		http.Error(w, "commit failed", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "queued": queued})
}

func (s *Server) handleAdminReCrop(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(r)
	if !ok {
		http.Error(w, "operator actions disabled or unauthorized", http.StatusForbidden)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	csrf := r.FormValue("csrf_token")
	cookie, err := r.Cookie("sb-csrf")
	if err != nil || csrf == "" || csrf != cookie.Value || !s.verifyCSRFToken(csrf) {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}
	cid, err := uuid.Parse(strings.TrimSpace(r.FormValue("call_id")))
	if err != nil {
		http.Error(w, "invalid call_id", http.StatusBadRequest)
		return
	}

	tx, err := s.pool.BeginTx(r.Context(), pgx.TxOptions{})
	if err != nil {
		http.Error(w, "db error", http.StatusInternalServerError)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()

	var hasRaw bool
	_ = tx.QueryRow(r.Context(), `
		SELECT EXISTS(SELECT 1 FROM audio_blobs WHERE call_id = $1 AND variant = 'raw' AND is_current AND expired_at IS NULL)
	`, cid).Scan(&hasRaw)
	if !hasRaw {
		http.Error(w, `{"error":"input_expired"}`, http.StatusConflict)
		return
	}

	var newGen int64
	if err := tx.QueryRow(r.Context(), `
		UPDATE calls
		SET processing_generation = processing_generation + 1, audio_status = 'pending', stt_status = 'pending'
		WHERE id = $1
		RETURNING processing_generation
	`, cid).Scan(&newGen); err != nil {
		http.Error(w, "call not found", http.StatusNotFound)
		return
	}
	_, _ = tx.Exec(r.Context(), `
		UPDATE call_turns SET processing_generation = processing_generation + 1, stt_status = 'pending'
		WHERE call_id = $1
	`, cid)

	dedupeKey := fmt.Sprintf("audio_crop:%s:%d", cid.String(), newGen)
	_, _ = tx.Exec(r.Context(), `
		INSERT INTO processing_jobs (job_type, dedupe_key, call_id, priority, status, generation)
		VALUES ('audio_crop', $1, $2, 50, 'queued', $3)
		ON CONFLICT DO NOTHING
	`, dedupeKey, cid, newGen)

	nonce := r.FormValue("action_nonce")
	if nonce == "" {
		nonce = uuid.Must(uuid.NewV7()).String()
	}
	fpHash := sha256.Sum256([]byte("recrop:" + cid.String()))
	_, _ = tx.Exec(r.Context(), `
		INSERT INTO operator_actions (nonce, actor, action_type, request_fingerprint, result_json, reason, expires_at)
		VALUES ($1, $2, 'recrop', $3, '{}'::jsonb, $4, now() + interval '7 days')
		ON CONFLICT (nonce) DO NOTHING
	`, nonce, actor, fpHash[:], r.FormValue("reason"))

	if err := tx.Commit(r.Context()); err != nil {
		http.Error(w, "commit failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// Unused time import guard
var _ = time.Second

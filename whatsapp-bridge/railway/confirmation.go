package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const confirmationTTL = 5 * time.Minute

func confirmationSchema(db *sql.DB) error {
	_, err := db.Exec(`
 CREATE TABLE IF NOT EXISTS grant_sessions(grant_hash TEXT PRIMARY KEY, family TEXT NOT NULL);
 CREATE TRIGGER IF NOT EXISTS forget_session AFTER DELETE ON grants BEGIN
 DELETE FROM grant_sessions WHERE grant_hash=OLD.hash;
 END;
 CREATE TABLE IF NOT EXISTS deletion_requests(
 key TEXT PRIMARY KEY, owner TEXT NOT NULL, expires_ms INTEGER NOT NULL,
 state TEXT NOT NULL, payload BLOB);
 CREATE UNIQUE INDEX IF NOT EXISTS one_pending ON deletion_requests(owner) WHERE state='pending';
 CREATE INDEX IF NOT EXISTS request_expiry ON deletion_requests(expires_ms);`)
	return err
}

// No message bodies, previews or names in the pending request.
type deletionSnapshot struct {
	Request                      DeletionRequest
	Token, Phrase, PN, LID, Hash string
}

func (a *app) decodeRequest(key, owner string, expires int64, data []byte) (deletionSnapshot, error) {
	var s deletionSnapshot
	if a.vault == nil {
		return s, errors.New("vault")
	}
	plain, err := a.vault.Open(nil, nil, data, requestAAD(key, owner, expires))
	if err == nil {
		err = json.Unmarshal(plain, &s)
	}
	return s, err
}
func requestAAD(key, owner string, expires int64) []byte {
	return fmt.Appendf(nil, "delete-v1:%s:%s:%d", key, owner, expires)
}

type confirmationError struct{ code, detail string }

func (e *confirmationError) Error() string { return e.detail }
func refuse(code, detail string) error     { return &confirmationError{code, detail} }

var requestDBError = refuse("storage_unavailable", "Stockage des confirmations indisponible. Aucune suppression lancée.")

func (a *app) persistRequest(ctx context.Context, p *deletionPlan) error {
	if a.vault == nil {
		return requestDBError
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return requestDBError
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	// Acquire the write lock before reading any active request.
	if _, err = tx.Exec("DELETE FROM deletion_requests WHERE expires_ms<?", now-86400000); err != nil {
		return requestDBError
	}
	if _, err = tx.Exec("UPDATE deletion_requests SET state='expired',payload=NULL WHERE state='pending' AND expires_ms<=?", now); err != nil {
		return requestDBError
	}
	v := &p.preview
	s := deletionSnapshot{v.Request, "", v.Phrase, p.pn, p.lid, enc([]byte(p.hash))}
	var key string
	var expires int64
	var data []byte
	err = tx.QueryRow("SELECT key,expires_ms,payload FROM deletion_requests WHERE owner=? AND state='pending'", p.owner).Scan(&key, &expires, &data)
	if err == nil {
		prev, e := a.decodeRequest(key, p.owner, expires, data)
		if e != nil {
			return requestDBError
		}
		// A repeated MCP preparation for the same selection must not invalidate
		// the displayed ID or extend the original confirmation deadline.
		if prev.Hash == s.Hash && prev.PN == s.PN && prev.LID == s.LID && prev.Phrase == s.Phrase && prev.Request.Chat == s.Request.Chat && prev.Request.Scope == s.Request.Scope && prev.Request.Action == s.Request.Action {
			v.Token = prev.Token
			v.Expires = time.UnixMilli(expires).UTC().Format(time.RFC3339Nano)
			return tx.Commit()
		}
		if _, err = tx.Exec("UPDATE deletion_requests SET state='superseded',payload=NULL WHERE key=?", key); err != nil {
			return requestDBError
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return requestDBError
	}
	s.Token = rand.Text()
	key = digest(s.Token)
	expires = now + confirmationTTL.Milliseconds()
	raw, err := json.Marshal(s)
	if err != nil {
		return requestDBError
	}
	data = a.vault.Seal(nil, nil, raw, requestAAD(key, p.owner, expires))
	if _, err = tx.Exec("INSERT INTO deletion_requests VALUES(?,?,?,'pending',?)", key, p.owner, expires, data); err != nil {
		return requestDBError
	}
	if tx.Commit() != nil {
		return requestDBError
	}
	v.Token = s.Token
	v.Expires = time.UnixMilli(expires).UTC().Format(time.RFC3339Nano)
	return nil
}

func (a *app) claimRequest(ctx context.Context, c Confirmation) (*deletionPlan, error) {

	owner, _ := ctx.Value(deletionOwner{}).(string)
	if owner == "" {
		return nil, refuse("session_missing", "Session OAuth absente.")
	}
	if !c.Confirmed {
		return nil, refuse("confirmation_required", "Confirmation explicite obligatoire.")
	}
	if c.Token == "" {
		return nil, refuse("request_id_missing", "Identifiant de préparation absent.")
	}
	key := digest(c.Token)
	var state, saved string
	var expires int64
	var data []byte
	err := a.db.QueryRowContext(ctx, "SELECT owner,state,expires_ms,payload FROM deletion_requests WHERE key=?", key).Scan(&saved, &state, &expires, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, refuse("unknown_request", "Identifiant inconnu. Refaire le récapitulatif.")
	}
	if err != nil {
		return nil, requestDBError
	}
	if owner != saved {
		return nil, refuse("session_mismatch", "Autre session OAuth. Refaire le récapitulatif dans la session actuelle.")
	}
	switch state {
	case "consumed":
		return nil, refuse("already_used", "Confirmation déjà utilisée. Vérifier le résultat sans relancer.")
	case "superseded":
		return nil, refuse("superseded", "Une autre sélection a remplacé cette demande. Vérifier le dernier récapitulatif.")
	}
	if expires <= time.Now().UnixMilli() {
		return nil, refuse("expired", "Délai de cinq minutes dépassé. Refaire le récapitulatif.")
	}
	s, e := a.decodeRequest(key, owner, expires, data)
	if e != nil || s.Token != c.Token {
		return nil, requestDBError
	}
	if !validReply(c.Phrase, s.Phrase) {
		return nil, refuse("phrase_mismatch", "La réponse ne correspond pas à la phrase du récapitulatif.")
	}
	// Atomically consume before any remote side effect. Never retry after a crash.
	res, err := a.db.ExecContext(ctx, "UPDATE deletion_requests SET state='consumed',payload=NULL WHERE key=? AND owner=? AND state='pending' AND expires_ms>unixepoch('subsec')*1000", key, owner)
	if err != nil {
		return nil, requestDBError
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, requestDBError
	}
	if n != 1 {
		return nil, refuse("claim_lost", "Confirmation déjà prise, remplacée ou expirée pendant la validation. Ne pas relancer.")
	}
	p, err := a.plan(ctx, s.Request)
	if err != nil || p.pn != s.PN || p.lid != s.LID || enc([]byte(p.hash)) != s.Hash {
		return nil, refuse("selection_changed", changed.Error())
	}
	return p, nil
}

func validReply(reply, expected string) bool {
	// Only allow transcription differences. Keep question marks, negations,
	// quotations and additional words so they fail the exact comparison.
	normalized := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		if r == ',' || r == '，' {
			return ' '
		}
		return r
	}, norm.NFD.String(reply))
	normalized = strings.TrimRight(fold(normalized), ".! …")
	normalized = strings.TrimPrefix(normalized, "oui ")
	return normalized == fold(expected)
}

func confirmationFailure(r *DeletionReport, e error) {
	r.Status = "blocked"
	r.Device = "not_attempted"
	r.Reason = e.Error()
	r.Code = "validation_failed"
	var problem *confirmationError
	if errors.As(e, &problem) {
		r.Code = problem.code
	}
	log.Print("confirm_deletion blocked ", r.Code)
}

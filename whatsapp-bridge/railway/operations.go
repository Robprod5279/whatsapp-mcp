package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

type Operation struct {
	Chat             string `json:"chat_jid"`
	Name             string `json:"name"`
	Status           string `json:"status"`
	AcceptedByServer bool   `json:"server_accepted"`
	Verified         bool   `json:"verified"`
	Reason           string `json:"reason,omitempty"`
}

var incompleteAck = errors.New("Accusé WhatsApp incomplet")

func fingerprint(body string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(body))) }

// Only incoming events and history sync provide independent evidence.
// The immediate local copy saved on acknowledgment is not a second receipt.
func (a *app) observeSend(chat, id, body string) {
	if _, err := a.db.Exec("UPDATE outbox SET observed=1 WHERE id=? AND body_hash=? AND ? IN (chat,lid)", id, fingerprint(body), chat); err != nil {
		log.Print("Send observation unavailable")
	}
}

type StatusInput struct {
	ID string `json:"message_id"`
}

func (a *app) sendStatus(ctx context.Context, _ *mcp.CallToolRequest, in StatusInput) (*mcp.CallToolResult, Receipt, error) {
	r := Receipt{ID: in.ID}
	if err := a.db.QueryRowContext(ctx, "SELECT chat FROM outbox WHERE id=?", in.ID).Scan(&r.Chat); err != nil {
		r.Status = "unknown"
		r.Reason = err.Error()
		return blocked(r), r, nil
	}
	r.Name = r.Chat
	a.db.QueryRowContext(ctx, "SELECT name FROM chats WHERE jid=? AND name<>''", r.Chat).Scan(&r.Name)
	if b, e := a.loadBook(ctx, a.db); e == nil {
		if c, ok := b.contact(r.Chat); ok {
			r.Name = c.Text
		}
	}
	return nil, a.inspectSend(r), nil
}

func (a *app) inspectSend(r Receipt) Receipt {
	var hash, lid string
	var rejected bool
	if err := a.db.QueryRow("SELECT accepted,observed,rejected,reason,body_hash,lid FROM outbox WHERE id=?", r.ID).Scan(&r.AcceptedByServer, &r.Verified, &rejected, &r.Reason, &hash, &lid); err != nil {
		r.Status = "uncertain"
		r.Reason = err.Error()
		return r
	}
	var body string
	err := a.db.QueryRow("SELECT content FROM messages WHERE chat_jid IN (?,?) AND id=? AND is_from_me=1", r.Chat, lid, r.ID).Scan(&body)
	r.Indexed = err == nil && fingerprint(body) == hash
	switch {
	case r.Verified:
		r.Status = "verified"
		r.Reason = ""
	case rejected:
		r.Status = "rejected"
	case r.AcceptedByServer:
		r.Status = "accepted"
	default:
		r.Status = "uncertain"
		if r.Reason == "" {
			r.Reason = "Aucun accusé enregistré"
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		r.Reason = "Historique indisponible : " + err.Error()
	}
	return r
}

func (a *app) sendOnce(ctx context.Context, j types.JID, pn, lid string, in Send, r Receipt) Receipt {
	r.Chat = pn
	r.Status = "blocked"
	if len(in.Key) > 200 {
		r.Reason = "Clé trop longue"
		return r
	}
	hash := fingerprint(in.Text)
	key := "explicit:" + fingerprint(in.Key)
	if in.Key == "" {
		key = "auto:" + fingerprint(pn+"|"+hash+"|"+in.Repeat)
	}
	// Commit the reservation before any network I/O, even across restarts.
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		r.Reason = err.Error()
		return r
	}
	defer tx.Rollback()
	var same bool
	err = tx.QueryRow("SELECT id,body_hash=? AND (chat IN (?,?) OR (lid<>'' AND lid IN (?,?))) FROM outbox WHERE request_key=?", hash, pn, lid, pn, lid, key).Scan(&r.ID, &same)
	if err == nil && !same {
		r.ID = ""
		r.Reason = "Clé déjà attribuée à une autre opération"
		return r
	}
	if errors.Is(err, sql.ErrNoRows) {
		var done bool
		err = tx.QueryRow("SELECT id,accepted OR observed OR rejected FROM outbox WHERE body_hash=? AND (chat IN (?,?) OR (lid<>'' AND lid IN (?,?))) ORDER BY seq DESC LIMIT 1", hash, pn, lid, pn, lid).Scan(&r.ID, &done)
		if err == nil && done && in.Repeat == r.ID {
			err = sql.ErrNoRows
		} else if errors.Is(err, sql.ErrNoRows) && in.Repeat != "" {
			r.Reason = "Message à répéter inconnu"
			return r
		}
	}
	if err == nil {
		tx.Rollback()
		r.Replay = true
		return a.inspectSend(r)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		r.Reason = err.Error()
		return r
	}
	r.ID = ""
	if a.send == nil || (a.online != nil && !a.online()) {
		r.Reason = "WhatsApp hors ligne"
		return r
	}
	id := a.client.GenerateMessageID()
	if _, err = tx.Exec("INSERT INTO outbox(chat,lid,body_hash,request_key,id) VALUES(?,?,?,?,?)", pn, lid, hash, key, id); err != nil {
		r.Reason = err.Error()
		return r
	}
	if err = tx.Commit(); err != nil {
		r.Reason = err.Error()
		return r
	}
	r.ID = id
	actual, sendErr := a.send(ctx, j, in.Text, id)
	if actual != "" {
		r.ID = actual
	} else if sendErr == nil {
		sendErr = incompleteAck
	}
	r.AcceptedByServer = sendErr == nil
	if sendErr != nil {
		r.Reason = sendErr.Error()
	}
	if _, err = a.db.Exec("UPDATE outbox SET id=?,accepted=?,rejected=?,reason=? WHERE id=?", r.ID, r.AcceptedByServer, errors.Is(sendErr, whatsmeow.ErrServerReturnedError), r.Reason, id); err != nil {
		r.Status = "uncertain"
		r.Reason = "Journal : " + err.Error()
		return r
	}
	return a.inspectSend(r)
}

func blocked(v any) *mcp.CallToolResult {
	data, _ := json.Marshal(v)
	return &mcp.CallToolResult{IsError: true, StructuredContent: v, Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}
}
func (a *app) sendTool(ctx context.Context, req *mcp.CallToolRequest, in Send) (*mcp.CallToolResult, Receipt, error) {
	res, r, e := a.deliver(ctx, req, in)
	if e != nil {
		r.Status = "blocked"
		r.Reason = e.Error()
	}
	if r.Status == "blocked" {
		return blocked(r), r, nil
	}
	return res, r, nil
}
func (a *app) confirmTool(ctx context.Context, req *mcp.CallToolRequest, in Confirmation) (*mcp.CallToolResult, DeletionReport, error) {
	res, r, e := a.confirmDeletion(ctx, req, in)
	if e != nil {
		r.Status = "blocked"
		r.Reason = e.Error()
		return blocked(r), r, nil
	}
	return res, r, nil
}

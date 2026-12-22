package main

import (
	"context"
	"database/sql"
	"log"
	"os"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// Select bounded windows around PDF mentions and the latest messages in
// those same chats. The phone returns messages BEFORE each anchor.
func mediaAnchors(db *sql.DB) ([]types.MessageInfo, error) {
	rows, err := db.Query(`WITH hits AS (
 SELECT chat_jid,timestamp FROM messages WHERE content LIKE '%pdf%'
 ORDER BY timestamp DESC LIMIT 25
 ), anchors AS (
 SELECT (SELECT rowid FROM messages m WHERE m.chat_jid=h.chat_jid
 AND m.timestamp>=h.timestamp ORDER BY m.timestamp,m.id LIMIT 1 OFFSET 10) AS anchor FROM hits h
 UNION
 SELECT (SELECT rowid FROM messages m WHERE m.chat_jid=h.chat_jid
 ORDER BY m.timestamp DESC,m.id DESC LIMIT 1) FROM hits h
 )
 SELECT chat_jid,id,timestamp,is_from_me FROM messages WHERE rowid IN (SELECT anchor FROM anchors)
 ORDER BY timestamp DESC,chat_jid,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []types.MessageInfo
	for rows.Next() {
		var i types.MessageInfo
		var chat string
		var ts int64
		if err = rows.Scan(&chat, &i.ID, &ts, &i.IsFromMe); err != nil {
			return nil, err
		}
		if !validChat.MatchString(chat) || i.ID == "" {
			continue
		}
		i.Chat, err = types.ParseJID(chat)
		if err != nil {
			continue
		}
		i.Timestamp = time.Unix(ts, 0)
		result = append(result, i)
	}
	return result, rows.Err()
}

func claimMediaRun(db *sql.DB, run string) (bool, error) {
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS media_history_runs(run TEXT PRIMARY KEY,started INTEGER)"); err != nil {
		return false, err
	}
	res, err := db.Exec("INSERT OR IGNORE INTO media_history_runs VALUES(?,?)", run, time.Now().Unix())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (a *app) syncMediaHistory() {
	run := os.Getenv("ATTACHMENT_HISTORY_RUN")
	if run == "" {
		return
	}
	ok, err := claimMediaRun(a.db, run)
	if err != nil {
		log.Print("Media history unavailable")
		return
	}
	if !ok {
		return
	}
	anchors, err := mediaAnchors(a.db)
	if err != nil {
		log.Print("Media history selection failed")
		return
	}
	var initial int
	if a.db.QueryRow("SELECT count(*) FROM attachments").Scan(&initial) != nil {
		return
	}
	log.Printf("Media history windows=%d initial=%d", len(anchors), initial)
	sent, failed := 0, 0
	for _, i := range anchors {
		if !a.client.IsLoggedIn() {
			break
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, err = a.client.SendPeerMessage(ctx, a.client.BuildHistorySyncRequest(&i, 50))
		cancel()
		if err != nil {
			failed++
			if failed >= 3 {
				break
			}
		} else {
			sent++
		}
		time.Sleep(2 * time.Second)
	}
	log.Printf("Media history requested=%d failed=%d planned=%d", sent, failed, len(anchors))
}

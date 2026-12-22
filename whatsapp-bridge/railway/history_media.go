package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"os"
	"strconv"
	"strings"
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

// For a one-time targeted sync, select only unambiguous inbound timestamps.
// Anchor a few messages later if possible, otherwise at the last known one.
func selectedAnchors(db *sql.DB, list string) ([]types.MessageInfo, error) {
	values := strings.Split(list, ",")
	if len(values) > 25 {
		return nil, errors.New("too many windows")
	}
	var result []types.MessageInfo
	for _, v := range values {
		ts, err := strconv.ParseInt(v, 10, 64)
		if err != nil || ts <= 0 {
			return nil, errors.New("invalid timestamp")
		}
		var i types.MessageInfo
		var chat string
		var at int64
		err = db.QueryRow(`SELECT chat_jid,id,timestamp,is_from_me FROM (
 SELECT chat_jid,id,timestamp,is_from_me FROM messages WHERE chat_jid=(
 SELECT min(chat_jid) FROM messages WHERE timestamp=? AND is_from_me=0 HAVING count(*)=1)
 AND timestamp>=? ORDER BY timestamp,id LIMIT 4)
 ORDER BY timestamp DESC,id DESC LIMIT 1`, ts, ts).Scan(&chat, &i.ID, &at, &i.IsFromMe)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !validChat.MatchString(chat) || i.ID == "" {
			continue
		}
		i.Chat, err = types.ParseJID(chat)
		if err != nil {
			continue
		}
		i.Timestamp = time.Unix(at, 0)
		result = append(result, i)
	}
	return result, nil
}

func (a *app) syncMediaHistory() {
	run := os.Getenv("ATTACHMENT_HISTORY_RUN")
	if run == "" {
		return
	}
	ok, err := claimMediaRun(a.db, run)
	if err != nil {
		a.issue("","media_history")
		return
	}
	if !ok {
		return
	}
	var anchors []types.MessageInfo
	count := 50
	if list, selected := strings.CutPrefix(run, "timestamps:"); selected {
		anchors, err = selectedAnchors(a.db, list)
		count = 8
	} else {
		anchors, err = mediaAnchors(a.db)
	}
	if err != nil {
		a.issue("","media_selection")
		return
	}
	var initial int
	if a.db.QueryRow("SELECT count(*) FROM attachments").Scan(&initial) != nil {
		a.issue("","media_count")
		return
	}
	log.Printf("Media history windows=%d initial=%d", len(anchors), initial)
	sent, failed := 0, 0
	for _, i := range anchors {
		if !a.client.IsLoggedIn() {
			break
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, err = a.client.SendPeerMessage(ctx, a.client.BuildHistorySyncRequest(&i, count))
		cancel()
		if err != nil {
			a.issue(i.Chat.String(),"media_request")
			failed++
			if failed >= 3 {
				break
			}
		} else {
			sent++
		}
		time.Sleep(2 * time.Second)
	}
	if sent+failed<len(anchors){a.issue("","media_interrupted")}
	log.Printf("Media history requested=%d failed=%d planned=%d", sent, failed, len(anchors))
}

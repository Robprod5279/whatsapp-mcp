package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"os"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// Keep one durable cursor per chat. Never infer delivery from a successful request.
func (a *app) scheduleRecovery(backlog bool) {
	automatic := backlog
	if !backlog {
		since := a.monitor.offline.Swap(0)
		automatic = since > 0 && time.Now().Unix()-since >= 60
	}
	if err := a.planWindows(automatic); err != nil {
		a.issue("", "plan")
	}
}

func (a *app) planRecovery() error { return a.planWindows(true) }
func (a *app) planWindows(automatic bool) error {
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// A new connection can cause repeated offline batches. Limit automatic
	// recovery to a few recently active chats, at most once per six hours.
	var res sql.Result
	var n int64
	if automatic {
		res, err = tx.Exec(`INSERT INTO sync_state VALUES('planned','',unixepoch(),1)
 ON CONFLICT(kind,chat) DO UPDATE SET ts=unixepoch(),n=n+1 WHERE ts<unixepoch()-21600`)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		if err != nil {
			return err
		}
		if n > 0 {
			_, err = tx.Exec(`INSERT INTO sync_jobs
  SELECT jid,(SELECT id FROM messages WHERE chat_jid=jid ORDER BY timestamp DESC,id DESC LIMIT 1),0,unixepoch(),'queued'
  FROM chats WHERE EXISTS(SELECT 1 FROM messages WHERE chat_jid=jid)
  ORDER BY last_message_time DESC,jid LIMIT 8
  ON CONFLICT(chat) DO UPDATE SET anchor=excluded.anchor,attempt=0,due=unixepoch(),state='queued'
  WHERE sync_jobs.anchor<>excluded.anchor AND (sync_jobs.state='received' OR (sync_jobs.state IN ('failed','empty') AND sync_jobs.due<unixepoch()-86400))`)
			if err != nil {
				return err
			}
		}
	}
	// Upgrade only open jobs from the original scheduler once, without
	// touching successful windows or increasing the three-attempt budget.
	res, err = tx.Exec("INSERT OR IGNORE INTO sync_state VALUES('alias_retry_v1','',unixepoch(),1)")
	if err != nil {
		return err
	}
	n, err = res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		if _, err = tx.Exec("UPDATE sync_jobs SET due=min(due,unixepoch()+10) WHERE state='waiting' AND attempt<3"); err != nil {
			return err
		}
	}
	// Administrative replay: unique run label and up to 25 exact JIDs.
	run := os.Getenv("SYNC_RUN")
	if run != "" {
		if len(run) > 80 {
			return errors.New("invalid run")
		}
		res, err = tx.Exec("INSERT OR IGNORE INTO sync_state VALUES(?, '',unixepoch(),1)", "manual_"+run)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		if err != nil {
			return err
		}
		if n > 0 {
			list := strings.Split(os.Getenv("SYNC_CHATS"), ",")
			if len(list) > 25 {
				return errors.New("too many chats")
			}
			for _, chat := range list {
				chat = strings.TrimSpace(chat)
				if !validChat.MatchString(chat) {
					return errors.New("invalid chat")
				}
				pn, lid := a.pairIDs(context.Background(), chat)
				res, err = tx.Exec(`INSERT INTO sync_jobs SELECT chat_jid,id,0,unixepoch()-1,'queued' FROM messages WHERE chat_jid IN (?,?) ORDER BY timestamp DESC,id DESC LIMIT 1
    ON CONFLICT(chat) DO UPDATE SET anchor=excluded.anchor,attempt=0,due=excluded.due,state='queued'`, pn, lid)
				if err != nil {
					return err
				}
				if size, err := res.RowsAffected(); err != nil || size == 0 {
					return errors.New("no anchor")
				}
			}
		}
	}
	return tx.Commit()
}
func (a *app) historyArrived(chat string, ids ...string) {
	// If a known request ID exists, never acknowledge another attempt or thread.
	var id1, id2 string
	if len(ids) > 1 {
		id1, id2 = ids[0], ids[1]
	}
	pn, lid := a.pairIDs(context.Background(), chat)
	res, err := a.db.Exec(`UPDATE sync_jobs SET state='received' WHERE chat IN (?,?) AND state='waiting'
 AND (NOT EXISTS(SELECT 1 FROM sync_requests WHERE request_id IN (?,?)) OR
 EXISTS(SELECT 1 FROM sync_requests r WHERE r.chat=sync_jobs.chat AND r.anchor=sync_jobs.anchor AND r.attempt=sync_jobs.attempt AND r.request_id IN (?,?)))`, pn, lid, id1, id2, id1, id2)
	if err != nil {
		a.issue(chat, "ack")
		return
	}
	if n, e := res.RowsAffected(); e != nil {
		a.issue(chat, "ack")
	} else if n > 0 {
		log.Print("sync history window observed")
	}
}

func (a *app) recoverOne(request func(types.MessageInfo) error) error {
	return a.dispatchWindow(func(i types.MessageInfo, chat string, attempt int) error { return request(i) })
}
func (a *app) dispatchWindow(request func(types.MessageInfo, string, int) error) error {
	var chat, state string
	var attempt int
	var i types.MessageInfo
	err := a.db.QueryRow("SELECT chat,anchor,attempt,state FROM sync_jobs WHERE state IN ('queued','waiting') AND due<=unixepoch() ORDER BY due,chat LIMIT 1").Scan(&chat, &i.ID, &attempt, &state)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}

	var ts int64
	i.Chat, err = types.ParseJID(chat)
	if err != nil {
		return err
	}
	err = a.db.QueryRow("SELECT timestamp,is_from_me FROM messages WHERE chat_jid=? AND id=?", chat, i.ID).Scan(&ts, &i.IsFromMe)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if attempt >= 3 || err == sql.ErrNoRows {
		res, e := a.db.Exec("UPDATE sync_jobs SET state='failed' WHERE chat=? AND state=? AND anchor=? AND attempt=?", chat, state, i.ID, attempt)
		if e != nil {
			return e
		}
		if n, e := res.RowsAffected(); e != nil {
			return e
		} else if n > 0 {
			a.issue(chat, "window_failed")
		}
		return nil
	}
	i.Timestamp = time.Unix(ts, 0)
	res, err := a.db.Exec("UPDATE sync_jobs SET state='waiting',attempt=attempt+1,due=unixepoch()+? WHERE chat=? AND state=? AND anchor=? AND attempt=?", 120<<attempt, chat, state, i.ID, attempt)
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil || n == 0 {
		return e
	}
	// Use the verified other address on a retry. The anchor and
	// tombstone checks remain tied to the stored chat.
	if state == "waiting" {
		a.observe("window_timeout", chat)
		log.Print("sync retry after timeout")
	}
	if attempt == 1 {
		pn, lid := a.pairIDs(context.Background(), chat)
		if lid != "" && pn != lid {
			alternate := lid
			if chat == lid {
				alternate = pn
			}
			j, parseErr := types.ParseJID(alternate)
			if parseErr != nil {
				return parseErr
			}
			i.Chat = j
			log.Print("sync retry with verified alias")
		}
	}
	if err = request(i, chat, attempt+1); err != nil {
		a.observe("request_retry", chat)
		log.Print("sync request failed, waiting for retry")
	} else {
		log.Print("sync window requested")
	}
	return nil
}

func (a *app) recoveryLoop() {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for range tick.C {
		if !a.client.IsLoggedIn() {
			continue
		}
		if err := a.dispatchWindow(func(i types.MessageInfo, chat string, attempt int) error {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			resp, err := a.client.SendPeerMessage(ctx, a.client.BuildHistorySyncRequest(&i, 50))
			if err == nil && resp.ID != "" {
				if saveErr := a.trackWindow(chat, i.ID, attempt, resp.ID); saveErr != nil {
					a.issue(chat, "request_tracking")
				}
			}
			return err
		}); err != nil {
			a.issue("", "recovery")
		}
	}
}

// Only a response identifier from the transport can associate a batch
// without conversations. Never guess based on timing or queue position.
func (a *app) trackWindow(chat, anchor string, attempt int, id string) error {
	_, err := a.db.Exec(`INSERT INTO sync_requests VALUES(?,?,?,?)
 ON CONFLICT(chat) DO UPDATE SET anchor=excluded.anchor,attempt=excluded.attempt,request_id=excluded.request_id`, chat, anchor, attempt, id)
	return err
}
func (a *app) emptyHistory(original, session string) {
	a.observe("empty_batch", "")
	var chat, anchor string
	var attempt int
	err := a.db.QueryRow(`SELECT min(r.chat),min(r.anchor),min(r.attempt)
 FROM sync_requests r JOIN sync_jobs j ON j.chat=r.chat AND j.anchor=r.anchor AND j.attempt=r.attempt
 WHERE r.request_id IN (?,?) AND r.request_id<>'' AND j.state='waiting' HAVING count(*)=1`, original, session).Scan(&chat, &anchor, &attempt)
	if err == sql.ErrNoRows {
		a.observe("empty_unmatched", "")
		log.Print("sync empty history without a unique matching request")
		return
	}
	if err != nil {
		a.issue("", "empty_lookup")
		return
	}
	pn, lid := a.pairIDs(context.Background(), chat)
	if attempt == 1 && lid != "" && pn != lid {
		// Keep the delayed retry using the other address.
		a.observe("empty_before_alias", chat)
		return
	}
	res, err := a.db.Exec("UPDATE sync_jobs SET state='empty' WHERE chat=? AND anchor=? AND attempt=? AND state='waiting'", chat, anchor, attempt)
	if err != nil {
		a.issue(chat, "empty_update")
		return
	}
	if n, e := res.RowsAffected(); e != nil {
		a.issue(chat, "empty_update")
	} else if n > 0 {
		a.observe("window_empty", chat)
		log.Print("sync window empty; coverage unconfirmed")
	}
}

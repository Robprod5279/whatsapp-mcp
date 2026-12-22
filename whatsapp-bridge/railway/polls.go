package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"os"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	wa "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// Additive migration. The old binary ignores these tables on rollback.
func migratePolls(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`
 CREATE TABLE IF NOT EXISTS polls(
 chat TEXT, id TEXT, title TEXT, author TEXT, created INTEGER, max_choices INTEGER,
 anonymous INTEGER, synced INTEGER, chat_name TEXT, PRIMARY KEY(chat,id));
 CREATE INDEX IF NOT EXISTS polls_recent ON polls(created DESC);
 CREATE TABLE IF NOT EXISTS poll_options(
 chat TEXT,poll TEXT,pos INTEGER,label TEXT,hash BLOB,PRIMARY KEY(chat,poll,pos));
 CREATE TABLE IF NOT EXISTS poll_events(
 chat TEXT,poll TEXT,event TEXT,voter TEXT,ms INTEGER,choices BLOB,pending BLOB,
 received INTEGER,retry INTEGER DEFAULT 0,PRIMARY KEY(chat,poll,event));
 CREATE INDEX IF NOT EXISTS poll_retry ON poll_events(retry) WHERE pending IS NOT NULL;
 CREATE TABLE IF NOT EXISTS poll_history(chat TEXT PRIMARY KEY, anchor TEXT,requested INTEGER);`)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func pollBody(m *wa.Message) *wa.PollCreationMessage {
	for _, p := range []*wa.PollCreationMessage{m.GetPollCreationMessage(), m.GetPollCreationMessageV2(), m.GetPollCreationMessageV3(), m.GetPollCreationMessageV5(), m.GetPollCreationMessageV6()} {
		if p != nil {
			return p
		}
	}
	if inner := m.GetPollCreationMessageV4().GetMessage(); inner != nil && inner.GetPollCreationMessageV4() == nil {
		return pollBody(inner)
	}
	return nil
}

func (a *app) recordPoll(m *events.Message, name string) error {
	p, u, w := pollBody(m.Message), m.Message.GetPollUpdateMessage(), m.SourceWebMsg
	if p == nil && u == nil {
		return nil
	}
	if m.IsViewOnce || m.IsEphemeral || w.GetEphemeralDuration() != 0 || w.GetEphemeralExpirationTimestamp() != 0 || p.GetContextInfo().GetExpiration() != 0 {
		return nil
	}
	i := m.Info
	chat, id, sender := i.Chat.ToNonAD().String(), i.ID, i.Sender.ToNonAD().String()
	if !validChat.MatchString(chat) || id == "" {
		return nil
	}
	if u != nil {
		key := u.GetPollCreationMessageKey()
		if key.GetID() == "" || u.GetVote() == nil || sender == "" {
			return nil
		}
		ms := u.GetSenderTimestampMS()
		if ms <= 0 {
			ms = i.Timestamp.UnixMilli()
		}
		raw, err := proto.Marshal(u)
		if err != nil {
			return err
		}
		var v *wa.PollVoteMessage
		if a.client != nil && a.client.Store != nil && a.client.Store.MsgSecrets != nil {
			v, _ = a.client.DecryptPollVote(context.Background(), m)
		}
		return a.voteEvent(chat, key.GetID(), id, sender, ms, v, raw)
	}
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO polls VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(chat,id) DO UPDATE SET synced=excluded.synced,chat_name=coalesce(nullif(excluded.chat_name,''),chat_name)`, chat, id, p.GetName(), sender, i.Timestamp.Unix(), p.GetSelectableOptionsCount(), p.GetHideParticipantName(), time.Now().Unix(), name)
	if err != nil {
		return err
	}
	for pos, o := range p.GetOptions() {
		label := o.GetOptionName()
		if _, err = tx.Exec("INSERT OR IGNORE INTO poll_options VALUES(?,?,?,?,?)", chat, id, pos, label, whatsmeow.HashPollOptions([]string{label})[0]); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if name == "" && i.IsGroup && w == nil && a.client != nil && a.client.IsLoggedIn() {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if g, e := a.client.GetGroupInfo(ctx, i.Chat); e == nil && g != nil && g.Name != "" {
				a.db.ExecContext(ctx, "UPDATE polls SET chat_name=? WHERE chat=? AND chat_name=''", g.Name, chat)
			}
		}()
	}
	for _, update := range w.GetPollUpdates() {
		k := update.GetPollUpdateMessageKey()
		voter := k.GetParticipant()
		if k.GetFromMe() {
			if a.client != nil && a.client.Store != nil && a.client.Store.ID != nil {
				voter = a.client.Store.ID.ToNonAD().String()
			} else {
				voter = ""
			}
		} else if !i.IsGroup && k != nil && k.FromMe != nil {
			voter = chat
		}
		if j, e := types.ParseJID(voter); e == nil {
			voter = j.ToNonAD().String()
		} else {
			voter = ""
		}
		ms := update.GetSenderTimestampMS()
		if ms <= 0 {
			ms = update.GetServerTimestampMS()
		}
		event := k.GetID()
		if event == "" {
			b, _ := proto.Marshal(update)
			event = "history-" + digest(string(b))
		}
		if err = a.voteEvent(chat, id, event, voter, ms, update.GetVote(), nil); err != nil {
			return err
		}
	}
	return nil
}

// NULL choices means unavailable. An encoded empty selection is a withdrawal.
// Keep event IDs and resolve identities at read time as LID mappings can arrive later.
func (a *app) voteEvent(chat, poll, event, voter string, ms int64, v *wa.PollVoteMessage, raw []byte) error {
	var choices []byte
	if v != nil {
		choices, _ = json.Marshal(v.GetSelectedOptions())
		raw = nil
	}
	_, err := a.db.Exec(`INSERT INTO poll_events VALUES(?,?,?,?,?,?,?,?,0)
 ON CONFLICT(chat,poll,event) DO UPDATE SET
 choices=coalesce(poll_events.choices,excluded.choices),
 pending=CASE WHEN coalesce(poll_events.choices,excluded.choices) IS NULL THEN coalesce(poll_events.pending,excluded.pending) END,
 voter=coalesce(nullif(poll_events.voter,''),excluded.voter),
 ms=CASE WHEN poll_events.ms<=0 THEN excluded.ms ELSE poll_events.ms END,
 received=excluded.received`, chat, poll, event, voter, ms, choices, raw, time.Now().Unix())
	return err
}

func (a *app) retryVotes() {
	for {
		a.retryBatch()
		time.Sleep(time.Minute)
	}
}
func (a *app) retryBatch() {
	if a.client == nil || a.client.Store == nil || a.client.Store.MsgSecrets == nil {
		return
	}
	rows, err := a.db.Query("SELECT chat,poll,event,voter,ms,pending FROM poll_events WHERE pending IS NOT NULL ORDER BY retry LIMIT 100")
	if err != nil {
		a.issue("", "votes_query")
		return
	}
	type item struct {
		chat, poll, id, voter string
		ms                    int64
		raw                   []byte
	}
	var batch []item
	for rows.Next() {
		var r item
		if rows.Scan(&r.chat, &r.poll, &r.id, &r.voter, &r.ms, &r.raw) == nil {
			batch = append(batch, r)
		} else { log.Print("sync error vote_scan");a.monitor.failures.Add(1) }
	}
	rows.Close()
	if rows.Err()!=nil {a.issue("","vote_rows")}
	for _, r := range batch {
		u := new(wa.PollUpdateMessage)
		if proto.Unmarshal(r.raw, u) != nil {
			a.issue(r.chat,"vote_decode")
			continue
		}
		m := &events.Message{Message: &wa.Message{PollUpdateMessage: u}}
		m.Info.Chat, _ = types.ParseJID(r.chat)
		m.Info.Sender, _ = types.ParseJID(r.voter)
		m.Info.ID = r.id
		m.Info.IsGroup = m.Info.Chat.Server == types.GroupServer
		v, err := a.client.DecryptPollVote(context.Background(), m)
		if err == nil {
			if a.voteEvent(r.chat, r.poll, r.id, r.voter, r.ms, v, nil)!=nil {a.issue(r.chat,"vote_write")}
		} else {
			if _,e:=a.db.Exec("UPDATE poll_events SET retry=? WHERE chat=? AND poll=? AND event=? AND pending IS NOT NULL", time.Now().Unix(), r.chat, r.poll, r.id);e!=nil{a.issue(r.chat,"vote_retry")}
		}
	}
}

// Optional, once per configured chat. Peer protocol only, never a chat send.
// The phone can return at most a window BEFORE a known message.
func (a *app) pollHistory() {
	for _, chat := range strings.Split(os.Getenv("POLL_HISTORY_CHATS"), ",") {
		chat = strings.TrimSpace(chat)
		if !validChat.MatchString(chat) {
			continue
		}
		var i types.MessageInfo
		var ts int64
		i.Chat, _ = types.ParseJID(chat)
		if a.db.QueryRow("SELECT id,is_from_me,timestamp FROM messages WHERE chat_jid=? ORDER BY timestamp DESC LIMIT 1", chat).Scan(&i.ID, &i.IsFromMe, &ts) != nil {
			continue
		}
		i.Timestamp = time.Unix(ts, 0)
		res, err := a.db.Exec("INSERT OR IGNORE INTO poll_history VALUES(?,?,?)", chat, i.ID, time.Now().Unix())
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, err = a.client.SendPeerMessage(ctx, a.client.BuildHistorySyncRequest(&i, 50))
		cancel()
		if err != nil {
			a.db.Exec("DELETE FROM poll_history WHERE chat=?", chat)
			a.issue(chat,"poll_history")
		} else {
			log.Print("Poll history requested")
		}
	}
}

package main

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	wa "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const group = "123456789@g.us"
const voterPN = "12025550123@s.whatsapp.net"
const voterLID = "987654321@lid"

func fakePoll(id string, max int) *events.Message {
	m := &events.Message{}
	m.Info.Chat, _ = types.ParseJID(group)
	m.Info.Sender, _ = types.ParseJID("12025550122@s.whatsapp.net")
	m.Info.IsGroup = true
	m.Info.ID = id
	m.Info.Timestamp = time.Unix(1700000000, 0)
	m.Message = (&whatsmeow.Client{}).BuildPollCreation("Synthetic question", []string{"A", "B"}, max)
	return m
}
func fakeApp(t *testing.T) *app {
	t.Helper()
	j, _ := types.ParseJID(voterPN)
	a := &app{db: openStore(t.TempDir() + "/test.db"), client: &whatsmeow.Client{Store: &store.Device{ID: &j, LIDs: linkedTest{}, Contacts: contactFixture{entries: map[types.JID]types.ContactInfo{j: {FullName: "Example Person"}}}}}}
	t.Cleanup(func() { a.db.Close() })
	if e := a.initMemory(testKey, ""); e != nil {
		t.Fatal(e)
	}
	return a
}
func result(t *testing.T, a *app) report {
	t.Helper()
	r, e := a.pollReport(t.Context(), pollKey{Chat: group, ID: "p"})
	if e != nil {
		t.Fatal(e)
	}
	return r
}
func TestVoteLedger(t *testing.T) {
	a := fakeApp(t)
	cast := func(id, voter string, ms int64, labels ...string) {
		t.Helper()
		if e := a.voteEvent(group, "p", id, voter, ms, &wa.PollVoteMessage{SelectedOptions: whatsmeow.HashPollOptions(labels)}, nil); e != nil {
			t.Fatal(e)
		}
	}
	cast("first", voterLID, 100, "A")
	if _, e := a.pollReport(t.Context(), pollKey{Chat: group, ID: "p"}); e == nil {
		t.Fatal("orphan")
	}
	a.record(fakePoll("p", 0), "Synthetic")
	r := result(t, a)
	if *r.Unique != 1 || *r.Options[0].Count != 1 || r.Votes[0].Voter.Name != "Example Person" {
		t.Fatal(r)
	}
	cast("later", voterPN, 300, "A", "B")
	cast("later", voterPN, 300, "A", "B")
	cast("middle", voterLID, 200, "B")
	cast("other", "12025550124@s.whatsapp.net", 250, "B")
	r = result(t, a)
	if *r.Unique != 2 || *r.Options[1].Count != 2 || len(r.Changes) != 4 || !r.Poll.Multiple {
		t.Fatal(r)
	}
	cast("withdraw", voterLID, 400)
	cast("old", voterPN, 350, "A")
	r = result(t, a)
	if *r.Unique != 1 || *r.Options[0].Count != 0 || r.Votes[0].State != "withdrawn" {
		t.Fatal(r)
	}
	cast("unknown", voterPN, 500, "X")
	r = result(t, a)
	if r.Unknown != 1 || r.Votes[0].State != "unknown" {
		t.Fatal(r)
	}
}

type secretFixture struct {
	store.MsgSecretStore
	key []byte
}

func (s *secretFixture) GetMessageSecret(_ context.Context, _, sender types.JID, _ types.MessageID) ([]byte, types.JID, error) {
	return s.key, sender, nil
}
func TestEncryptedRetryRestart(t *testing.T) {
	a := fakeApp(t)
	p := fakePoll("p", 1)
	keys := &secretFixture{key: []byte(strings.Repeat("x", 32))}
	a.client.Store.MsgSecrets = keys
	u, e := a.client.EncryptPollVote(t.Context(), &p.Info, &wa.PollVoteMessage{SelectedOptions: whatsmeow.HashPollOptions([]string{"B"})})
	if e != nil {
		t.Fatal(e)
	}
	m := &events.Message{Info: p.Info, Message: &wa.Message{PollUpdateMessage: u}}
	m.Info.ID = "vote"
	m.Info.Sender = *a.client.Store.ID
	key := keys.key
	keys.key = nil
	a.record(m, "")
	a.record(p, "")
	if r := result(t, a); r.Unique != nil || r.Unknown != 1 {
		t.Fatal(r)
	}
	var seq int
	var db, path string
	if e = a.db.QueryRow("PRAGMA database_list").Scan(&seq, &db, &path); e != nil {
		t.Fatal(e)
	}
	a.db.Close()
	a.db = openStore(path)
	if e = a.initMemory(testKey, ""); e != nil {
		t.Fatal(e)
	}
	keys.key = key
	a.retryBatch()
	if r := result(t, a); r.Unknown != 0 || *r.Options[1].Count != 1 || r.Poll.Multiple {
		t.Fatal(r)
	}
	a.record(m, "")
	if r := result(t, a); len(r.Changes) != 1 {
		t.Fatal(r)
	}
}
func TestHistoryPrivacySearch(t *testing.T) {
	a := fakeApp(t)
	m := fakePoll("p", 1)
	m.Message = &wa.Message{PollCreationMessageV3: m.Message.GetPollCreationMessage()}
	m.SourceWebMsg = &waWeb.WebMessageInfo{PollUpdates: []*waWeb.PollUpdate{{PollUpdateMessageKey: &waCommon.MessageKey{ID: new("v"), Participant: new(voterLID)}, SenderTimestampMS: new(int64(2500)), Vote: &wa.PollVoteMessage{SelectedOptions: whatsmeow.HashPollOptions([]string{"A"})}}}}
	a.record(m, "Example Sporting")
	a.record(m, "Example Sporting")
	if r := result(t, a); *r.Unique != 1 || len(r.Changes) != 1 {
		t.Fatal(r)
	}
	a.record(fakePoll("two", 1), "Example Sporting")
	m = fakePoll("secret", 1)
	m.IsEphemeral = true
	a.record(m, "")
	m.IsEphemeral = false
	m.IsViewOnce = true
	a.record(m, "")
	q := pollQuery{Chat: "Sporting", Search: "question", Start: "2023-11-14", End: "2023-11-14", Limit: 1}
	page, e := a.listPolls(t.Context(), q)
	if e != nil || page.Total != 2 || len(page.Items) != 1 || !page.More {
		t.Fatal(page, e)
	}
	q.Offset = 1
	next, e := a.listPolls(t.Context(), q)
	if e != nil || next.More || next.Items[0].ID == page.Items[0].ID {
		t.Fatal(next, e)
	}
	a.save("123456780@g.us", "Example Sporting Two", "1", "", "hello", 123, false)
	page, e = a.listPolls(t.Context(), q)
	if e != nil || len(page.Candidates) != 2 || len(page.Items) != 0 {
		t.Fatal(page, e)
	}
}
func TestMigrationPreservesLegacy(t *testing.T) {
	path := t.TempDir() + "/legacy.db"
	db, e := sql.Open("sqlite3", path)
	if e != nil {
		t.Fatal(e)
	}
	_, e = db.Exec("CREATE TABLE messages(chat_jid TEXT,id TEXT,sender TEXT,content TEXT,timestamp INTEGER,is_from_me BOOLEAN,PRIMARY KEY(chat_jid,id)); INSERT INTO messages VALUES('a','1','b','legacy',1,0)")
	if e != nil {
		t.Fatal(e)
	}
	db.Close()
	db = openStore(path)
	defer db.Close()
	if e = migratePolls(db); e != nil {
		t.Fatal(e)
	}
	var s string
	if db.QueryRow("SELECT content FROM messages").Scan(&s) != nil || s != "legacy" {
		t.Fatal(s)
	}
}

func TestHistorySyncAnonymous(t *testing.T) {
	a := fakeApp(t)
	m := fakePoll("p", 1)
	m.Message.PollCreationMessage.HideParticipantName = new(true)
	web := &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: new("p"), Participant: new(m.Info.Sender.String())}, Message: m.Message, MessageTimestamp: new(uint64(1700000000)), PollUpdates: []*waWeb.PollUpdate{{PollUpdateMessageKey: &waCommon.MessageKey{ID: new("v"), Participant: new(voterPN)}, SenderTimestampMS: new(int64(2500)), Vote: &wa.PollVoteMessage{SelectedOptions: whatsmeow.HashPollOptions([]string{"A"})}}}}
	a.event(&events.HistorySync{Data: &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{{ID: new(group), Messages: []*waHistorySync.HistorySyncMsg{{Message: web}}}}}})
	r := result(t, a)
	if !r.Poll.Anonymous || len(r.Votes)+len(r.Changes)+len(r.Options[0].Voters) != 0 || *r.Options[0].Count != 1 {
		t.Fatal(r)
	}
}

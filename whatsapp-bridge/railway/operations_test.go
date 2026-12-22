package main

import (
	"context"
	"go.mau.fi/whatsmeow"
	wa "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"sync/atomic"
	"testing"
)

func TestSendRaceAndRepeat(t *testing.T) {
	a := fakeApp(t)
	a.save(group, "Test", "seed", "someone", "seed", 10, false)
	var calls atomic.Int32
	a.send = func(_ context.Context, j types.JID, body, id string) (string, error) {
		calls.Add(1)
		a.save(j.String(), "", id, "moi", body, 100, true)
		return id, nil
	}
	in := Send{Chat: group, Text: "test", Key: "first", Confirmed: true}
	replies := make(chan Receipt, 12)
	for range 12 {
		go func() { _, r, _ := a.deliver(t.Context(), nil, in); replies <- r }()
	}
	var id string
	for range 12 {
		r := <-replies
		if r.ID == "" || (id != "" && id != r.ID) || r.Verified {
			t.Fatal(r)
		}
		id = r.ID
	}
	_, r, e := a.sendStatus(t.Context(), nil, StatusInput{id})
	if e != nil || r.Status != "accepted" || !r.Indexed || calls.Load() != 1 {
		t.Fatal(e, r)
	}
	in.Key = "different"
	_, r, _ = a.deliver(t.Context(), nil, in)
	if !r.Replay || calls.Load() != 1 {
		t.Fatal(r)
	}
	in.Key = "first"
	in.Text = "other"
	_, r, _ = a.deliver(t.Context(), nil, in)
	if r.Status != "blocked" || calls.Load() != 1 {
		t.Fatal(r)
	}
	in.Key = "repeat"
	in.Text = "test"
	in.Repeat = id
	_, r, _ = a.deliver(t.Context(), nil, in)
	if r.ID == id || calls.Load() != 2 {
		t.Fatal(r)
	}
	_, r, _ = a.deliver(t.Context(), nil, in)
	if !r.Replay || calls.Load() != 2 {
		t.Fatal(r)
	}
}

func TestTimeoutRestartHistory(t *testing.T) {
	path := t.TempDir() + "/inbox"
	a := &app{db: openStore(path)}
	check(a.initMemory(testKey, ""))
	a.save(group, "Test", "seed", "someone", "seed", 10, false)
	in := Send{Chat: group, Text: "test", Confirmed: true}
	a.send = func(_ context.Context, _ types.JID, _, id string) (string, error) {
		return "actual", context.DeadlineExceeded
	}
	_, r, e := a.deliver(t.Context(), nil, in)
	if e != nil || r.ID != "actual" || r.Status != "uncertain" || r.Reason != context.DeadlineExceeded.Error() {
		t.Fatal(r, e)
	}
	a.db.Close()
	a.db = openStore(path)
	defer a.db.Close()
	a.send = func(context.Context, types.JID, string, string) (string, error) { t.Fatal("duplicate"); return "", nil }
	in.Repeat = r.ID
	in.Key = "new"
	_, r, e = a.deliver(t.Context(), nil, in)
	if e != nil || !r.Replay || r.Status != "uncertain" {
		t.Fatal(e, r)
	}
	j, _ := types.ParseJID(group)
	msg := &events.Message{Message: &wa.Message{Conversation: &in.Text}}
	msg.Info.Chat = j
	msg.Info.IsFromMe = true
	msg.Info.ID = r.ID
	a.record(msg, "Test")
	_, r, e = a.sendStatus(t.Context(), nil, StatusInput{r.ID})
	if e != nil || !r.Verified || !r.Indexed || r.AcceptedByServer || r.Status != "verified" {
		t.Fatal(r, e)
	}
}

func TestVoiceAndReadback(t *testing.T) {
	a := fakeApp(t)
	ctx := context.WithValue(t.Context(), deletionOwner{}, "owner")
	a.save(group, "Test", "one", "moi", "test", 100, true)
	a.deletion.remote = func(context.Context, DeletionRequest, deleteItem) error { return nil }
	q := DeletionRequest{group, "messages", "me", []string{"one"}}
	_, first, _ := a.prepareDeletion(ctx, nil, DeletionRequest{group, "clear", "me", nil})
	_, v, _ := a.prepareDeletion(ctx, nil, q)
	reply := "Oui, je confirme la suppression pour moi."
	if _, _, e := a.confirmDeletion(ctx, nil, Confirmation{first.Token, reply, true}); e == nil {
		t.Fatal("stale")
	}
	if _, _, e := a.confirmDeletion(ctx, nil, Confirmation{v.Token, reply + " non", true}); e == nil {
		t.Fatal("ambiguous")
	}
	if _, e := a.db.Exec("CREATE TRIGGER skip BEFORE DELETE ON messages BEGIN SELECT RAISE(IGNORE); END"); e != nil {
		t.Fatal(e)
	}
	_, r, e := a.confirmDeletion(ctx, nil, Confirmation{v.Token, reply, true})
	if e != nil || r.LocalVerified || r.Verified || !r.AcceptedByServer || r.Local != 0 || r.Status != "accepted_local_unverified" {
		t.Fatal(e, r)
	}
}

func TestDeleteChatPreservesContact(t *testing.T) {
	a := fakeApp(t)
	ctx := context.WithValue(t.Context(), deletionOwner{}, "owner")
	_, entry, e := a.put(ctx, "", MemoryInput{Kind: "contact", Text: "Example", Phone: "+12025550100"})
	if e != nil {
		t.Fatal(e)
	}
	a.save(entry.jid(), "Example", "one", "moi", "test", 100, true)
	a.deletion.remote = func(context.Context, DeletionRequest, deleteItem) error { return nil }
	_, v, e := a.prepareDeletion(ctx, nil, DeletionRequest{entry.jid(), "delete_chat", "me", nil})
	if e != nil {
		t.Fatal(e)
	}
	_, r, e := a.confirmDeletion(ctx, nil, Confirmation{v.Token, v.Phrase, true})
	if e != nil || !r.LocalVerified || r.Verified || !r.AcceptedByServer {
		t.Fatal(r, e)
	}
	countRows(t, a, "chats", 0)
	b, e := a.loadBook(ctx, a.db)
	if c, ok := b.contact("Example"); e != nil || !ok || c.ID != entry.ID {
		t.Fatal("missing contact")
	}
}

func TestRejectedSend(t *testing.T) {
	a := fakeApp(t)
	a.save(group, "Test", "seed", "someone", "seed", 10, false)
	a.send = func(_ context.Context, _ types.JID, _, id string) (string, error) {
		return id, whatsmeow.ErrServerReturnedError
	}
	_, r, e := a.deliver(t.Context(), nil, Send{Chat: group, Text: "test", Confirmed: true})
	if e != nil || r.Status != "rejected" || r.Reason == "" || r.AcceptedByServer || r.Verified {
		t.Fatal(r, e)
	}
}

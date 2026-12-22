package main

import (
	"context"
	"errors"
	"go.mau.fi/whatsmeow/appstate"
	"testing"
	"time"
)

func countRows(t *testing.T, a *app, table string, want int) {
	t.Helper()
	var n int
	if e := a.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); e != nil || n != want {
		t.Fatalf("%s got %d want %d: %v", table, n, want, e)
	}
}

func TestConfirmDeletion(t *testing.T) {
	a := fakeApp(t)
	ctx := context.WithValue(t.Context(), deletionOwner{}, "owner")
	a.save(group, "Example", "1", voterPN, "fiction", 100, false)
	q := DeletionRequest{group, "messages", "me", []string{"1"}}
	calls := 0
	a.deletion.remote = func(_ context.Context, q DeletionRequest, x deleteItem) error {
		calls++
		patch, e := deletionPatch(q, x)
		if e != nil || patch.Mutations[0].Index[0] != appstate.IndexDeleteMessageForMe || !patch.Mutations[0].Value.DeleteMessageForMeAction.GetDeleteMedia() {
			t.Fatal(patch, e)
		}
		return nil
	}
	for _, bad := range []DeletionRequest{{"Example", "clear", "me", nil}, {group, "messages", "everyone", q.IDs}, {group, "messages", "me", []string{"1", "1"}}, {group, "delete_chat", "everyone", nil}, {group, "messages", "me", nil}, {group, "messages", "me", []string{"1", "unknown"}}} {
		if _, _, e := a.prepareDeletion(ctx, nil, bad); e == nil {
			t.Fatal(bad)
		}
	}
	_, v, e := a.prepareDeletion(ctx, nil, q)
	if e != nil {
		t.Fatal(e)
	}
	c := Confirmation{v.Token, v.Phrase, true}
	for _, bad := range []Confirmation{{v.Token, v.Phrase, false}, {v.Token, "oui", true}, {"wrong", v.Phrase, true}} {
		if _, _, e = a.confirmDeletion(ctx, nil, bad); e == nil {
			t.Fatal("invalid")
		}
	}
	if _, _, e = a.confirmDeletion(t.Context(), nil, c); e == nil {
		t.Fatal("owner")
	}
	if _, e = a.db.Exec("UPDATE deletion_requests SET expires_ms=?", time.Now().Add(-time.Minute).UnixMilli()); e != nil {
		t.Fatal(e)
	}
	if _, _, e = a.confirmDeletion(ctx, nil, c); e == nil || calls != 0 {
		t.Fatal("expired")
	}
	_, v, e = a.prepareDeletion(ctx, nil, q)
	if e != nil {
		t.Fatal(e)
	}
	c.Phrase = v.Phrase
	c.Token = v.Token
	if _, r, e := a.confirmDeletion(ctx, nil, c); e != nil || r.Local != 1 {
		t.Fatal(r, e)
	}
	if _, _, e = a.confirmDeletion(ctx, nil, c); e == nil || calls != 1 {
		t.Fatal("replay")
	}
	countRows(t, a, "messages", 0)
}

func TestDeleteConversation(t *testing.T) {
	for _, action := range []string{"clear", "delete_chat"} {
		t.Run(action, func(t *testing.T) {
			a := fakeApp(t)
			ctx := context.WithValue(t.Context(), deletionOwner{}, "owner")
			q := DeletionRequest{group, action, "me", nil}
			seed := func() {
				addDoc(a, "doc", "synthetic.txt", "text/plain", []byte("abc"))
				a.record(fakePoll("poll", 1), "Example")
				if e := a.voteEvent(group, "poll", "vote", voterPN, 1, nil, []byte("fake")); e != nil {
					t.Fatal(e)
				}
				if _, e := a.db.Exec("INSERT INTO media_chunks VALUES(?,?,0,?)", group, "doc", []byte("abc")); e != nil {
					t.Fatal(e)
				}
			}
			seed()
			_, v, e := a.prepareDeletion(ctx, nil, q)
			if e != nil || v.Attachments != 1 || v.Polls != 1 {
				t.Fatal(v, e)
			}
			a.save(group, "Example", "new", voterPN, "test", 1800000000, false)
			calls := 0
			a.deletion.remote = func(_ context.Context, q DeletionRequest, x deleteItem) error {
				calls++
				patch, e := deletionPatch(q, x)
				if e != nil || x.ID != "new" {
					t.Fatal(x, e)
				}
				m := patch.Mutations[0]
				if action == "clear" && m.Value.GetClearChatAction().GetMessageRange().GetLastMessageTimestamp() != x.ts || action == "delete_chat" && m.Value.GetDeleteChatAction() == nil {
					t.Fatal(m)
				}
				return nil
			}
			if _, _, e = a.confirmDeletion(ctx, nil, Confirmation{v.Token, v.Phrase, true}); e == nil || calls != 0 {
				t.Fatal("changed")
			}
			_, v, e = a.prepareDeletion(ctx, nil, q)
			if e != nil {
				t.Fatal(e)
			}
			_, r, e := a.confirmDeletion(ctx, nil, Confirmation{v.Token, v.Phrase, true})
			if e != nil || r.Local != 3 || calls != 1 {
				t.Fatal(r, e)
			}
			seed()
			for _, table := range []string{"messages", "media_chunks", "attachments", "polls", "poll_options", "poll_events"} {
				countRows(t, a, table, 0)
			}
			want := 0
			if action == "clear" {
				want = 1
			}
			countRows(t, a, "chats", want)
			countRows(t, a, "owner_memory", 1)
			a.save(group, "Example", "future", voterPN, "later", 1800000001, false)
			countRows(t, a, "messages", 1)
		})
	}
}

func TestPartialRevoke(t *testing.T) {
	a := fakeApp(t)
	ctx := context.WithValue(t.Context(), deletionOwner{}, "owner")
	for i, id := range []string{"1", "2"} {
		a.save(group, "Example", id, "moi", "test", 100+int64(i), true)
	}
	a.deletion.remote = func(_ context.Context, q DeletionRequest, x deleteItem) error {
		if q.Scope != "everyone" || !x.Mine {
			t.Fatal(q)
		}
		if x.ID == "1" {
			return errors.New("offline")
		}
		return nil
	}
	_, v, e := a.prepareDeletion(ctx, nil, DeletionRequest{group, "messages", "everyone", []string{"1", "2"}})
	if e != nil {
		t.Fatal(e)
	}
	_, r, e := a.confirmDeletion(ctx, nil, Confirmation{v.Token, v.Phrase, true})
	if e != nil || r.Local != 1 || len(r.Accepted) != 1 || r.Accepted[0] != "2" {
		t.Fatal(r, e)
	}
	countRows(t, a, "messages", 1)
}

func TestRollbackAfterAcknowledgement(t *testing.T) {
	a := fakeApp(t)
	a.save(group, "Example", "1", voterPN, "fixture", 100, false)
	ctx := context.WithValue(t.Context(), deletionOwner{}, "owner")
	_, v, e := a.prepareDeletion(ctx, nil, DeletionRequest{group, "clear", "me", nil})
	if e != nil {
		t.Fatal(e)
	}
	a.deletion.remote = func(context.Context, DeletionRequest, deleteItem) error { return nil }
	if _, e = a.db.Exec("CREATE TRIGGER broken BEFORE DELETE ON messages BEGIN SELECT RAISE(ABORT,'disk error'); END"); e != nil {
		t.Fatal(e)
	}
	_, r, e := a.confirmDeletion(ctx, nil, Confirmation{v.Token, v.Phrase, true})
	if e != nil || len(r.Accepted) != 1 || r.Local != 0 {
		t.Fatal(r, e)
	}
	countRows(t, a, "removed", 0)
	countRows(t, a, "messages", 1)
}

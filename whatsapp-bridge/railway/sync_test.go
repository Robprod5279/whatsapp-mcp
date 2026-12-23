package main

import (
	"errors"
	wa "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"testing"
	"time"
)

func TestEditedCaptionReplay(t *testing.T) {
	a := fakeApp(t)
	m := fakePoll("original", 1)
	m.Message = &wa.Message{ImageMessage: &wa.ImageMessage{Caption: new("avant"), FileLength: new(uint64(82000))}}
	a.record(m, "")
	raw := a.client.BuildEdit(m.Info.Chat, "original", &wa.Message{ImageMessage: &wa.ImageMessage{Caption: new("nouvelle légende")}})
	edit := (&events.Message{RawMessage: raw, Info: m.Info}).UnwrapRaw()
	edit.Info.ID = "edit_event"
	edit.Info.Timestamp = m.Info.Timestamp.Add(time.Minute)
	a.record(edit, "")
	a.record(edit, "")
	a.record(m, "")
	_, r, e := a.read(t.Context(), Query{Chat: group, Search: "nouvelle legende", Start: "2023-11-14", End: "2023-11-14"}, false)
	if e != nil || r.Total != 1 || r.Items[0].ID != "original" || r.Items[0].Time != stamp(m.Info.Timestamp.Unix()) || r.Items[0].Edited == "" || r.Items[0].Attachment.Size != 82000 {
		t.Fatal(r, e)
	}
	if got := get(t, a, "original", "", "inaccessible"); got.Caption != "nouvelle légende" {
		t.Fatal(got)
	}
	countRows(t, a, "messages", 1)
	countRows(t, a, "sync_versions", 1)
}
func TestUnknownAndAliasReplay(t *testing.T) {
	a := fakeApp(t)
	a.save(voterPN, "", "one", "s", "same", 123, false)
	a.save(voterLID, "", "one", "s", "same", 123, false)
	a.save("32400000123@s.whatsapp.net", "Unlisted Example", "one", "s", "same", 124, true)
	for key, want := range map[string]int{"": 2, "0400 00 01 23": 1, "Unlisted Example": 1, voterLID: 1, voterPN: 1, "missing": 0} {
		_, r, e := a.read(t.Context(), Query{Chat: key, Search: "same"}, false)
		if e != nil || r.Total != want || r.Coverage == "" || r.Whole == nil && want != 0 {
			t.Fatal(key, r, e)
		}
	}
	for day, hours := range map[string]int64{"2026-03-29": 23, "2026-10-25": 25} {
		l, h, e := messageRange(Query{Start: day, End: day})
		if e != nil || h-l != hours*3600 {
			t.Fatal(day, l, h, e)
		}
	}
}
func TestRecoverOffline(t *testing.T) {
	t.Setenv("SYNC_RUN", "")
	a := fakeApp(t)
	a.save(group, "", "anchor", "s", "out", 10, true)
	a.event(&events.Disconnected{})
	if err := a.planRecovery(); err != nil {
		t.Fatal(err)
	}
	calls := 0
	attempt := func(i types.MessageInfo) error {
		calls++
		if !i.IsFromMe || i.ID != "anchor" || i.Chat.String() != group {
			t.Fatal(i)
		}
		if calls == 1 {
			return errors.New("offline")
		}
		a.save(group, "", "old", "s", "in", 5, false)
		a.historyArrived(group)
		return nil
	}
	for range 3 {
		if _, err := a.db.Exec("UPDATE sync_jobs SET due=0"); err != nil {
			t.Fatal(err)
		}
		if err := a.recoverOne(attempt); err != nil {
			t.Fatal(err)
		}
	}
	a.auditIndex()
	_, r, err := a.syncStatus(t.Context(), nil, syncInput{Chat: group})
	if err != nil || calls != 2 || r.Pending != 0 || r.Errors != 0 || r.Retries != 1 || r.Check == "" || r.Complete || r.Indexed == "" {
		t.Fatal(calls, r, err)
	}
	countRows(t, a, "messages", 2)
}

func TestAliasRecovery(t *testing.T) {
	t.Setenv("SYNC_RUN", "")
	a := fakeApp(t)
	a.save(voterLID, "", "same", voterLID, "first", 100, false)
	a.save(voterPN, "", "same", voterPN, "first", 100, false)
	countRows(t, a, "messages", 1)
	if err := a.planRecovery(); err != nil {
		t.Fatal(err)
	}
	var seen []string
	for range 2 {
		if _, err := a.db.Exec("UPDATE sync_jobs SET due=0"); err != nil {
			t.Fatal(err)
		}
		if err := a.recoverOne(func(i types.MessageInfo) error {
			seen = append(seen, i.Chat.String())
			if i.ID != "same" || i.IsFromMe || i.Timestamp.Unix() != 100 {
				t.Fatal(i)
			}
			if len(seen) == 2 {
				a.historyArrived(i.Chat.String())
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 2 || seen[0] != voterLID || seen[1] != voterPN {
		t.Fatal(seen)
	}
	var state string
	if err := a.db.QueryRow("SELECT state FROM sync_jobs").Scan(&state); err != nil || state != "received" {
		t.Fatal(state, err)
	}
}

func TestNoBlindReplayOnShortReconnect(t *testing.T) {
	t.Setenv("SYNC_RUN", "")
	a := fakeApp(t)
	a.save(group, "", "anchor", "s", "msg", 1, false)
	a.event(&events.Disconnected{})
	a.scheduleRecovery(false)
	countRows(t, a, "sync_jobs", 0)
	a.scheduleRecovery(true)
	countRows(t, a, "sync_jobs", 1)
}
func TestTimeoutAccounting(t *testing.T) {
	t.Setenv("SYNC_RUN", "")
	a := fakeApp(t)
	a.save(group, "", "anchor", "s", "msg", 1, false)
	if err := a.planRecovery(); err != nil {
		t.Fatal(err)
	}
	calls := 0
	for range 5 {
		if _, err := a.db.Exec("UPDATE sync_jobs SET due=0"); err != nil {
			t.Fatal(err)
		}
		if err := a.recoverOne(func(types.MessageInfo) error { calls++; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	_, r, err := a.syncStatus(t.Context(), nil, syncInput{})
	if err != nil || calls != 3 || r.Errors != 1 || r.Failed != 1 || r.Retries != 2 || r.Pending != 0 {
		t.Fatal(r, calls, err)
	}
}
func TestEmptyBatchIsNotSuccess(t *testing.T) {
	t.Setenv("SYNC_RUN", "")
	a := fakeApp(t)
	a.save(group, "", "anchor", "s", "msg", 1, false)
	if err := a.planRecovery(); err != nil {
		t.Fatal(err)
	}
	if err := a.recoverOne(func(types.MessageInfo) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := a.trackWindow(group, "anchor", 1, "current"); err != nil {
		t.Fatal(err)
	}
	e := &events.HistorySync{Data: &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum()}}
	a.event(e)
	_, r, err := a.syncStatus(t.Context(), nil, syncInput{})
	if err != nil || r.Pending != 1 || r.Unmatched != 1 || r.History != "" {
		t.Fatal(r, err)
	}
	e.Notification = &wa.HistorySyncNotification{OriginalMessageID: new("current")}
	a.event(e)
	_, r, err = a.syncStatus(t.Context(), nil, syncInput{})
	if err != nil || r.Empty != 1 || r.Failed != 1 || r.EmptyBatches != 2 || r.Pending != 0 || r.Errors != 0 || r.Complete || r.History != "" {
		t.Fatal(r, err)
	}
}
func TestEmptyPreservesAliasRetry(t *testing.T) {
	t.Setenv("SYNC_RUN", "")
	a := fakeApp(t)
	a.save(voterPN, "", "anchor", "s", "msg", 1, false)
	if err := a.planRecovery(); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"one", "two"} {
		if _, err := a.db.Exec("UPDATE sync_jobs SET due=0"); err != nil {
			t.Fatal(err)
		}
		if err := a.recoverOne(func(types.MessageInfo) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if err := a.trackWindow(voterPN, "anchor", i+1, id); err != nil {
			t.Fatal(err)
		}
		a.emptyHistory("", id)
		_, r, err := a.syncStatus(t.Context(), nil, syncInput{})
		if err != nil || r.Pending != 1-i || r.Empty != i {
			t.Fatal(r, err)
		}
	}
}

package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types/events"
)

func restartFixture(t *testing.T, path string) *app {
	t.Helper()
	a := &app{base: "https://example.org", password: strings.Repeat("x", 40), db: openStore(path)}
	t.Cleanup(func() { a.db.Close() })
	check(a.initMemory(testKey, ""))
	return a
}

func TestMCPDeletionAcrossRestartAndRefresh(t *testing.T) {
	path := t.TempDir() + "/inbox.db"
	a := restartFixture(t, path)
	a.save(group, "Demo", "one", "moi", "synthetic", 100, true)
	id := a.clientID(callback)
	refresh := func(raw string) (string, string) {
		form := url.Values{"client_id": {id}, "grant_type": {"refresh_token"}, "refresh_token": {raw}}
		req := httptest.NewRequest("POST", a.base+"/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, req)
		var grant map[string]any
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &grant) != nil {
			t.Fatal(w.Code)
		}
		return grant["access_token"].(string), grant["refresh_token"].(string)
	}
	token, next := refresh(a.grant("refresh", id, "", "", 300))
	call := func(method string, params any, dest any) {
		t.Helper()
		body, _ := json.Marshal(obj{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req := httptest.NewRequest("POST", a.base+"/mcp", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, req)
		var response struct {
			Result struct {
				Structured json.RawMessage `json:"structuredContent"`
				IsError    bool
				Tools      []struct {
					Name        string
					InputSchema struct{ Required []string }
				}
			}
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Result.IsError {
			t.Fatal(w.Body.String())
		}
		if method == "tools/list" {
			for _, tool := range response.Result.Tools {
				if tool.Name == "confirm_deletion" {
					fields := " " + strings.Join(tool.InputSchema.Required, " ") + " "
					for _, k := range []string{"confirmed", "request_id", "user_reply"} {
						if !strings.Contains(fields, " "+k+" ") {
							t.Fatal(fields)
						}
					}
					return
				}
			}
			t.Fatal("missing tool")
		}
		if err := json.Unmarshal(response.Result.Structured, dest); err != nil {
			t.Fatal(err, w.Body.String())
		}
	}
	call("tools/list", obj{}, nil)
	var v DeletionPreview
	call("tools/call", obj{"name": "prepare_deletion", "arguments": DeletionRequest{group, "delete_chat", "me", nil}}, &v)
	if v.Token == "" || v.Phrase != "Je confirme la suppression de la discussion" {
		t.Fatal(v)
	}
	expires, err := time.Parse(time.RFC3339Nano, v.Expires)
	if err != nil || time.Until(expires) > 5*time.Minute || time.Until(expires) < 295*time.Second {
		t.Fatal(v.Expires)
	}
	a.db.Close()
	a = restartFixture(t, path)
	calls := 0
	a.deletion.remote = func(context.Context, DeletionRequest, deleteItem) error { calls++; return nil }
	token, _ = refresh(next)
	confirm := func(reply string) DeletionReport {
		var r DeletionReport
		call("tools/call", obj{"name": "confirm_deletion", "arguments": Confirmation{v.Token, reply, true}}, &r)
		return r
	}
	if r := confirm("oui"); r.Code != "phrase_mismatch" || r.Status != "blocked" || calls != 0 {
		t.Fatal(r)
	}
	if r := confirm("Je confirme la suppression de la discussion"); !r.AcceptedByServer || !r.LocalVerified || r.Verified || r.Device != "unverified" || calls != 1 {
		t.Fatal(r)
	}
	if r := confirm(v.Phrase); r.Code != "already_used" || calls != 1 {
		t.Fatal(r)
	}
}

func TestConfirmationRace(t *testing.T) {
	path := t.TempDir() + "/inbox.db"
	a, b := restartFixture(t, path), restartFixture(t, path)
	a.save(group, "Demo", "one", "moi", "synthetic", 100, true)
	ctx := context.WithValue(t.Context(), deletionOwner{}, "owner")
	q := DeletionRequest{group, "delete_chat", "me", nil}
	_, v, err := a.prepareDeletion(ctx, nil, q)
	if err != nil {
		t.Fatal(err)
	}
	_, dup, err := b.prepareDeletion(ctx, nil, q)
	if err != nil || dup.Token != v.Token || dup.Expires != v.Expires {
		t.Fatal("preparation not idempotent", err)
	}
	var calls atomic.Int32
	remote := func(context.Context, DeletionRequest, deleteItem) error { calls.Add(1); return nil }
	a.deletion.remote, b.deletion.remote = remote, remote
	out := make(chan DeletionReport, 2)
	for _, x := range []*app{a, b} {
		go func() {
			_, r, _ := x.confirmTool(ctx, nil, Confirmation{v.Token, "Oui, je confirme la suppression de la discussion.", true})
			out <- r
		}()
	}
	r, s := <-out, <-out
	if calls.Load() != 1 || r.LocalVerified == s.LocalVerified || (r.Status != "blocked" && s.Status != "blocked") {
		t.Fatal(r, s)
	}
}

func TestVoicePhrases(t *testing.T) {
	expected := "Je confirme la suppression de la discussion"
	for _, s := range []string{expected, "OUI,  Je confirme la suppression de la discussion !", "je\u00a0confirme la suppression de la discussion,", "Jé confirme la suppression de la discussion."} {
		if !validReply(s, expected) {
			t.Fatal(s)
		}
	}
	for _, s := range []string{"", "oui", "non, " + expected, expected + " ?", expected + " mais non", "«" + expected + "»", "Je confirme la suppression pour tout le monde", "Je ne confirme pas la suppression de la discussion"} {
		if validReply(s, expected) {
			t.Fatal(s)
		}
	}
}

func TestConfirmationReasons(t *testing.T) {
	a := fakeApp(t)
	a.save(group, "Demo", "one", "moi", "synthetic", 100, true)
	ctx := context.WithValue(t.Context(), deletionOwner{}, "owner")
	q := DeletionRequest{group, "messages", "me", []string{"one"}}
	_, v, err := a.prepareDeletion(ctx, nil, q)
	if err != nil {
		t.Fatal(err)
	}
	a.deletion.remote = func(context.Context, DeletionRequest, deleteItem) error { t.Fatal("unexpected action"); return nil }
	checkCode := func(ctx context.Context, c Confirmation, code string) {
		t.Helper()
		_, r, err := a.confirmTool(ctx, nil, c)
		if err != nil || r.Code != code || r.Reason == "" || r.AcceptedByServer || r.LocalVerified || r.Verified {
			t.Fatal(code, r, err)
		}
	}
	c := Confirmation{v.Token, v.Phrase, true}
	checkCode(t.Context(), c, "session_missing")
	checkCode(context.WithValue(ctx, deletionOwner{}, "other"), c, "session_mismatch")
	checkCode(ctx, Confirmation{v.Token, v.Phrase, false}, "confirmation_required")
	checkCode(ctx, Confirmation{"", v.Phrase, true}, "request_id_missing")
	checkCode(ctx, Confirmation{"bad", v.Phrase, true}, "unknown_request")
	_, newer, err := a.prepareDeletion(ctx, nil, DeletionRequest{group, "clear", "me", nil})
	if err != nil {
		t.Fatal(err)
	}
	checkCode(ctx, c, "superseded")
	if _, err = a.db.Exec("UPDATE deletion_requests SET expires_ms=? WHERE key=?", time.Now().UnixMilli(), digest(newer.Token)); err != nil {
		t.Fatal(err)
	}
	checkCode(ctx, Confirmation{newer.Token, newer.Phrase, true}, "expired")
}

func TestSynchronizedPatch(t *testing.T) {
	a := fakeApp(t)
	for _, action := range []string{"delete_chat", "clear", "messages"} {
		patch, err := deletionPatch(DeletionRequest{Action: action}, deleteItem{ID: "one", Chat: group, Mine: true, ts: 123})
		if err != nil {
			t.Fatal(err)
		}
		observed, err := a.deletion.observer.send(t.Context(), patch, func(_ context.Context, p appstate.PatchInfo) error {
			m := p.Mutations[0]
			m.Value.Timestamp = new(p.Timestamp.UnixMilli())
			a.event(&events.AppState{Index: []string{"wrong"}, SyncActionValue: m.Value})
			select {
			case <-a.deletion.observer.matched:
				t.Fatal("wrong index")
			default:
			}
			a.event(&events.AppState{Index: m.Index, SyncActionValue: m.Value})
			return nil
		})
		if !observed || err != nil {
			t.Fatal(action, err)
		}
	}
}

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"go.mau.fi/whatsmeow/types"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestFlow(t *testing.T) {
	for _, uri := range []string{callback, "http://127.0.0.1:45321/callback", "http://127.0.0.1:45321/callback/" + digest("https://example.org/mcp")[:12]} {
		t.Run(uri, func(t *testing.T) { testFlow(t, uri) })
	}
}
func testFlow(t *testing.T, callback string) {
	path := t.TempDir() + "/inbox.db"
	a := &app{base: "https://example.org", password: strings.Repeat("x", 40), db: openStore(path)}
	check(a.initMemory(testKey, ""))
	chat := "123456789@s.whatsapp.net"
	a.save(chat, "Person", "a", "123", "bonjour", 123, false)
	a.db.Close()
	a.db = openStore(path)
	defer a.db.Close()
	check(a.initMemory(testKey, ""))
	count := 0
	a.send = func(_ context.Context, j types.JID, body, id string) (string, error) {
		if j.String() != chat || body != "test" {
			t.Fatal("unexpected send")
		}
		count++
		return "receipt", nil
	}
	h := a.routes()
	var token string
	req := func(path, body string, status int) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", a.base+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if path == "/mcp" || path == "/register" {
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
		} else {
			r.Header.Set("Origin", a.base)
		}
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %d %s", path, w.Code, w.Body.String())
		}
		return w
	}
	req("/pair", "password=wrong", 403)
	req("/mcp", "{}", 401)
	req("/register", `{"redirect_uris":["https://example.org"]}`, 400)
	for _, bad := range []string{"http://127.0.0.1.evil.org:4444/callback", "http://127.0.0.1:65536/callback", "http://127.0.0.1:4321/callback?bad", "http://127.0.0.1:4321/callback/abcdefghijkl"} {
		req("/register", `{"redirect_uris":["`+bad+`"]}`, 400)
	}
	var reg, grant map[string]any
	json.Unmarshal(req("/register", `{"redirect_uris":["`+callback+`"]}`, 201).Body.Bytes(), &reg)
	id := reg["client_id"].(string)
	v := strings.Repeat("a", 48)
	auth := "/authorize?client_id=" + id + "&response_type=code&redirect_uri=" + url.QueryEscape(callback) + "&code_challenge_method=S256&code_challenge=" + digest(v)
	req(auth, "password=wrong", 403)
	u, _ := req(auth, "password="+a.password, 303).Result().Location()
	if !strings.HasPrefix(u.String(), callback+"?") || u.Query().Get("iss") != a.base {
		t.Fatal("wrong callback")
	}
	req(strings.Replace(auth, url.QueryEscape(callback), url.QueryEscape("http://127.0.0.1:45555/callback"), 1), "password="+a.password, 400)
	form := "client_id=" + id + "&grant_type=authorization_code&code=" + u.Query().Get("code") + "&redirect_uri=" + url.QueryEscape(callback) + "&code_verifier="
	req("/token", form+v+"x", 400)
	json.Unmarshal(req("/token", form+v, 200).Body.Bytes(), &grant)
	req("/token", form+v, 400)
	refresh := "client_id=" + id + "&grant_type=refresh_token&refresh_token=" + grant["refresh_token"].(string)
	json.Unmarshal(req("/token", refresh, 200).Body.Bytes(), &grant)
	req("/token", refresh, 400)
	token = grant["access_token"].(string)
	call := func(method, params, want string) {
		w := req("/mcp", `{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`, 200)
		if !strings.Contains(w.Body.String(), want) {
			t.Fatal(w.Body.String())
		}
	}
	call("initialize", `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}`, "serverInfo")
	call("tools/list", "{}", "send_message")
	call("tools/call", `{"name":"get_sync_status","arguments":{}}`, "errors_since_restart")
	call("tools/list", "{}", "confirm_deletion")
	call("tools/call", `{"name":"prepare_deletion","arguments":{"chat_jid":"123456789@s.whatsapp.net","action":"messages","scope":"me","message_ids":["a"]}}`, "request_id")
	call("tools/list", "{}", "get_attachment")
	addDoc(a, "sample", "example.txt", "text/plain", []byte("synthetic"))
	call("tools/call", `{"name":"get_attachment","arguments":{"chat_jid":"123456789@g.us","message_id":"sample","mode":"source"}}`, "c3ludGhldGlj")
	for _, name := range []string{"list_polls", "search_polls", "get_poll", "get_poll_results", "get_poll_votes"} {
		call("tools/list", "{}", name)
	}
	a.record(fakePoll("abc", 1), "Example")
	for _, name := range []string{"list_polls", "search_polls", "get_poll", "get_poll_results", "get_poll_votes"} {
		args := "{}"
		if strings.HasPrefix(name, "get_") {
			args = `{"chat_jid":"123456789@g.us","poll_id":"abc"}`
		}
		call("tools/call", `{"name":"`+name+`","arguments":`+args+`}`, "Synthetic question")
	}
	call("tools/call", `{"name":"list_messages","arguments":{"chat_jid":"123456789@g.us","search":"::list_polls"}}`, "Synthetic question")
	call("tools/call", `{"name":"list_messages","arguments":{"chat_jid":"123456789@g.us","search":"::get_poll/abc"}}`, "Synthetic question")
	call("tools/call", `{"name":"save_memory","arguments":{"kind":"preference","text":"bonjour-test"}}`, "bonjour-test")
	call("tools/call", `{"name":"search_memory","arguments":{"search":"test"}}`, "bonjour-test")
	book, err := a.loadBook(t.Context(), a.db)
	if err != nil || len(book) != 1 {
		t.Fatal(err)
	}
	key := book[0].ID
	call("tools/call", `{"name":"update_memory","arguments":{"id":"`+key+`","value":{"kind":"preference","text":"updated"}}}`, "updated")
	call("tools/call", `{"name":"clear_memory","arguments":{"delete_all":false}}`, "isError")
	call("tools/call", `{"name":"delete_memory","arguments":{"id":"`+key+`"}}`, `"deleted":1`)
	call("tools/call", `{"name":"save_memory","arguments":{"kind":"contact","text":"Example","phone":"+12025550101","aliases":["sample"]}}`, "sample")
	call("tools/call", `{"name":"clear_memory","arguments":{"delete_all":true}}`, `"deleted":1`)
	call("tools/call", `{"name":"list_chats","arguments":{}}`, "Person")
	call("tools/call", `{"name":"list_messages","arguments":{"search":"bonj"}}`, "bonjour")
	call("tools/call", `{"name":"send_message","arguments":{"chat_jid":"1111111@s.whatsapp.net","text":"test","confirmed":true}}`, "isError")
	call("tools/call", `{"name":"send_message","arguments":{"chat_jid":"`+chat+`","text":"test","confirmed":false}}`, "isError")
	call("tools/call", `{"name":"send_message","arguments":{"chat_jid":"`+chat+`","text":"test","confirmed":true}}`, "receipt")
	call("tools/call", `{"name":"get_send_status","arguments":{"message_id":"receipt"}}`, `"status":"accepted"`)
	call("tools/call", `{"name":"send_message","arguments":{"chat_jid":"`+chat+`","text":"test","confirmed":true}}`, `"duplicate_prevented":true`)
	if count != 1 {
		t.Fatal(count)
	}
}

func TestPairForm(t *testing.T) {
	a := &app{base: "https://example.org", password: strings.Repeat("x", 40), db: openStore(t.TempDir() + "/test.db")}
	defer a.db.Close()
	check(a.initMemory(testKey, ""))
	h := a.routes()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", a.base+"/pair", nil))
	if w.Header().Get("Referrer-Policy") != "same-origin" {
		t.Fatal("Browsers must send Origin for local form submissions")
	}
	for origin, want := range map[string]int{a.base: 303, "null": 403, "": 403, "https://other.example": 403} {
		r := httptest.NewRequest("POST", a.base+"/pair", strings.NewReader("password=+"+a.password+"+"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		w = httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("origin %q got %d", origin, w.Code)
		}
	}
}

func TestPrivateCheck(t *testing.T) {
	a := &app{base: "https://example.org", password: strings.Repeat("x", 40), db: openStore(t.TempDir() + "/test.db")}
	defer a.db.Close()
	check(a.initMemory(testKey, ""))
	for i, ch := range "123456" {
		a.save("12345"+string(ch)+"@s.whatsapp.net", "<b>private"+string(ch)+"</b>", "1", "me", "secret-body", int64(i), false)
	}
	h := a.routes()
	for _, method := range []string{"GET", "POST"} {
		for _, pass := range []string{"bad", a.password} {
			r := httptest.NewRequest(method, a.base+"/test", strings.NewReader("password="+pass))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Origin", a.base)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			body := w.Body.String()
			want := 0
			if method == "POST" && pass == a.password {
				want = 5
			}
			if strings.Contains(body, "1970-") || strings.Contains(body, "@s.whatsapp.net") || strings.Count(body, "private") != want || strings.Contains(body, "private1") || strings.Contains(body, "secret-body") || strings.Contains(body, "<b>private") || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("unsafe or unexpected response")
			}
		}
	}
}

var testKey = base64.StdEncoding.EncodeToString(make([]byte, 32))

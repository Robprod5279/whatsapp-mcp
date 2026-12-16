package main

import (
	"context"
	"encoding/json"
	"go.mau.fi/whatsmeow/types"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestFlow(t *testing.T) {
	path := t.TempDir() + "/inbox.db"
	a := &app{base: "https://example.org", password: strings.Repeat("x", 40), db: openStore(path)}
	chat := "123456789@s.whatsapp.net"
	a.save(chat, "Person", "a", "123", "bonjour", 123, false)
	a.db.Close()
	a.db = openStore(path)
	defer a.db.Close()
	count := 0
	a.send = func(_ context.Context, j types.JID, body string) (string, error) {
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
	var reg, grant map[string]any
	json.Unmarshal(req("/register", `{"redirect_uris":["`+callback+`"]}`, 201).Body.Bytes(), &reg)
	id := reg["client_id"].(string)
	v := strings.Repeat("a", 48)
	auth := "/authorize?client_id=" + id + "&response_type=code&redirect_uri=" + url.QueryEscape(callback) + "&code_challenge_method=S256&code_challenge=" + digest(v)
	req(auth, "password=wrong", 403)
	u, _ := req(auth, "password="+a.password, 303).Result().Location()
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
	call("tools/call", `{"name":"list_chats","arguments":{}}`, "Person")
	call("tools/call", `{"name":"list_messages","arguments":{"search":"bonj"}}`, "bonjour")
	call("tools/call", `{"name":"send_message","arguments":{"chat_jid":"1111111@s.whatsapp.net","text":"test"}}`, "isError")
	call("tools/call", `{"name":"send_message","arguments":{"chat_jid":"`+chat+`","text":"test"}}`, "receipt")
	if count != 1 {
		t.Fatal(count)
	}
}

func TestPairForm(t *testing.T) {
	a := &app{base: "https://example.org", password: strings.Repeat("x", 40), db: openStore(t.TempDir() + "/test.db")}
	defer a.db.Close()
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

package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"
)

const callback = "https://chatgpt.com/connector_platform_oauth_redirect"

type obj = map[string]any

func output(w http.ResponseWriter, status int, v obj) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
func reject(w http.ResponseWriter) { output(w, 400, obj{"error": "invalid_request"}) }
func enc(b []byte) string          { return base64.RawURLEncoding.EncodeToString(b) }
func digest(v string) string       { b := sha256.Sum256([]byte(v)); return enc(b[:]) }
func (a *app) hash(v string) string {
	m := hmac.New(sha256.New, []byte(a.password))
	m.Write([]byte(v))
	return enc(m.Sum(nil))
}
func (a *app) grant(kind, client, redirect, challenge string, ttl int64) string {
	token := rand.Text() + rand.Text()
	now := time.Now().Unix()
	a.db.Exec("DELETE FROM grants WHERE expiry<=?", now)
	_, err := a.db.Exec("INSERT INTO grants VALUES(?,?,?,?,?,?)", a.hash(token), kind, client, redirect, challenge, now+ttl)
	if err != nil {
		panic("grant storage unavailable")
	}
	return token
}
func (a *app) valid(kind, t string) bool {
	var n int
	return len(t) > 30 && a.db.QueryRow("SELECT 1 FROM grants WHERE hash=? AND kind=? AND expiry>?", a.hash(t), kind, time.Now().Unix()).Scan(&n) == nil
}
func (a *app) login(w http.ResponseWriter, r *http.Request, label string) bool {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method == "POST" {
		if r.Header.Get("Origin") != a.base {
			http.Error(w, "Ouvrez cette page directement dans votre navigateur, puis réessayez.", 403)
			return false
		}
		if !hmac.Equal([]byte(strings.TrimSpace(r.PostFormValue("password"))), []byte(a.password)) {
			http.Error(w, "Mot de passe incorrect. Vérifiez la valeur OWNER_PASSWORD dans Railway.", 403)
			return false
		}
		return true
	}
	fmt.Fprintf(w, `<!doctype html><html lang="fr"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>WhatsApp MCP</title><h1>WhatsApp MCP</h1><p>%s</p><form method="post"><label>Mot de passe Railway (OWNER_PASSWORD) <input required type="password" name="password"></label> <button>Autoriser</button></form></html>`, label)
	return false
}

// Only accept Codex loopback listeners and the fixed ChatGPT callback.
// The registered URI, including the port, is bound to the client and code.
var loopback = regexp.MustCompile(`^http://(127\.0\.0\.1|\[::1\]|localhost):([1-9][0-9]{0,4})/callback(/[A-Za-z0-9_-]{12})?$`)

func (a *app) clientID(uri string) string {
	if uri == callback {
		return a.hash("chatgpt-client")
	}
	m := loopback.FindStringSubmatch(uri)
	if m == nil || (m[3] != "" && m[3] != "/"+digest(a.base + "/mcp")[:12]) {
		return ""
	}
	port, err := strconv.ParseUint(m[2], 10, 16)
	if err != nil || port < 1024 {
		return ""
	}
	return a.hash("codex-client:" + uri)
}

var challengeRE = regexp.MustCompile(`^[a-zA-Z0-9_-]{43}$`)
var verifierRE = regexp.MustCompile(`^[a-zA-Z0-9._~-]{43,128}$`)

func (a *app) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id := q.Get("client_id")
	ch := q.Get("code_challenge")
	redirect := q.Get("redirect_uri")
	if id == "" || id != a.clientID(redirect) || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || !challengeRE.MatchString(ch) || !a.resourceOK(q) {
		reject(w)
		return
	}
	if !a.login(w, r, "Autoriser ChatGPT ou Codex à lire vos discussions synchronisées et leurs pièces jointes et à envoyer ou supprimer des messages et discussions WhatsApp après confirmation. Continuez uniquement si vous avez lancé cette connexion.") {
		return
	}
	code := a.grant("code", id, redirect, ch, 120)
	http.Redirect(w, r, redirect+"?"+url.Values{"iss": {a.base}, "code": {code}, "state": {q.Get("state")}}.Encode(), 303)
}
func (a *app) resourceOK(q url.Values) bool {
	return (q.Get("resource") == "" || q.Get("resource") == a.base+"/mcp") && (q.Get("scope") == "" || q.Get("scope") == "whatsapp")
}
func (a *app) token(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	p := r.PostForm
	id := p.Get("client_id")
	if !a.resourceOK(p) || id == "" {
		reject(w)
		return
	}
	var raw, kind, redirect, ch string
	switch p.Get("grant_type") {
	case "authorization_code":
		raw, kind, redirect = p.Get("code"), "code", p.Get("redirect_uri")
		if id != a.clientID(redirect) || !verifierRE.MatchString(p.Get("code_verifier")) {
			reject(w)
			return
		}
		ch = digest(p.Get("code_verifier"))
	case "refresh_token":
		raw, kind = p.Get("refresh_token"), "refresh"
	default:
		reject(w)
		return
	}
	// A refresh rotates both bearer tokens but keeps the same authorization
	// family. Never infer identity from the OAuth client shared by ChatGPT.
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		reject(w)
		return
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	if _, err = tx.Exec("DELETE FROM grants WHERE expiry<=?", now); err != nil {
		reject(w)
		return
	}
	var family string
	err = tx.QueryRow("SELECT COALESCE(s.family,'') FROM grants g LEFT JOIN grant_sessions s ON s.grant_hash=g.hash WHERE g.hash=? AND kind=? AND client=? AND redirect=? AND challenge=? AND expiry>?", a.hash(raw), kind, id, redirect, ch, now).Scan(&family)
	if errors.Is(err, sql.ErrNoRows) {
		output(w, 400, obj{"error": "invalid_grant"})
		return
	}
	if err != nil {
		reject(w)
		return
	}
	if _, err = tx.Exec("DELETE FROM grants WHERE hash=?", a.hash(raw)); err != nil {
		reject(w)
		return
	}
	if family == "" {
		family = rand.Text()
	}
	access, refresh := rand.Text()+rand.Text(), rand.Text()+rand.Text()
	for _, g := range []struct {
		token, kind string
		ttl         int64
	}{{access, "access", 3600}, {refresh, "refresh", 2592000}} {
		h := a.hash(g.token)
		if _, err = tx.Exec("INSERT INTO grants VALUES(?,?,?,'','',?)", h, g.kind, id, now+g.ttl); err != nil {
			reject(w)
			return
		}
		if _, err = tx.Exec("INSERT INTO grant_sessions VALUES(?,?)", h, family); err != nil {
			reject(w)
			return
		}
	}
	if tx.Commit() != nil {
		reject(w)
		return
	}
	output(w, 200, obj{"access_token": access, "token_type": "Bearer", "expires_in": 3600, "scope": "whatsapp", "refresh_token": refresh})
}
func (a *app) pair(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie("__Host-pair")
	if err != nil || !a.valid("pair", c.Value) {
		if !a.login(w, r, "Associer votre téléphone à ce serveur WhatsApp.") {
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "__Host-pair", Value: a.grant("pair", "", "", "", 180), Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 180})
		http.Redirect(w, r, "/pair", 303)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if a.client.IsLoggedIn() {
		fmt.Fprint(w, "<h1>WhatsApp connecté</h1>Vous pouvez fermer cette page.")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.pairing && a.client.Store.GetJID().IsEmpty() {
		a.pairing = true
		go a.startQR()
	}
	fmt.Fprint(w, `<meta charset="utf-8"><meta http-equiv="refresh" content="4"><h1>Appareils connectés → Connecter un appareil</h1>`)
	if a.qr == "" {
		fmt.Fprint(w, "Connexion à WhatsApp en cours…")
		return
	}
	png, err := qrcode.Encode(a.qr, qrcode.Medium, 420)
	if err == nil {
		fmt.Fprintf(w, `<img alt="Code privé WhatsApp" src="data:image/png;base64,%s">`, base64.StdEncoding.EncodeToString(png))
	}
}
func (a *app) startQR() {
	defer func() { a.mu.Lock(); a.qr = ""; a.pairing = false; a.mu.Unlock() }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ch, err := a.client.GetQRChannel(ctx)
	if err != nil || a.client.Connect() != nil {
		return
	}
	for item := range ch {
		a.mu.Lock()
		a.qr = item.Code
		a.mu.Unlock()
	}
}
func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		output(w, 200, obj{"issuer": a.base, "authorization_response_iss_parameter_supported": true, "authorization_endpoint": a.base + "/authorize", "token_endpoint": a.base + "/token", "registration_endpoint": a.base + "/register", "response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"}, "token_endpoint_auth_methods_supported": []string{"none"}, "code_challenge_methods_supported": []string{"S256"}, "scopes_supported": []string{"whatsapp"}})
	})
	for _, path := range []string{"", "/mcp"} {
		mux.HandleFunc("GET /.well-known/oauth-protected-resource"+path, func(w http.ResponseWriter, r *http.Request) {
			output(w, 200, obj{"resource": a.base + "/mcp", "authorization_servers": []string{a.base}, "scopes_supported": []string{"whatsapp"}})
		})
	}
	mux.HandleFunc("POST /register", func(w http.ResponseWriter, r *http.Request) {
		var reg struct {
			Redirects []string `json:"redirect_uris"`
		}
		if json.NewDecoder(r.Body).Decode(&reg) != nil || len(reg.Redirects) != 1 || a.clientID(reg.Redirects[0]) == "" {
			output(w, 400, obj{"error": "invalid_redirect_uri"})
			return
		}
		output(w, 201, obj{"client_id": a.clientID(reg.Redirects[0]), "redirect_uris": reg.Redirects, "token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}})
	})
	for _, method := range []string{"GET ", "POST "} {
		mux.HandleFunc(method+"/pair", a.pair)
		mux.HandleFunc(method+"/test", a.testChats)
		mux.HandleFunc(method+"/authorize", a.authorize)
	}
	mux.HandleFunc("POST /token", a.token)
	h := a.mcpHandler()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		var owner string
		if !ok || len(token) <= 30 || a.db.QueryRowContext(r.Context(), "SELECT COALESCE(s.family,g.hash) FROM grants g LEFT JOIN grant_sessions s ON s.grant_hash=g.hash WHERE g.hash=? AND g.kind='access' AND expiry>?", a.hash(token), time.Now().Unix()).Scan(&owner) != nil {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+a.base+`/.well-known/oauth-protected-resource/mcp", scope="whatsapp"`)
			http.Error(w, "Unauthorized", 401)
			return
		}
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), deletionOwner{}, owner)))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src data:; frame-ancestors 'none'; base-uri 'none'")
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		mux.ServeHTTP(w, r)
	})
}

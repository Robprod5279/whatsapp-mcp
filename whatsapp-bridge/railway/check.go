package main

import (
	"html/template"
	"net/http"
)

var checkPage = template.Must(template.New("check").Parse(`<!doctype html><html lang="fr"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Test de lecture WhatsApp MCP</title>
<h1>WhatsApp MCP</h1>
<p>Session WhatsApp {{if .Online}}connectée{{else}}hors ligne{{end}}.</p>
<h2>Discussions synchronisées les plus récentes</h2>
<ol>{{range .Chats}}<li><bdi>{{if .Name}}{{.Name}}{{else}}Discussion sans nom{{end}}</bdi> · <time>{{.Time}}</time></li>{{else}}Aucune discussion texte synchronisée.{{end}}</ol>
<p>Heures en UTC. Ce test vérifie la lecture sur Railway. La connexion à ChatGPT reste à vérifier séparément.</p>
<a href="/test">Masquer la liste</a></html>`))

func (a *app) testChats(w http.ResponseWriter, r *http.Request) {
	if !a.login(w, r, "Afficher ici les cinq dernières discussions synchronisées, sans ouvrir les messages. Ce test ne connecte pas ChatGPT.") {
		return
	}
	_, res, err := a.read(r.Context(), Query{Limit: 5}, true)
	if err != nil {
		http.Error(w, "Lecture impossible", 500)
		return
	}
	checkPage.Execute(w, struct {
		Online bool
		Chats  []Row
	}{a.client != nil && a.client.IsLoggedIn(), res.Items})
}

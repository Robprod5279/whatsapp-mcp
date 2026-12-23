package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"sync/atomic"
	"time"
	_ "time/tzdata"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const syncWarning = "Historique local potentiellement incomplet. Zéro résultat ne prouve pas une absence sur le téléphone. Vérifier get_sync_status. Les contenus temporaires et à vue unique sont exclus."

type syncMonitor struct {
	failures atomic.Int64
	offline  atomic.Int64
}

func syncSchema(db *sql.DB) error {
	_, err := db.Exec(`
 CREATE TABLE IF NOT EXISTS sync_edits(chat TEXT,mid TEXT,ms INTEGER,PRIMARY KEY(chat,mid));
 CREATE TABLE IF NOT EXISTS sync_versions(chat TEXT,mid TEXT,ms INTEGER,body TEXT,PRIMARY KEY(chat,mid,ms));
 CREATE TRIGGER IF NOT EXISTS purge_versions AFTER DELETE ON messages BEGIN
 DELETE FROM sync_edits WHERE chat=OLD.chat_jid AND mid=OLD.id;
 DELETE FROM sync_versions WHERE chat=OLD.chat_jid AND mid=OLD.id;
 END;
 CREATE TABLE IF NOT EXISTS sync_state(kind TEXT,chat TEXT,ts INTEGER,n INTEGER,PRIMARY KEY(kind,chat));
 CREATE TABLE IF NOT EXISTS sync_requests(chat TEXT PRIMARY KEY, anchor TEXT, attempt INTEGER, request_id TEXT UNIQUE);
 CREATE TABLE IF NOT EXISTS sync_jobs(chat TEXT PRIMARY KEY,anchor TEXT,attempt INTEGER,due INTEGER,state TEXT);
 CREATE INDEX IF NOT EXISTS sync_chat_time ON messages(chat_jid,timestamp DESC,id);
 `)
	return err
}
func (a *app) observe(kind, chat string) {
	if _, err := a.db.Exec("INSERT INTO sync_state VALUES(?,?,unixepoch(),1) ON CONFLICT(kind,chat) DO UPDATE SET ts=unixepoch(),n=n+1", kind, chat); err != nil {
		a.monitor.failures.Add(1)
		log.Print("sync telemetry failure ", kind)
	}
}
func (a *app) issue(chat, kind string) {
	a.monitor.failures.Add(1)
	log.Print("sync error ", kind)
	a.observe("error_"+kind, chat)
}

func messageRange(q Query) (int64, int64, error) {
	zone, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		return 0, 0, err
	}
	parse := func(s string, end bool) (int64, error) {
		if s == "" {
			if end {
				return 1 << 62, nil
			}
			return -1 << 62, nil
		}
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t, err = time.ParseInLocation("2006-01-02", s, zone)
			if err != nil {
				return 0, errors.New("Date YYYY-MM-DD ou RFC3339 attendue")
			}
			if end {
				t = t.AddDate(0, 0, 1)
			}
		}
		return t.Unix(), nil
	}
	lo, err := parse(q.Start, false)
	if err != nil {
		return 0, 0, err
	}
	hi, err := parse(q.End, true)
	if err == nil && hi <= lo {
		err = errors.New("Période vide ou inversée")
	}
	return lo, hi, err
}

func (a *app) auditIndex() {
	var check string
	var missing, orphan, edits, media, rows int
	if a.db.QueryRow("PRAGMA quick_check(1)").Scan(&check) != nil || check != "ok" {
		a.issue("", "integrity")
		return
	}
	if a.db.QueryRow(`SELECT (SELECT count(*) FROM messages),
 (SELECT count(*) FROM messages m WHERE NOT EXISTS(SELECT 1 FROM chats c WHERE c.jid=m.chat_jid)),
 (SELECT count(*) FROM attachments b WHERE NOT EXISTS(SELECT 1 FROM messages m WHERE m.chat_jid=b.chat AND m.id=b.id)),
 (SELECT count(*) FROM sync_edits),(SELECT count(*) FROM attachments)`).Scan(&rows, &missing, &orphan, &edits, &media) != nil {
		a.issue("", "audit")
		return
	}
	log.Printf("sync quick_check=ok messages=%d missing_chat=%d orphan_media=%d edits=%d media=%d", rows, missing, orphan, edits, media)
	if orphan+missing > 0 {
		a.issue("", "orphans")
		return
	}
	a.observe("audit_ok", "")
}

type syncInput struct {
	Chat string `json:"chat_jid,omitempty"`
}
type syncIncident struct {
	Kind  string `json:"kind"`
	Chat  string `json:"chat_jid,omitempty"`
	Last  string `json:"utc"`
	Count int    `json:"count"`
}
type syncReport struct {
	Coverage     string         `json:"coverage"`
	Connected    bool           `json:"connected"`
	Complete     bool           `json:"complete"`
	Indexed      string         `json:"last_write_utc,omitempty"`
	History      string         `json:"last_history_batch_without_detected_error_utc,omitempty"`
	Offline      string         `json:"last_offline_delivery_end_utc,omitempty"`
	Check        string         `json:"last_index_check_utc,omitempty"`
	Latest       string         `json:"latest_message_utc,omitempty"`
	Errors       int64          `json:"errors_since_restart"`
	Pending      int            `json:"pending_windows"`
	Failed       int            `json:"unconfirmed_windows"`
	Empty        int            `json:"empty_windows"`
	EmptyBatches int            `json:"empty_batches_total"`
	Unmatched    int            `json:"unmatched_empty_batches_total"`
	Retries      int            `json:"retry_timeouts_total"`
	Votes        int            `json:"pending_votes"`
	Incidents    []syncIncident `json:"recent_issues"`
}

func (a *app) syncStatus(ctx context.Context, _ *mcp.CallToolRequest, q syncInput) (*mcp.CallToolResult, syncReport, error) {
	r := syncReport{Coverage: syncWarning, Incidents: []syncIncident{}, Errors: a.monitor.failures.Load(), Connected: a.client != nil && a.client.IsLoggedIn() && a.client.IsConnected()}
	if q.Chat != "" && !validChat.MatchString(q.Chat) {
		return nil, r, notFound
	}
	pn, lid := a.pairIDs(ctx, q.Chat)
	var indexed, history, offline, check, latest int64
	err := a.db.QueryRowContext(ctx, `SELECT
 coalesce(max(ts) FILTER(WHERE kind='indexed' AND (?='' OR chat IN (?,?))),0),
 coalesce(max(ts) FILTER(WHERE kind='history_batch'),0),
 coalesce(max(ts) FILTER(WHERE kind='offline_batch'),0),
 coalesce(max(ts) FILTER(WHERE kind='audit_ok'),0),
 (SELECT coalesce(max(timestamp),0) FROM messages WHERE ?='' OR chat_jid IN (?,?)),
 (SELECT count(*) FROM sync_jobs WHERE state IN ('queued','waiting')),
 (SELECT count(*) FROM sync_jobs WHERE state IN ('failed','empty')),
 (SELECT count(*) FROM sync_jobs WHERE state='empty'),
 coalesce(sum(n) FILTER(WHERE kind='empty_batch'),0),
 coalesce(sum(n) FILTER(WHERE kind='empty_unmatched'),0),
 coalesce(sum(n) FILTER(WHERE kind='window_timeout'),0),
 (SELECT count(*) FROM poll_events WHERE pending IS NOT NULL) FROM sync_state`, q.Chat, pn, lid, q.Chat, pn, lid).Scan(&indexed, &history, &offline, &check, &latest, &r.Pending, &r.Failed, &r.Empty, &r.EmptyBatches, &r.Unmatched, &r.Retries, &r.Votes)
	if err != nil {
		return nil, r, unavailable
	}
	for dest, v := range map[*string]int64{&r.Indexed: indexed, &r.History: history, &r.Offline: offline, &r.Check: check, &r.Latest: latest} {
		if v > 0 {
			*dest = stamp(v)
		}
	}
	rows, err := a.db.QueryContext(ctx, `SELECT kind,chat,ts,n FROM sync_state WHERE (kind LIKE 'error_%' OR kind IN ('disconnected','unindexed_event','window_empty','empty_unmatched','window_timeout','request_retry')) AND (?='' OR chat IN ('',?,?)) ORDER BY ts DESC LIMIT 30`, q.Chat, pn, lid)
	if err != nil {
		return nil, r, unavailable
	}
	defer rows.Close()
	for rows.Next() {
		var v syncIncident
		var ts int64
		if rows.Scan(&v.Kind, &v.Chat, &ts, &v.Count) != nil {
			return nil, r, unavailable
		}
		v.Last = stamp(ts)
		r.Incidents = append(r.Incidents, v)
	}
	return nil, r, rows.Err()
}
func (a *app) addSync(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{Name: "get_sync_status", Description: "Compteurs de lots vides et délais cumulés depuis la version 1.8.1. Les fenêtres vides restent non confirmées. État global, dernières écritures et anomalies. chat_jid exact facultatif filtre les écritures, dernier message et incidents. Une livraison hors ligne terminée ne garantit pas la couverture.", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, a.syncStatus)
}

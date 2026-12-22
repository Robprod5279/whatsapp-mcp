package main

import (
	"context"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow/types"
	"golang.org/x/text/unicode/norm"
)

var expand = strings.NewReplacer("œ", "oe", "ß", "ss", "æ", "ae", "ø", "o", "ł", "l")

func words(s string) []string {
	s = expand.Replace(strings.ToLower(norm.NFKD.String(s)))
	s = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, s)
	return strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}

// Bounded optimal string alignment, including adjacent transpositions.
func near(a, b string) bool {
	x, y := []rune(a), []rune(b)
	n, m := len(x), len(y)
	k := 1
	if n >= 8 {
		k = 2
	}
	if n < 4 || n > 80 || m < n-k || m > n+k {
		return false
	}
	var rows [3][83]int
	for j := 0; j <= m; j++ {
		rows[0][j] = j
	}
	for i := 1; i <= n; i++ {
		cur, prev := &rows[i%3], &rows[(i+2)%3]
		cur[0] = i
		for j := 1; j <= m; j++ {
			cost := 0
			if x[i-1] != y[j-1] {
				cost = 1
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && x[i-1] == y[j-2] && x[i-2] == y[j-1] {
				cur[j] = min(cur[j], rows[(i+1)%3][j-2]+1)
			}
		}
	}
	return rows[n%3][m] <= k
}

type term struct {
	raw, key string
	parts    []string
}

func prepare(s string) term {
	s = strings.TrimSpace(strings.ToLower(s))
	p := words(s)
	return term{s, strings.Join(p, ""), p}
}
func (q term) score(name string) int {
	if q.key == "" {
		if strings.Contains(strings.ToLower(name), q.raw) {
			return 80
		}
		return 0
	}
	p := words(name)
	full := strings.Join(p, "")
	if full == q.key {
		return 100
	}
	for i := 1; i < len(p); i++ {
		if strings.Join(p[i:], "")+strings.Join(p[:i], "") == q.key {
			return 98
		}
	}
	for _, w := range p {
		if w == q.key {
			return 93
		}
	}
	if strings.HasPrefix(full, q.key) {
		return 88
	}
	if strings.Contains(full, q.key) {
		return 80
	}
	if len(q.parts) <= len(p) && len(q.parts) <= 16 {
		used := make([]bool, len(p))
		best := 85
		for _, part := range q.parts {
			pos, rank := -1, 0
			for i, w := range p {
				if used[i] {
					continue
				}
				if w == part {
					pos, rank = i, 85
					break
				}
				if rank < 75 && strings.Contains(w, part) {
					pos, rank = i, 75
				}
				if rank == 0 && near(part, w) {
					pos, rank = i, 55
				}
			}
			if pos < 0 {
				best = 0
				break
			}
			used[pos] = true
			best = min(best, rank)
		}
		if best > 0 {
			return best
		}
	}
	if len(p) <= 12 {
		for i := 1; i < len(p); i++ {
			left, right := strings.Join(p[:i], ""), strings.Join(p[i:], "")
			if near(q.key, left) || near(q.key, right) || near(q.key, right+left) {
				return 52
			}
		}
	}
	if near(q.key, full) {
		return 50
	}
	return 0
}

type thread struct {
	Row
	lid   string
	names []string
	rank  int
	ts    int64
}

func (t *thread) match(q term) int {
	if q.raw == "" {
		return 1
	}
	if validChat.MatchString(q.raw) {
		if t.Chat == q.raw || t.lid == q.raw {
			return 120
		}
		return 0
	}
	if q.key != "" && strings.Trim(q.key, "0123456789") == "" {
		pn, ok := strings.CutSuffix(t.Chat, "@s.whatsapp.net")
		if !ok {
			return 0
		}
		num := q.key
		if len(num) > 5 {
			num = strings.TrimPrefix(num, "00")
		}
		local := ""
		if strings.HasPrefix(pn, "32") {
			local = "0" + pn[2:]
		}
		if pn == num || local == num {
			return 110
		}
		if strings.Contains(pn, num) || strings.Contains(local, num) {
			return 80
		}
		return 0
	}
	rank := q.score(t.Name)
	for _, n := range t.names {
		rank = max(rank, q.score(n))
	}
	if rank > 0 && t.Source == "memory" {
		rank += 2
	}
	return rank
}
func stamp(ts int64) string { return time.Unix(ts, 0).UTC().Format(time.RFC3339) }

// Use the current device directory on every read. Only WhatsApp's ID
// mapping can join two histories. Names never establish identity.
func (a *app) directory(ctx context.Context, b Book, includeSaved bool) (map[string]*thread, error) {
	var contacts map[types.JID]types.ContactInfo
	var err error
	if a.client != nil && a.client.Store != nil && a.client.Store.Contacts != nil {
		contacts, err = a.client.Store.Contacts.GetAllContacts(ctx)
		if err != nil {
			return nil, err
		}
	}
	all := map[string]*thread{}
	get := func(id string) *thread {
		pn, lid := a.pairIDs(ctx, id)
		if all[pn] == nil {
			all[pn] = &thread{Row: Row{Chat: pn, NoHistory: true}, lid: lid}
		}
		return all[pn]
	}
	rows, err := a.db.QueryContext(ctx, "SELECT jid,name,last_message_time FROM chats ORDER BY last_message_time DESC,jid")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		var ts int64
		if err = rows.Scan(&id, &name, &ts); err != nil {
			return nil, err
		}
		t := get(id)
		if t.NoHistory {
			t.NoHistory = false
			t.ts = ts
			t.Time = stamp(ts)
		}
		if name != "" {
			t.names = append(t.names, name)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if includeSaved {
		for j, c := range contacts {
			if (c.FullName != "" || c.FirstName != "") && (j.Server == types.DefaultUserServer || j.Server == types.HiddenUserServer) {
				get(j.ToNonAD().String())
			}
		}
	}
	for _, t := range all {
		var info [2]types.ContactInfo
		for i, s := range []string{t.Chat, t.lid} {
			if s != "" {
				j, _ := types.ParseJID(s)
				info[i] = contacts[j]
			}
		}
		add := func(source string, names ...string) {
			for _, n := range names {
				if strings.TrimSpace(n) == "" {
					continue
				}
				if t.Name == "" {
					t.Name = n
					t.Source = source
				}
				t.names = append(t.names, n)
			}
		}
		add("address_book", info[0].FullName, info[1].FullName, info[0].FirstName, info[1].FirstName)
		add("profile", info[0].BusinessName, info[1].BusinessName, info[0].PushName, info[1].PushName)
		if t.Name == "" && len(t.names) > 0 {
			t.Name = t.names[0]
			t.Source = "history"
		}
	}
	for _, e := range b {
		if e.Kind != "contact" {
			continue
		}
		t := get(e.jid())
		t.Name = e.Text
		t.Source = "memory"
		t.names = append(t.names, e.Aliases...)
	}
	return all, nil
}

func (a *app) read(ctx context.Context, q Query, chats bool) (*mcp.CallToolResult, Result, error) {
	if q.Limit <= 0 || q.Limit > 100 {
		q.Limit = 30
	}
	q.Offset = max(0, q.Offset)
	b, err := a.loadBook(ctx, a.db)
	if err != nil {
		return nil, Result{}, unavailable
	}
	filter, search := prepare(q.Chat), prepare(q.Search)
	if q.Chat != "" && filter.raw == "" {
		return nil, Result{}, notFound
	}
	if chats && filter.raw == "" {
		filter, search = search, term{}
	}
	all, err := a.directory(ctx, b, filter.raw != "")
	if err != nil {
		return nil, Result{}, unavailable
	}
	lo,hi,err:=messageRange(q)
	if err!=nil{return nil,Result{},err}
	r := Result{Coverage:syncWarning,Items: []Row{}, Preferences: b.prefs("", "")}
	var selected *thread
	if chats || filter.raw != "" {
		var matches []*thread
		for _, t := range all {
			if chats && (q.Start!="" || q.End!="") && (t.NoHistory || t.ts<lo || t.ts>=hi){continue}
			if t.NoHistory && filter.raw == "" {
				continue
			}
			t.rank = t.match(filter)
			if t.rank > 0 && (!chats || t.match(search) > 0) {
				matches = append(matches, t)
			}
		}
		sort.Slice(matches, func(i, j int) bool {
			a, b := matches[i], matches[j]
			if a.rank != b.rank {
				return a.rank > b.rank
			}
			if a.ts != b.ts {
				return a.ts > b.ts
			}
			return a.Chat < b.Chat
		})
		if len(matches) == 1 {
			selected = matches[0]
			r.Preferences = b.prefs(selected.Chat, selected.lid)
		}
		if chats || len(matches) != 1 {
			r.Total = len(matches)
			if !chats {
				// A one-message preview must still show multiple choices.
				q.Limit = max(q.Limit, 2)
			}
			start := min(q.Offset, r.Total)
			for _, t := range matches[start : start+min(q.Limit, r.Total-start)] {
				if chats {
					r.Items = append(r.Items, t.Row)
				} else {
					r.Candidates = append(r.Candidates, t.Row)
				}
			}
			return nil, r, nil
		}
	}
	stmt := `SELECT chat_jid,sender,content,is_from_me,timestamp,m.id,coalesce(e.ms,0),
 coalesce(b.kind,''),coalesce(b.filename,''),coalesce(b.mime,''),coalesce(b.size,0),b.ref IS NOT NULL
 FROM messages m LEFT JOIN sync_edits e ON e.chat=m.chat_jid AND e.mid=m.id LEFT JOIN attachments b ON b.chat=m.chat_jid AND b.id=m.id WHERE timestamp>=? AND timestamp<?`
	args:=[]any{lo,hi}
	if selected != nil {
		stmt += " AND chat_jid IN (?,?)"
		args = append(args,selected.Chat,selected.lid)
	}
	rows, err := a.db.QueryContext(ctx, stmt+" ORDER BY timestamp DESC,e.ms DESC,(b.ref IS NOT NULL) DESC,(b.kind IS NOT NULL) DESC,chat_jid,m.id", args...)
	if err != nil {
		return nil, r, unavailable
	}
	defer rows.Close()
	seen := map[string]*thread{}
	for _, t := range all {
		seen[t.Chat] = t
		if t.lid != "" {
			seen[t.lid] = t
		}
	}
	var oldest int64
	ids := map[string]bool{}
	phrase := " " + strings.Join(search.parts, " ") + " "
	if search.key != "" {
		r.Whole = new(int)
	}
	for rows.Next() {
		var id string
		var v Row
		var meta Metadata
		var hasRef bool
		var ts,edited int64
		if rows.Scan(&v.Chat, &v.Sender, &v.Text, &v.Mine, &ts, &id,&edited, &meta.Kind, &meta.Name, &meta.MIME, &meta.Size, &hasRef) != nil {
			return nil, r, unavailable
		}
		if edited>0 {v.Edited=time.UnixMilli(edited).UTC().Format(time.RFC3339Nano)}
		if t:=seen[v.Chat];t!=nil && t.lid!="" {
			key:=t.Chat+"#"+id
			if ids[key]{continue}
			ids[key]=true
		}
		if search.key != "" {
			parts := words(v.Text + " " + meta.Name)
			if strings.Contains(" "+strings.Join(parts, " ")+" ", phrase) {
				*r.Whole++
			} else if !strings.Contains(strings.Join(parts, ""), search.key) {
				continue
			}
		} else if !strings.Contains(v.Text+" "+meta.Name, search.raw) {
			continue
		}
		oldest = ts
		r.Total++
		if r.Total <= q.Offset || len(r.Items) >= q.Limit {
			continue
		}
		v.ID = id
		v.AttachmentStatus = "absent"
		if meta.Kind != "" {
			meta.Chat = v.Chat
			v.Attachment = &meta
			v.AttachmentStatus = "present"
			if !hasRef {
				v.AttachmentStatus = "inaccessible"
			}
		}
		if t := seen[v.Chat]; t != nil {
			v.Chat = t.Chat
			v.Name = t.Name
			v.Source = t.Source
		}
		if utf8.RuneCountInString(v.Text) > 4096 {
			v.Text = string([]rune(v.Text)[:4096])
		}
		v.Time = stamp(ts)
		r.Items = append(r.Items, v)
	}
	if r.Total > 0 {
		r.Oldest = stamp(oldest)
	}
	if rows.Err() != nil {
		return nil, r, unavailable
	}
	return nil, r, nil
}

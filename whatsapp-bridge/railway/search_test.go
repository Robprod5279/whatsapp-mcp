package main

import (
	"context"
	"fmt"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"testing"
)

type contactFixture struct {
	store.ContactStore
	entries map[types.JID]types.ContactInfo
}

func (c contactFixture) GetAllContacts(context.Context) (map[types.JID]types.ContactInfo, error) {
	return c.entries, nil
}

func TestDirectory(t *testing.T) {
	ctx := t.Context()
	pn := "12025550123@s.whatsapp.net"
	lid := "987654321@lid"
	j, _ := types.ParseJID(pn)
	other, _ := types.ParseJID("32400000123@s.whatsapp.net")
	absent, _ := types.ParseJID("12025550129@s.whatsapp.net")
	contacts := contactFixture{entries: map[types.JID]types.ContactInfo{
		j:      {FullName: "Amélie Du-Pont"},
		other:  {FullName: "Amélie Delta"},
		absent: {FullName: "Victor Test"},
	}}
	a := &app{db: openStore(t.TempDir() + "/test.db"), client: &whatsmeow.Client{Store: &store.Device{LIDs: linkedTest{}, Contacts: contacts}}}
	defer a.db.Close()
	check(a.initMemory(testKey, ""))
	a.save(lid, "", "1", "1", "École", 1, false)
	a.save(pn, "", "1", "1", "École", 1, false)
	a.save(pn, "", "2", "2", "ECOLE", 2, false)
	for i := 3; i <= 120; i++ {
		a.save(lid, "", "m"+fmt.Sprint(i), "3", "recent", int64(i), true)
	}
	a.save(other.String(), "", "x", "x", "school", 500, false)
	read := func(q Query, chats bool) Result {
		_, r, err := a.read(ctx, q, chats)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, s := range []string{"DuPont", "Amelie dupont", "Dupont AMÉLIE", "dupo", "Dpuont", "Dupont Ameli", "Amèlie-Du.Pont", "+1 202 555 0123", "5550123", pn, lid} {
		r := read(Query{Search: s}, true)
		if r.Total != 1 || r.Items[0].Chat != pn || r.Items[0].Source != "address_book" {
			t.Fatal(s, r)
		}
	}
	if r := read(Query{Search: "0400 00.01.23"}, true); r.Total != 1 || r.Items[0].Chat != other.String() {
		t.Fatal(r)
	}
	if r := read(Query{Search: "987654321"}, true); r.Total != 0 {
		t.Fatal(r)
	}
	if r := read(Query{Search: "Victor"}, true); r.Total != 1 || !r.Items[0].NoHistory {
		t.Fatal(r)
	}
	if r := read(Query{Chat: "Amelie"}, false); len(r.Candidates) != 2 || len(r.Items) != 0 {
		t.Fatal(r)
	}
	if r := read(Query{Chat: "unknown"}, false); r.Total != 0 {
		t.Fatal(r)
	}
	for _, s := range []string{"Dupont Amelie", pn, lid} {
		r := read(Query{Chat: s, Search: "ecole", Limit: 1, Offset: 1}, false)
		if r.Total != 2 || r.Whole == nil || *r.Whole != 2 || r.Oldest != stamp(1) || len(r.Items) != 1 || r.Items[0].Text != "École" {
			t.Fatal(r)
		}
	}
	contacts.entries[j] = types.ContactInfo{FullName: "Amélie Delta"}
	if r := read(Query{Chat: "amélie delta"}, false); len(r.Candidates) != 2 || len(r.Items) > 0 {
		t.Fatal(r)
	}
	if r := read(Query{Search: "Dupont"}, true); r.Total != 0 {
		t.Fatal(r)
	}
	contacts.entries[absent] = types.ContactInfo{FullName: "Amélie Delta"}
	if r := read(Query{Chat: "Amelie Delta", Limit: 1}, false); r.Total != 3 || len(r.Candidates) < 2 || len(r.Items) != 0 {
		t.Fatal(r)
	}
	delete(contacts.entries, absent)
	contacts.entries[j] = types.ContactInfo{FullName: "Delta"}
	if r := read(Query{Search: "Delta", Limit: 1}, true); r.Total != 2 || r.Items[0].Chat != pn {
		t.Fatal(r)
	}
}

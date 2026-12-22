package main

import (
	"strconv"
	"testing"
)

func TestMediaHistoryWindows(t *testing.T) {
	a := fakeApp(t)
	a.save(voterPN, "", "unrelated", "", "hello", 900, false)
	for k := 1; k <= 80; k++ {
		body := "text"
		if k == 17 || k == 79 {
			body = "invoice.PDF"
		}
		a.save(group, "", strconv.Itoa(k), "", body, int64(k), k == 27)
	}
	anchors, err := mediaAnchors(a.db)
	if err != nil || len(anchors) != 2 || anchors[0].ID != "80" || anchors[1].ID != "27" || !anchors[1].IsFromMe || anchors[1].Chat.String() != group {
		t.Fatal(anchors, err)
	}
	for _, expected := range []bool{true, false} {
		if ok, err := claimMediaRun(a.db, "test"); ok != expected || err != nil {
			t.Fatal(ok, err)
		}
	}
}

func TestSelectedAnchors(t *testing.T) {
	a := fakeApp(t)
	for k := 1; k <= 8; k++ {
		a.save(group, "", strconv.Itoa(k), "", "hello", int64(k), k == 4)
	}
	a.save(voterPN, "", "other", "", "text", 2, false)
	got, err := selectedAnchors(a.db, "1,2,4,8,99")
	if err != nil || len(got) != 2 || got[0].ID != "4" || !got[0].IsFromMe || got[1].ID != "8" {
		t.Fatal(got, err)
	}
	if _, err = selectedAnchors(a.db, "oops"); err == nil {
		t.Fatal("bad selection")
	}
}

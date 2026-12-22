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

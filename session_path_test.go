package main

import (
	"strings"
	"testing"
)

func TestFindSessionByPath(t *testing.T) {
	a := &App{store: &Store{dir: t.TempDir()}, noEvents: true}
	put := func(name, folder string) Session {
		s, err := a.store.Put(Session{Name: name, Folder: folder, Kind: "ssh", Host: "10.0.0.1", Port: 22}, "", false)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	hq := put("core-sw", "01. Company/HQ")
	br := put("core-sw", "01. Company/Branch")
	top := put("PNET_LAB", "")
	if sessionPath(hq) != "01. Company/HQ/core-sw" || sessionPath(top) != "PNET_LAB" {
		t.Fatalf("paths: %q %q", sessionPath(hq), sessionPath(top))
	}
	for q, want := range map[string]string{
		"01. Company/HQ/core-sw":     hq.ID,
		"01. company/branch/CORE-SW": br.ID,
		" /01. Company/HQ/core-sw/ ": hq.ID,
		"PNET_LAB":                   top.ID,
		br.ID:                        br.ID,
	} {
		got, err := a.findSession(q)
		if err != nil || got.ID != want {
			t.Errorf("%q -> %v %v", q, got.Name, err)
		}
	}
	// The bare name is ambiguous; the path is how to tell them apart.
	if _, err := a.findSession("core-sw"); err == nil || !strings.Contains(err.Error(), "share that name") {
		t.Fatalf("err=%v", err)
	}
}

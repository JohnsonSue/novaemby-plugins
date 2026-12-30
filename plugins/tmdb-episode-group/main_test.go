package main

import (
	"testing"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestParseConfigDefaults(t *testing.T) {
	cfg := parseConfig(sdk.Config{
		"tmdbKey":   " key ",
		"tmdbAuth":  "bearer",
		"language":  "zh-CN",
		"serverUrl": "http://127.0.0.1:8096/",
		"apiKey":    "hostkey",
	})
	if cfg.TMDBKey != "key" || !cfg.TMDBBearer {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
	if !cfg.HostEnabled || cfg.HostRoot != "http://127.0.0.1:8096" {
		t.Fatalf("host not enabled: %+v", cfg)
	}
	if cfg.TMDBConcurrency != 3 || cfg.CacheHours != 12 || cfg.BatchLimit != 20 || cfg.WriteMode != "fill" {
		t.Fatalf("defaults wrong: %+v", cfg)
	}
	onlyKey := parseConfig(sdk.Config{"tmdbKey": "k", "serverUrl": "http://127.0.0.1:8096"})
	if onlyKey.HostEnabled {
		t.Fatal("host must require both url and key")
	}
}

func TestLayoutFingerprintStableAndSensitive(t *testing.T) {
	rows := []LocalRow{
		{ItemID: "1", Season: 1, Number: 1, Title: "A"},
		{ItemID: "2", Season: 1, Number: 2, Title: "B"},
	}
	g := mapping.Group{ID: "5eb730dfca7ec6001f7beb51", Parts: []mapping.Part{{
		Order: 1,
		Episodes: []mapping.Episode{
			{Order: 1, ID: 12, Show: 71446},
			{Order: 0, ID: 11, Show: 71446},
		},
	}}}
	ids := []string{g.ID}
	details := map[string]mapping.Group{g.ID: g}
	fp1 := layoutFingerprint(71446, rows, ids, details)
	// Reordering the episodes inside a part and changing titles must not change the structure hash.
	g2 := g
	g2.Parts = []mapping.Part{{Order: 1, Episodes: []mapping.Episode{
		{Order: 0, ID: 11, Show: 71446},
		{Order: 1, ID: 12, Show: 71446},
	}}}
	rows2 := []LocalRow{
		{ItemID: "1", Season: 1, Number: 1, Title: "changed"},
		{ItemID: "2", Season: 1, Number: 2, Title: "changed"},
	}
	if fp2 := layoutFingerprint(71446, rows2, ids, map[string]mapping.Group{g.ID: g2}); fp2 != fp1 {
		t.Fatal("fingerprint should be order and title insensitive")
	}
	// Adding a local episode changes the fingerprint.
	rows3 := append(append([]LocalRow(nil), rows...), LocalRow{ItemID: "3", Season: 1, Number: 3})
	if fp3 := layoutFingerprint(71446, rows3, ids, details); fp3 == fp1 {
		t.Fatal("fingerprint should change when local rows change")
	}
	// Changing an episode ID inside a group changes the fingerprint.
	g3 := mapping.Group{ID: g.ID, Parts: []mapping.Part{{Order: 1, Episodes: []mapping.Episode{
		{Order: 0, ID: 99, Show: 71446},
		{Order: 1, ID: 12, Show: 71446},
	}}}}
	if fp4 := layoutFingerprint(71446, rows, ids, map[string]mapping.Group{g.ID: g3}); fp4 == fp1 {
		t.Fatal("fingerprint should change when group layout changes")
	}
}

func TestLocalVectorAndDate(t *testing.T) {
	rows := []LocalRow{
		{ItemID: "a", Season: 1, Number: 1},
		{ItemID: "b", Season: 1, Number: 2},
		{ItemID: "c", Season: 2, Number: 1},
		{ItemID: "d", Season: 0, Number: 1},
	}
	snap := mapping.Snapshot{TV: 71446, Rows: toMappingRows(rows), LocalComplete: true, ListComplete: true}
	if d := mapping.Evaluate(snap); d.State != "no_exact" || d.Local[1] != 2 || d.Local[2] != 1 || len(d.Local) != 2 {
		t.Fatal(d)
	}
	// A gap in the episode numbers makes the local structure incomplete.
	gap := []LocalRow{{ItemID: "a", Season: 1, Number: 1}, {ItemID: "b", Season: 1, Number: 3}}
	snap.Rows = toMappingRows(gap)
	if mapping.Evaluate(snap).State != "incomplete" {
		t.Fatal("gap must not be treated as a complete structure")
	}
	if !validDate("2017-12-20") || validDate("2017-13-40") || validDate("") {
		t.Fatal("date validation wrong")
	}
	if groupTypeName(4) != "Digital" || groupTypeName(99) == "" {
		t.Fatal("group type label wrong")
	}
}

func TestConvertGroupRejectsMissingOrder(t *testing.T) {
	raw := rawGroup{groupRef: groupRef{ID: "5eb730dfca7ec6001f7beb51", Name: "g"}, Groups: []rawPart{{}}}
	g := convertGroup(raw)
	if g.Parts[0].Order != -1 {
		t.Fatal("missing part order must become -1 so mapping marks the group invalid")
	}
	d := mapping.Evaluate(mapping.Snapshot{
		TV:            71446,
		Rows:          []mapping.Local{{Pos: mapping.Pos{Season: 1, Number: 1}}},
		IDs:           []string{g.ID},
		Details:       map[string]mapping.Group{g.ID: g},
		LocalComplete: true,
		ListComplete:  true,
	})
	if d.State != "incomplete" || d.AutoID != "" {
		t.Fatalf("invalid group must not produce a decision: %+v", d)
	}
}

package integration

import (
	"context"
	"testing"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
	"github.com/Mzxya/novaemby-plugins/sdk"
)

type mock struct {
	active bool
	calls  int
}

const groupID = "5eb730dfca7ec6001f7beb51"

func (m *mock) Local(l, i string, tv int, p mapping.Pos) (mapping.Record, bool) {
	return mapping.Record{Scope: mapping.Scope{Library: l, Series: "S", TV: tv}, Mode: "manual", GroupID: groupID, Fingerprint: "v"}, m.active
}
func (m *mock) CachedGroup(ctx context.Context, r mapping.Record, l string) (mapping.Group, bool) {
	m.calls++
	return mapping.Group{ID: groupID, Parts: []mapping.Part{{Order: 1, Episodes: []mapping.Episode{{Order: 0, Show: 71446, ID: 123, Still: "/abc.jpg", Title: "测试"}}}}}, true
}
func TestHook(t *testing.T) {
	src := &mock{}
	fn := Metadata(src)
	n := 1
	r := &sdk.MetadataRequest{Context: context.Background(), Type: "Episode", LibraryID: "L", ID: "i", SeasonNumber: &n, EpisodeNumber: &n, SeriesProviderID: map[string]string{"tmdb": "71446"}, MissingImages: []string{"Primary"}}
	if v, _ := fn(nil, r); v != nil || src.calls != 0 {
		t.Fatal("unmapped")
	}
	src.active = true
	if v, e := fn(nil, r); e != nil || v == nil || v.ProviderIDs["Tmdb"] != "123" || len(v.Images) != 1 || v.Images[0].URL != "https://image.tmdb.org/t/p/w780/abc.jpg" {
		t.Fatal(v, e)
	}
	for _, path := range []string{"/../a.jpg", "//example.com/a.jpg", "/a.jpg?key=x", "https://example.com/a.jpg"} {
		if StillURL(path) != "" {
			t.Fatal("invalid still path accepted")
		}
	}
	r.ProviderIDs = map[string]string{"Tmdb": "456"}
	if v, _ := fn(nil, r); v != nil {
		t.Fatal("existing ID conflicts")
	}
}
func TestConfig(t *testing.T) {
	c := sdk.Config{"tmdbKey": " \teyJtest.body.end\n", "language": "zh-CN"}
	if err := Configure(nil)(nil, c); err != nil {
		t.Fatal(err)
	}
	c["imageBase"], c["tmdbAuth"] = "https://example.org", "obsolete"
	c["writeMode"], c["writeStills"] = "replace", true
	if err := Configure(nil)(nil, c); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{" \t", "Bearer eyJtest.body.end", "bad key"} {
		c["tmdbKey"] = raw
		if Configure(nil)(nil, c) == nil {
			t.Fatal("invalid credential accepted")
		}
	}
	c["tmdbKey"] = "test"
	c["serverUrl"] = "http://127.0.0.1:8096/"
	if Configure(nil)(nil, c) == nil {
		t.Fatal("missing key")
	}
	c["apiKey"] = "test"
	if e := Configure(nil)(nil, c); e != nil {
		t.Fatal(e)
	}
	for _, raw := range []string{"ftp://localhost", "https://a:b@host", "http://host:70000", "http://host/path", "https://host?query=1"} {
		if _, e := HostRoot(raw); e == nil {
			t.Fatal(raw)
		}
	}
}

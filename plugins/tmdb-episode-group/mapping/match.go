// Package mapping compares verified local positions with TMDB episode groups.
// It has no network, SDK or database dependencies.
package mapping

import (
	"cmp"
	"errors"
	"maps"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var gid = regexp.MustCompile("^[0-9a-f]{24}$")
var groupPath = regexp.MustCompile("^/(?:[a-zA-Z]{2,3}(?:-[a-zA-Z]{2,4}){0,2}/)?tv/([1-9][0-9]*)(?:-[^/]+)?/episode_group/([0-9a-fA-F]{24})/?$")

// ParseRef never fetches a pasted URL. Callers obtain members from the selected show's list.
func ParseRef(input string, tv int, members []string) (string, error) {
	bad := errors.New("无效链接、剧集不符或组不在本剧候选列表中")
	if tv <= 0 {
		return "", bad
	}
	raw := strings.TrimSpace(input)
	id := strings.ToLower(raw)
	if !gid.MatchString(id) {
		if !strings.Contains(raw, "://") {
			raw = "https://" + raw
		}
		u, e := url.Parse(raw)
		if e != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return "", bad
		}
		switch strings.ToLower(u.Host) {
		case "www.themoviedb.org", "m.themoviedb.org", "themoviedb.org":
		default:
			return "", bad
		}
		m := groupPath.FindStringSubmatch(u.Path)
		if m == nil || m[1] != strconv.Itoa(tv) {
			return "", bad
		}
		id = strings.ToLower(m[2])
	}
	for _, v := range members {
		if v == id {
			return id, nil
		}
	}
	return "", bad
}

type Pos struct{ Season, Number int }
type Local struct {
	Pos
	Title string
	// Range set when the position is expanded from a multi-episode item.
	Range bool
}

// Decode order into pointers before constructing these values. Reject absent/null order.
// Use -1 for unknown positions. Never coerce an absent order to 0.
type Episode struct {
	Order, ID, Show                 int
	Title, Overview, AirDate, Still string
}
type Part struct {
	Order    int
	Episodes []Episode
}
type Network struct {
	ID   int
	Name string
}
type Group struct {
	Type        int
	Network     Network
	Description string
	ID, Name    string
	Parts       []Part
}
type Vector map[int]int
type Snapshot struct {
	Main                        Vector
	Networks                    []Network
	TV                          int
	Rows                        []Local
	IDs                         []string // complete list from /3/tv/{id}/episode_groups
	Details                     map[string]Group
	LocalComplete, ListComplete bool
}
type Candidate struct {
	PlatformName string `json:"-"`
	Unavailable  bool   `json:"unavailable,omitempty"`
	ID           string `json:"id"`
	Name         string `json:"name"`
	Counts       Vector `json:"counts"`
	Exact        bool   `json:"exact"`
	Same         int    `json:"same"`
	Matched      int    `json:"matched"`
	Total        int    `json:"total"`
	Reason       string `json:"reason"`
}
type Decision struct {
	NeedsConfirm bool        `json:"needsConfirm"`
	Local        Vector      `json:"localCounts"`
	Groups       []Candidate `json:"groups"`
	ExactCount   int         `json:"exactCount"`
	State        string      `json:"state"`
	AutoID       string      `json:"autoGroupId,omitempty"`
}

// A position with conflicting IDs still counts once, but can never resolve.
// Valid IDs are positive, so the zero value records a permanent conflict.
type index map[Pos]Episode

func build(tv int, g Group) (index, bool) {
	n := 0
	for _, part := range g.Parts {
		n += len(part.Episodes)
	}
	idx := make(index, min(n, 4096))
	valid := tv > 0 && gid.MatchString(g.ID) && len(g.Parts) > 0
	seen := map[int]bool{}
	hasEpisode := false
	for _, s := range g.Parts {
		if s.Order < 0 || seen[s.Order] {
			valid = false
			continue
		}
		seen[s.Order] = true
		// TMDB groups may contain an empty sub-group (for example an
		// "Extras & Behind the Scenes" part with zero episodes). It carries no
		// positions and must not invalidate the whole group.
		if len(s.Episodes) == 0 {
			continue
		}
		hasEpisode = true
		for _, e := range s.Episodes {
			if e.Order < 0 || e.Order >= 100000 || e.ID <= 0 || e.Show != tv {
				valid = false
				continue
			}
			p := Pos{s.Order, e.Order + 1}
			if prev, exists := idx[p]; exists && prev.ID != e.ID {
				idx[p] = Episode{}
			} else {
				idx[p] = e
			}
		}
	}
	if !hasEpisode {
		valid = false
	}
	return idx, valid
}

// ValidGroup reports whether a group layout can be used for mapping (ignoring
// harmless empty sub-groups).
func ValidGroup(tv int, g Group) bool {
	_, ok := build(tv, g)
	return ok
}

// Resolve is the shared conservative lookup for preview, scrape and metadata.
// A multi-ID bucket counts once, but cannot supply a single episode ID.
func Resolve(tv int, g Group, p Pos) (Episode, bool) {
	return Resolver(tv, g)(p)
}

// Resolver builds the index once for a whole preview or write batch.
func Resolver(tv int, g Group) func(Pos) (Episode, bool) {
	idx, ok := build(tv, g)
	return func(p Pos) (Episode, bool) {
		if ok && p.Season > 0 && p.Number > 0 {
			e := idx[p]
			return e, e.ID > 0
		}
		return Episode{}, false
	}
}
func shape[T any](items map[Pos]T) (Vector, bool) {
	counts := Vector{}
	max := Vector{}
	for p := range items {
		if p.Season == 0 {
			continue
		}
		if p.Season < 0 || p.Number <= 0 {
			return counts, false
		}
		counts[p.Season]++
		if max[p.Season] < p.Number {
			max[p.Season] = p.Number
		}
	}
	for k, n := range counts {
		if max[k] != n {
			return counts, false
		}
	}
	return counts, len(counts) > 0
}

var generic = regexp.MustCompile("^(第?[0-9]+[集话話]?|s[0-9]+e[0-9]+|ep(isode)?[0-9]+)$")

func norm(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
	if generic.MatchString(s) {
		return ""
	}
	return s
}
func localIndex(rows []Local) (map[Pos]string, bool) {
	m := make(map[Pos]string, len(rows))
	valid := true
	for _, r := range rows {
		if r.Season == 0 {
			continue
		}
		if r.Season < 0 || r.Number <= 0 {
			valid = false
			continue
		}
		t := ""
		if !r.Range && r.Title != "" {
			t = norm(r.Title)
		}
		if old, exists := m[r.Pos]; exists && old != t {
			t = ""
		}
		m[r.Pos] = t
	}
	return m, valid
}

// Prefer an explicit network. Never infer initialisms such as CN from Cartoon Network.
func (s Snapshot) platform(g Group) string {
	name := strings.TrimSpace(g.Network.Name)
	for _, n := range s.Networks {
		if n.ID > 0 && n.ID == g.Network.ID || name != "" && strings.EqualFold(name, strings.TrimSpace(n.Name)) {
			return cmp.Or(n.Name, name, strconv.Itoa(n.ID))
		}
	}
	text := strings.ToLower(g.Name + "\n" + g.Description)
	for _, n := range s.Networks {
		key := strings.ToLower(strings.TrimSpace(n.Name))
		if utf8.RuneCountInString(norm(key)) >= 3 && strings.Contains(text, key) {
			return n.Name
		}
	}
	return ""
}

func preferredType(t int) bool { return t == 1 || t == 7 || t == 4 }

func Evaluate(s Snapshot) Decision {
	loc, known := localIndex(s.Rows)
	v, ok := shape(loc)
	d := Decision{Local: v, Groups: []Candidate{}}
	complete := known && ok && s.TV > 0 && s.LocalComplete && s.ListComplete
	seen := map[string]bool{}
	hits := 0
	for _, id := range s.IDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		g, found := s.Details[id]
		c := Candidate{ID: id, Name: g.Name, Counts: Vector{}}
		if !found || id != g.ID || !gid.MatchString(id) {
			complete = false
			c.Unavailable = true
			c.Reason = "详情缺失或 ID 不符"
			d.Groups = append(d.Groups, c)
			continue
		}
		if g.Parts != nil && len(g.Parts) == 0 {
			c.Unavailable = true
			c.Reason = "数据异常，空剧集组无可映射分集"
			d.Groups = append(d.Groups, c)
			continue
		}
		idx, valid := build(s.TV, g)
		counts, continuous := shape(idx)
		c.Counts = counts
		for k, n := range v {
			if counts[k] == n {
				c.Same++
			}
		}
		for p, e := range idx {
			if p.Season <= 0 || e.ID == 0 || loc[p] == "" {
				continue
			}
			if t := norm(e.Title); t != "" {
				c.Total++
				if t == loc[p] {
					c.Matched++
				}
			}
		}
		switch {
		case !valid || !continuous:
			complete = false
			c.Unavailable = true
			c.Reason = "组数据异常或集序不连续，待核对"
		case !known || !ok || !s.LocalComplete:
			c.Reason = "本地数据不完整"
		case c.Same == len(v) && len(counts) == len(v):
			c.Exact = true
			c.PlatformName = s.platform(g)
			c.Reason = "正片各季集数完全相同"
			d.ExactCount++
			if c.PlatformName != "" {
				hits++
			}
			if d.ExactCount == 1 || c.PlatformName != "" {
				d.AutoID = id
			}
		default:
			c.Reason = "季号集合或集数不同，仅供手选"
		}
		d.Groups = append(d.Groups, c)
	}
	d.decide(s, complete, hits)
	d.rank(s.Details)
	return d
}

func (d *Decision) decide(s Snapshot, complete bool, hits int) {
	// Count eligible groups before sorting. A title score or type cannot break a tie.
	d.NeedsConfirm = d.ExactCount > 0 && len(d.Local) < len(s.Main) && hits == 0
	switch {
	case len(s.Main) > 0 && maps.Equal(d.Local, s.Main):
		d.State = "aligned"
	case !complete || len(s.Main) == 0 && d.ExactCount > 0:
		d.State = "incomplete"
	case d.NeedsConfirm:
		d.State = "needs_confirm"
	case d.ExactCount == 1:
		d.State = "unique"
	case hits == 1:
		d.State = "platform"
	case d.ExactCount > 1:
		d.State = "ambiguous"
	default:
		d.State = "no_exact"
	}
	if d.State != "unique" && d.State != "platform" {
		d.AutoID = ""
	}
}

func (d *Decision) rank(details map[string]Group) {
	sort.Slice(d.Groups, func(i, j int) bool {
		a, b := d.Groups[i], d.Groups[j]
		if a.Exact != b.Exact {
			return a.Exact
		}
		if (a.PlatformName != "") != (b.PlatformName != "") {
			return a.PlatformName != ""
		}
		xType, yType := preferredType(details[a.ID].Type), preferredType(details[b.ID].Type)
		if xType != yType {
			return xType
		}
		if a.Same != b.Same {
			return a.Same > b.Same
		}
		if (a.Total == 0) != (b.Total == 0) {
			return a.Total > 0
		}
		x, y := int64(a.Matched)*int64(b.Total), int64(b.Matched)*int64(a.Total)
		if x != y {
			return x > y
		}
		return a.ID < b.ID
	})
}

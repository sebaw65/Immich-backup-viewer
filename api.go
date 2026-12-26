package main

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/text/unicode/norm"
)

type M = map[string]any

func send(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		logf("answer not sent: %v", err)
	}
}

func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(M{"message": msg, "error": http.StatusText(code), "statusCode": code})
}

func iso(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z") }
func isoNull(ms int64) any {
	if ms == 0 {
		return nil
	}
	return iso(ms)
}
func null(s string) any {
	if s == "" {
		return nil
	}
	return s
}
func num(n int64) any {
	if n == 0 {
		return nil
	}
	return n
}
func ptr(f Num) any {
	if !f.OK {
		return nil
	}
	return f.V
}
func dur(n int64) any {
	if n < 0 {
		return nil
	}
	return n
}

// fold makes text comparable without case and diacritics ("Łódź" = "lodz").
func fold(s string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(s) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		switch r = unicode.ToLower(r); r {
		case 'ł':
			r = 'l'
		case 'ø':
			r = 'o'
		}
		b.WriteRune(r)
	}
	return b.String()
}

func userDto(u *User) M {
	if u == nil {
		return M{"id": "", "email": "", "name": "", "avatarColor": "primary", "profileImagePath": "", "profileChangedAt": iso(0)}
	}
	return M{"id": u.ID, "email": u.Email, "name": u.Name, "avatarColor": u.Avatar, "profileImagePath": u.ProfileImage, "profileChangedAt": iso(u.ProfileChanged)}
}

func personDto(p *Person) M {
	m := M{"id": p.ID, "name": p.Name, "birthDate": null(p.Birth), "thumbnailPath": p.Thumb, "isHidden": p.Hidden,
		"isFavorite": p.Favorite, "updatedAt": iso(p.Updated), "otherPeople": []any{}, "sharedBy": []any{}, "sharedWith": []any{}}
	if p.Color != "" {
		m["color"] = p.Color
	}
	return m
}

func tagDto(t *Tag) M {
	name := t.Value[strings.LastIndex(t.Value, "/")+1:]
	m := M{"id": t.ID, "name": name, "value": t.Value, "createdAt": iso(t.Created), "updatedAt": iso(t.Updated)}
	if t.Color != "" {
		m["color"] = t.Color
	}
	if t.Parent != "" {
		m["parentId"] = t.Parent
	}
	return m
}

func (s *View) assetDto(a *Asset) M {
	l := s.lib()
	e := a.Exif
	tags, people, seen := []any{}, []any{}, map[string]bool{}
	for _, id := range a.Tags {
		if t := l.tagByID[id]; t != nil {
			tags = append(tags, tagDto(t))
		}
	}
	for _, f := range a.Faces {
		if p := s.personOf(&l.Faces[f]); p != nil && !seen[p.ID] {
			seen[p.ID] = true
			people = append(people, personDto(p))
		}
	}
	var stack any
	if n := l.stackSize(a); n > 1 {
		stack = M{"id": a.Stack, "primaryAssetId": l.Stacks[a.Stack], "assetCount": n}
	}
	return M{
		"id": a.ID, "ownerId": a.Owner, "owner": userDto(l.userByID[a.Owner]), "libraryId": null(a.Library), "type": a.Type,
		"originalPath": a.Path, "originalFileName": a.Name, "originalMimeType": mimeOf(a.Name), "thumbhash": null(a.Thumbhash),
		"createdAt": iso(a.Created), "fileCreatedAt": iso(a.FileCreated), "fileModifiedAt": iso(a.FileModified),
		"localDateTime": iso(a.Local), "updatedAt": iso(a.Updated), "isFavorite": a.Favorite && s.mine(a), "isArchived": a.Visibility == "archive",
		"isTrashed": a.Deleted, "visibility": a.Visibility, "duration": dur(a.Duration), "livePhotoVideoId": null(a.LiveVideo),
		"checksum": a.Checksum, "isOffline": false, "hasMetadata": true, "duplicateId": null(a.Duplicate), "isEdited": a.Edited,
		"width": num(a.W), "height": num(a.H), "tags": tags, "people": people, "stack": stack,
		"exifInfo": M{
			"make": null(e.Make), "model": null(e.Model), "lensModel": null(e.Lens), "orientation": null(e.Orientation),
			"city": null(e.City), "state": null(e.State), "country": null(e.Country), "description": e.Description,
			"exposureTime": null(e.Exposure), "timeZone": null(e.TimeZone), "projectionType": null(e.Projection),
			"exifImageWidth": num(e.W), "exifImageHeight": num(e.H), "fileSizeInByte": num(e.Size), "iso": num(e.ISO),
			"dateTimeOriginal": isoNull(e.Taken), "modifyDate": isoNull(e.Modified), "rating": ptr(e.Rating),
			"fNumber": ptr(e.FNumber), "focalLength": ptr(e.Focal), "latitude": ptr(e.Lat), "longitude": ptr(e.Lon),
		},
	}
}

func (s *View) assetDtos(as []*Asset) []M {
	out := make([]M, 0, len(as))
	for _, a := range as {
		out = append(out, s.assetDto(a))
	}
	return out
}

func (s *View) personOf(f *Face) *Person {
	if f.Person == "" {
		return nil
	}
	l := s.lib()
	if p := l.person[s.user().ID+"/"+f.Person]; p != nil {
		return p
	}
	if a := l.byID[f.Asset]; a != nil {
		return l.person[a.Owner+"/"+f.Person]
	}
	return nil
}

func (s *View) hasPerson(a *Asset, id string) bool {
	l := s.lib()
	for _, f := range a.Faces {
		if l.Faces[f].Person == id {
			return true
		}
	}
	return false
}

// asset applies the one access rule that matters in a single-user viewer: the locked folder needs its PIN.
func (s *View) asset(_ *http.Request, id string) *Asset {
	a := s.lib().byID[id]
	if a == nil || a.Visibility == "locked" && !(a.Owner == s.user().ID && s.useLocked()) {
		return nil
	}
	return a
}

func (s *View) mine(a *Asset) bool { return a.Owner == s.user().ID }

func (s *View) partners(timelineOnly bool) map[string]bool {
	out := map[string]bool{}
	for _, p := range s.lib().Partners {
		if p.With == s.user().ID && (p.InTimeline || !timelineOnly) {
			out[p.By] = true
		}
	}
	return out
}

func (s *View) albumDto(a *Album) M {
	l := s.lib()
	var count int
	var first, last int64
	thumb, newest := "", (*Asset)(nil)
	for _, id := range a.Assets {
		x := l.byID[id]
		if x == nil || x.Deleted || x.Visibility == "locked" || x.Visibility == "hidden" {
			continue
		}
		count++
		if id == a.Thumb {
			thumb = id
		}
		if newest == nil || x.FileCreated > newest.FileCreated {
			newest = x
		}
		if first == 0 || x.Local < first {
			first = x.Local
		}
		if x.Local > last {
			last = x.Local
		}
	}
	users := []M{}
	for _, u := range a.Users {
		users = append(users, M{"user": userDto(l.userByID[u.User]), "role": u.Role})
	}
	if thumb == "" && newest != nil { // the chosen cover is gone, so take the newest photo like Immich does
		thumb = newest.ID
	}
	m := M{"id": a.ID, "albumName": a.Name, "description": a.Description, "albumThumbnailAssetId": null(thumb), "createdAt": iso(a.Created),
		"updatedAt": iso(a.Updated), "albumUsers": users, "shared": len(users) > 1, "hasSharedLink": false, "assetCount": count,
		"isActivityEnabled": false, "isPinned": a.Pinned, "order": a.Order}
	if count > 0 {
		m["startDate"], m["endDate"], m["lastModifiedAssetTimestamp"] = iso(first), iso(last), iso(a.Updated)
	}
	return m
}

func (s *View) canSee(a *Album) bool {
	for _, u := range a.Users {
		if u.User == s.user().ID {
			return true
		}
	}
	return false
}

// inMyAlbums returns the photos in all albums that the user can see.
func (s *View) inMyAlbums() map[string]bool {
	out := map[string]bool{}
	for _, a := range s.lib().Albums {
		if s.canSee(a) {
			for _, id := range a.Assets {
				out[id] = true
			}
		}
	}
	return out
}

type query struct{ v map[string][]string }

func (q query) str(k string) string {
	if v := q.v[k]; len(v) > 0 {
		return v[0]
	}
	return ""
}
func (q query) has(k string) bool { return len(q.v[k]) > 0 }
func (q query) is(k string) bool  { return q.str(k) == "true" }
func (q query) num(k string, def int) int {
	if n, err := strconv.Atoi(q.str(k)); err == nil {
		return n
	}
	return def
}

// timeline returns the assets behind a timeline request, newest first.
func (s *View) timeline(q query) []*Asset {
	l := s.lib()
	var inAlbum map[string]bool
	if id := q.str("albumId"); id != "" {
		inAlbum = map[string]bool{}
		if a := l.albumByID[id]; a != nil {
			for _, x := range a.Assets {
				inAlbum[x] = true
			}
		}
	}
	var tags map[string]bool
	if id := q.str("tagId"); id != "" {
		tags = map[string]bool{id: true}
		for changed := true; changed; {
			changed = false
			for _, t := range l.Tags {
				if tags[t.Parent] && !tags[t.ID] {
					tags[t.ID], changed = true, true
				}
			}
		}
	}
	owners, person := map[string]bool{s.user().ID: true}, q.str("personId")
	box := strings.Split(q.str("bbox"), ",")
	// the list beside the map adds a fifth part when the map shows shared albums (see web/patch.mjs)
	mapShared := len(box) == 5 && box[4] == "shared"
	var shared map[string]bool
	if person != "" || mapShared { // a person can also be in photos of all partners and in shared albums
		shared = s.inMyAlbums()
	}
	if u := q.str("userId"); u != "" {
		owners = map[string]bool{u: true}
	} else if q.is("withPartners") {
		for p := range s.partners(person == "") {
			owners[p] = true
		}
	}
	var bb [4]float64
	hasBox := len(box) == 4 || mapShared
	if hasBox {
		for i := range bb {
			bb[i], _ = strconv.ParseFloat(box[i], 64)
		}
	}
	vis, trashed, fav := q.str("visibility"), q.is("isTrashed"), q.is("isFavorite")
	unlocked := vis == "locked" && s.useLocked()
	var out []*Asset
	for _, a := range l.Assets {
		if a.Deleted != trashed || a.Visibility == "locked" && (vis != "locked" || !unlocked || !s.mine(a)) {
			continue
		}
		if vis != "" && a.Visibility != vis || vis == "" && a.Visibility != "timeline" && a.Visibility != "archive" {
			continue
		}
		if inAlbum != nil {
			if !inAlbum[a.ID] {
				continue
			}
		} else if !owners[a.Owner] && !shared[a.ID] || !s.mine(a) && (a.Visibility != "timeline" || a.Deleted) {
			continue
		}
		if q.has("isFavorite") && (a.Favorite && s.mine(a)) != fav || person != "" && !s.hasPerson(a, person) {
			continue
		}
		if t := q.str("assetType"); t != "" && a.Type != t {
			continue
		}
		if tags != nil {
			ok := false
			for _, t := range a.Tags {
				ok = ok || tags[t]
			}
			if !ok {
				continue
			}
		}
		if q.is("withStacked") && a.Stack != "" && l.Stacks[a.Stack] != a.ID && l.byID[l.Stacks[a.Stack]] != nil {
			continue
		}
		gps := a.Exif.Lat.OK && a.Exif.Lon.OK
		if q.has("hasCoordinates") && gps != q.is("hasCoordinates") {
			continue
		}
		if hasBox { // west,south,east,north; west > east crosses the date line
			if !gps || a.Exif.Lat.V < bb[1] || a.Exif.Lat.V > bb[3] {
				continue
			}
			lon := a.Exif.Lon.V
			if bb[0] <= bb[2] && (lon < bb[0] || lon > bb[2]) || bb[0] > bb[2] && lon < bb[0] && lon > bb[2] {
				continue
			}
		}
		out = append(out, a)
	}
	return out
}

func bucketTime(a *Asset, q query) int64 {
	if q.str("orderBy") == "createdAt" {
		return a.Created
	}
	return a.Local
}

// mod is the remainder that is never negative.
func mod(n, m int64) int64 { return (n%m + m) % m }

func month(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01") + "-01" }

func (s *View) buckets(w http.ResponseWriter, q query) {
	counts := map[string]int{}
	for _, a := range s.timeline(q) {
		counts[month(bucketTime(a, q))]++
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]M, len(keys))
	for i, k := range keys {
		j := i
		if q.str("order") != "asc" {
			j = len(keys) - 1 - i
		}
		out[j] = M{"timeBucket": k, "count": counts[k]}
	}
	send(w, out)
}

func (s *View) bucket(w http.ResponseWriter, q query) {
	l := s.lib()
	want := strings.TrimLeft(q.str("timeBucket"), "+-")
	want = want[:min(10, len(want))]
	var as []*Asset
	for _, a := range s.timeline(q) {
		if month(bucketTime(a, q)) == want {
			as = append(as, a)
		}
	}
	const day = 86400000
	byCreated := q.str("orderBy") == "createdAt"
	sort.SliceStable(as, func(i, j int) bool {
		a, b := as[i], as[j]
		if q.str("order") == "asc" {
			a, b = b, a
		}
		x, y := (a.Local-mod(a.Local, day))/day, (b.Local-mod(b.Local, day))/day // whole days, also before 1970
		if byCreated {
			x, y = a.Created, b.Created
		}
		if x != y {
			return x > y
		}
		if a.FileCreated != b.FileCreated {
			return a.FileCreated > b.FileCreated
		}
		return a.Name > b.Name
	})
	c := map[string][]any{}
	add := func(k string, v any) { c[k] = append(c[k], v) }
	names := []string{"id", "ownerId", "createdAt", "fileCreatedAt", "localOffsetHours", "isFavorite", "isImage", "isTrashed", "visibility",
		"duration", "livePhotoVideoId", "projectionType", "ratio", "thumbhash", "city", "country"}
	for _, a := range as {
		ratio := 1.0
		if a.W > 0 && a.H > 0 {
			ratio = math.Round(float64(a.W)/float64(a.H)*1000) / 1000
		}
		add("id", a.ID)
		add("ownerId", a.Owner)
		add("createdAt", iso(a.Created))
		add("fileCreatedAt", iso(a.FileCreated))
		add("localOffsetHours", float64(a.Local-a.FileCreated)/3600000)
		add("isFavorite", a.Favorite && s.mine(a))
		add("isImage", a.Type == "IMAGE")
		add("isTrashed", a.Deleted)
		add("visibility", a.Visibility)
		add("duration", dur(a.Duration))
		add("livePhotoVideoId", null(a.LiveVideo))
		add("projectionType", null(a.Exif.Projection))
		add("ratio", ratio)
		add("thumbhash", null(a.Thumbhash))
		add("city", null(a.Exif.City))
		add("country", null(a.Exif.Country))
		if q.is("withCoordinates") {
			add("latitude", ptr(a.Exif.Lat))
			add("longitude", ptr(a.Exif.Lon))
		}
		if q.is("withStacked") {
			if n := l.stackSize(a); n > 0 {
				add("stack", []string{a.Stack, strconv.Itoa(n)})
			} else {
				add("stack", nil)
			}
		}
	}
	for _, n := range names {
		if c[n] == nil {
			c[n] = []any{}
		}
	}
	send(w, c)
}

func (s *View) people(w http.ResponseWriter, q query) {
	l, me := s.lib(), s.user()
	// the same photos as on the page of the person, so that nobody there turns out to be empty
	count, partners, shared := map[string]int{}, s.partners(false), s.inMyAlbums()
	for i := range l.Faces {
		f := &l.Faces[i]
		if a := l.byID[f.Asset]; a != nil && f.Person != "" && !a.Deleted && a.Visibility == "timeline" && (s.mine(a) || partners[a.Owner] || shared[a.ID]) {
			count[f.Person]++
		}
	}
	name := fold(q.str("name"))
	var ps []*Person
	hidden := 0
	for _, p := range l.People {
		if p.Owner != me.ID || count[p.ID] == 0 || p.Name == "" && count[p.ID] < me.MinFaces {
			continue
		}
		if name != "" && !strings.Contains(fold(p.Name), name) || q.has("isFavorite") && p.Favorite != q.is("isFavorite") || q.has("isHidden") && p.Hidden != q.is("isHidden") ||
			q.has("sharedById") || q.has("sharedWithId") {
			continue
		}
		if p.Hidden {
			hidden++
		}
		ps = append(ps, p)
	}
	total := len(ps)
	if !q.is("withHidden") && !q.has("isHidden") {
		kept := ps[:0]
		for _, p := range ps {
			if !p.Hidden {
				kept = append(kept, p)
			}
		}
		ps = kept
	}
	sort.SliceStable(ps, func(i, j int) bool {
		a, b := ps[i], ps[j]
		if a.Hidden != b.Hidden {
			return b.Hidden
		}
		if a.Favorite != b.Favorite {
			return a.Favorite
		}
		if (a.Name != "") != (b.Name != "") {
			return a.Name != ""
		}
		if count[a.ID] != count[b.ID] {
			return count[a.ID] > count[b.ID]
		}
		return a.Name < b.Name
	})
	page, size := max(1, q.num("page", 1)), max(1, q.num("size", 500))
	from := min(len(ps), (page-1)*size)
	to := min(len(ps), from+size)
	out := []M{}
	for _, p := range ps[from:to] {
		out = append(out, personDto(p))
	}
	send(w, M{"people": out, "total": total, "hidden": hidden, "hasNextPage": to < len(ps)})
}

func parseTime(v any) (int64, bool) {
	str, _ := v.(string)
	for _, f := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(f, str); err == nil {
			return t.UnixMilli(), true
		}
	}
	return 0, false
}

func (s *View) search(d M) []*Asset {
	l := s.lib()
	// better nothing than everything for a filter that the viewer does not know
	for _, k := range []string{"ocr", "queryAssetId", "filter", "encodedVideoPath", "previewPath", "thumbnailPath"} {
		if v := d[k]; v != nil && v != "" {
			return nil
		}
	}
	text := func(k string) string { v, _ := d[k].(string); return fold(strings.TrimSpace(v)) }
	set := func(k string) []string {
		var out []string
		vs, _ := d[k].([]any)
		for _, v := range vs {
			if x, ok := v.(string); ok {
				out = append(out, x)
			}
		}
		return out
	}
	albums := map[string]map[string]bool{}
	inAny := map[string]bool{}
	for _, a := range l.Albums {
		m := map[string]bool{}
		for _, id := range a.Assets {
			m[id], inAny[id] = true, true
		}
		albums[a.ID] = m
	}
	type exact struct {
		key string
		get func(*Asset) string
	}
	exacts := []exact{
		{"city", func(a *Asset) string { return a.Exif.City }}, {"state", func(a *Asset) string { return a.Exif.State }},
		{"country", func(a *Asset) string { return a.Exif.Country }}, {"make", func(a *Asset) string { return a.Exif.Make }},
		{"model", func(a *Asset) string { return a.Exif.Model }}, {"lensModel", func(a *Asset) string { return a.Exif.Lens }},
		{"type", func(a *Asset) string { return a.Type }}, {"id", func(a *Asset) string { return a.ID }}, {"checksum", func(a *Asset) string { return a.Checksum }},
	}
	flags := []struct {
		key string
		get func(*Asset) bool
	}{
		{"isFavorite", func(a *Asset) bool { return a.Favorite && s.mine(a) }}, {"isMotion", func(a *Asset) bool { return a.LiveVideo != "" }},
	}
	times := []struct {
		key string
		get func(*Asset) int64
		up  bool
	}{
		{"takenAfter", func(a *Asset) int64 { return a.FileCreated }, true}, {"takenBefore", func(a *Asset) int64 { return a.FileCreated }, false},
		{"createdAfter", func(a *Asset) int64 { return a.Created }, true}, {"createdBefore", func(a *Asset) int64 { return a.Created }, false},
	}
	// "query" arrives only from a saved smart-search link; treat it as a plain text search
	any1 := text("query")
	fname, fpath, desc := text("originalFileName"), text("originalPath"), text("description")
	vis, _ := d["visibility"].(string)
	partners := s.partners(true)
	albumIDs, tagIDs, personIDs := set("albumIds"), set("tagIds"), set("personIds")
	tagNull := false
	if v, ok := d["tagIds"]; ok && v == nil {
		tagNull = true
	}
	var out []*Asset
next:
	for _, a := range l.Assets {
		if a.Deleted && d["withDeleted"] != true || a.Visibility == "locked" || a.Visibility == "hidden" || vis != "" && a.Visibility != vis {
			continue
		}
		if len(albumIDs) == 0 && !s.mine(a) && !partners[a.Owner] {
			continue
		}
		for _, id := range albumIDs {
			if !albums[id][a.ID] {
				continue next
			}
		}
		for _, id := range personIDs {
			if !s.hasPerson(a, id) {
				continue next
			}
		}
		for _, id := range tagIDs {
			ok := false
			for _, t := range a.Tags {
				for x := l.tagByID[t]; x != nil && !ok; x = l.tagByID[x.Parent] {
					ok = x.ID == id
				}
			}
			if !ok {
				continue next
			}
		}
		if tagNull && len(a.Tags) > 0 || d["isNotInAlbum"] == true && len(albumIDs) == 0 && inAny[a.ID] {
			continue
		}
		for _, e := range exacts {
			if v, ok := d[e.key]; ok {
				if str, _ := v.(string); e.get(a) != str {
					continue next
				}
			}
		}
		for _, f := range flags {
			if v, ok := d[f.key].(bool); ok && f.get(a) != v {
				continue next
			}
		}
		for _, t := range times {
			if v, ok := parseTime(d[t.key]); ok && (t.up && t.get(a) < v || !t.up && t.get(a) > v) {
				continue next
			}
		}
		if v, ok := d["rating"]; ok {
			r, isNum := v.(float64)
			if isNum != a.Exif.Rating.OK || isNum && a.Exif.Rating.V != r {
				continue
			}
		}
		if fname != "" && !strings.Contains(fold(a.Name), fname) || fpath != "" && !strings.Contains(fold(a.Path), fpath) ||
			desc != "" && !strings.Contains(fold(a.Exif.Description), desc) {
			continue
		}
		if any1 != "" && !strings.Contains(fold(strings.Join([]string{a.Name, a.Exif.Description, a.Exif.City, a.Exif.State, a.Exif.Country}, "\n")), any1) {
			continue
		}
		out = append(out, a)
	}
	if d["order"] == "asc" {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out
}

func (s *View) searchPage(w http.ResponseWriter, d M) {
	as := s.search(d)
	page, size := 1, 250
	if v, ok := d["page"].(float64); ok && v >= 1 {
		page = int(v)
	}
	if v, ok := d["size"].(float64); ok && v >= 1 {
		size = min(1000, int(v))
	}
	from := min(len(as), (page-1)*size)
	to := min(len(as), from+size)
	var next any
	if to < len(as) {
		next = strconv.Itoa(page + 1)
	}
	send(w, M{"assets": M{"count": to - from, "items": s.assetDtos(as[from:to]), "nextPage": next, "nextCursor": nil}})
}

func (s *View) visible() []*Asset {
	return s.timeline(query{map[string][]string{"visibility": {"timeline"}}})
}

// memorable leaves out photos of people that the user has hidden. Immich never shows those in memories.
func (s *View) memorable(as []*Asset) []*Asset {
	l := s.lib()
	var out []*Asset
next:
	for _, a := range as {
		for _, f := range a.Faces {
			if p := l.person[a.Owner+"/"+l.Faces[f].Person]; p != nil && p.Hidden {
				continue next
			}
		}
		out = append(out, a)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].FileCreated < out[j].FileCreated })
	return out
}

// onThisDay builds the memory of one day in one past year.
func (s *View) onThisDay(id string, day time.Time, as []*Asset) M {
	at := iso(day.UnixMilli())
	return M{"id": id, "ownerId": s.user().ID, "type": "on_this_day", "data": M{"year": day.Year()}, "isSaved": false,
		"createdAt": at, "updatedAt": at, "memoryAt": at, "assets": s.assetDtos(as[:min(len(as), 100)])}
}

func (s *View) onThisDayID(day time.Time) string {
	h := fnv.New64a()
	fmt.Fprint(h, s.user().ID, day.Format("0102"), day.Year())
	return fmt.Sprintf("00000000-0000-4000-8000-%012x", h.Sum64()&0xffffffffffff)
}

func dayOf(a *Asset) time.Time { return time.UnixMilli(a.Local).UTC().Truncate(24 * time.Hour) }

func (s *View) memories(q query) []M {
	l, me := s.lib(), s.user()
	out := []M{}
	id := q.str("id")
	if strings.HasPrefix(id, "00000000-0000-4000-8000-") {
		// one that was worked out below, asked for again after the page was reloaded
		var day time.Time
		var as []*Asset
		checked := map[time.Time]bool{}
		for _, a := range s.memorable(s.visible()) {
			d := dayOf(a)
			if !checked[d] {
				if checked[d] = true; s.onThisDayID(d) == id {
					day = d
				}
			}
			if !day.IsZero() && d.Equal(day) {
				as = append(as, a)
			}
		}
		if len(as) > 0 {
			out = append(out, s.onThisDay(id, day, as))
		}
		return out
	}
	if day := q.str("for"); day != "" {
		// "On this day" is worked out from the photos, so it also works long after the backup was made.
		t, err := time.Parse("2006-01-02", day[:min(10, len(day))])
		if err != nil || q.is("isSaved") {
			return out
		}
		years := map[int][]*Asset{}
		for _, a := range s.memorable(s.visible()) {
			if d := time.UnixMilli(a.Local).UTC(); d.Month() == t.Month() && d.Day() == t.Day() && d.Year() < t.Year() {
				years[d.Year()] = append(years[d.Year()], a)
			}
		}
		keys := []int{}
		for y := range years {
			keys = append(keys, y)
		}
		sort.Sort(sort.Reverse(sort.IntSlice(keys)))
		for _, y := range keys {
			as := years[y]
			out = append(out, s.onThisDay(s.onThisDayID(dayOf(as[0])), dayOf(as[0]), as))
		}
		return out
	}
	stored, now := append([]*Memory(nil), l.Memories...), time.Now()
	_, zone := now.Zone()
	today := now.UnixMilli() + int64(zone)*1000 // Immich stores the time on the clock as if it were UTC
	sort.SliceStable(stored, func(i, j int) bool {
		a, b := stored[i], stored[j]
		if a.Show != b.Show {
			return a.Show > b.Show
		}
		return a.At > b.At
	})
	for _, m := range stored {
		if m.Owner != me.ID || id != "" && m.ID != id || q.has("isSaved") && m.Saved != q.is("isSaved") || q.str("type") != "" && m.Type != q.str("type") ||
			q.has("isUpcoming") && (m.Show > today) != q.is("isUpcoming") {
			continue
		}
		var as []*Asset
		for _, id := range m.Assets {
			if a := l.byID[id]; a != nil && !a.Deleted && a.Visibility == "timeline" {
				as = append(as, a)
			}
		}
		if as = s.memorable(as); len(as) == 0 {
			continue
		}
		d := M{"id": m.ID, "ownerId": m.Owner, "type": m.Type, "data": json.RawMessage(m.Data), "isSaved": m.Saved, "createdAt": iso(m.Created),
			"updatedAt": iso(m.Updated), "memoryAt": iso(m.At), "assets": s.assetDtos(as)}
		if m.Show != 0 {
			d["showAt"] = iso(m.Show)
		}
		if m.Hide != 0 {
			d["hideAt"] = iso(m.Hide)
		}
		out = append(out, d)
	}
	page, size := max(1, q.num("page", 1)), q.num("size", len(out))
	from := min(len(out), (page-1)*size)
	return out[from:min(len(out), from+size)]
}

func folderOf(p string) string { return p[:max(0, strings.LastIndex(p, "/"))] }

func (s *View) api(w http.ResponseWriter, r *http.Request) {
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api"), "/")
	seg := strings.Split(path, "/")
	q := query{r.URL.Query()}
	l, me := s.lib(), s.user()

	if r.Method == http.MethodPost {
		s.apiPost(w, r, path)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if path == "users/me/onboarding" || path == "users/me/preferences" {
			send(w, s.preferences())
			return
		}
		readOnly(w)
		return
	}

	switch path {
	case "server/config":
		send(w, M{"externalDomain": "", "isInitialized": true, "isOnboarded": true, "loginPageMessage": "", "maintenanceMode": false,
			"mapDarkStyleUrl": mapDark, "mapLightStyleUrl": mapLight, "minFaces": me.MinFaces, "oauthButtonText": "", "publicUsers": true,
			"trashDays": 30, "userDeleteDelay": 7})
	case "server/features":
		send(w, M{"configFile": true, "duplicateDetection": false, "email": false, "facialRecognition": true, "importFaces": false, "map": true, "oauth": false,
			"oauthAutoLaunch": false, "ocr": false, "passwordLogin": true, "realtimeTranscoding": false, "reverseGeocoding": false, "search": true,
			"sidecar": false, "smartSearch": false, "trash": true})
	case "public/config":
		send(w, M{"ffmpeg": M{"realtime": M{"enabled": false}}, "map": M{"enabled": true, "darkStyle": mapDark, "lightStyle": mapLight},
			"oauth": M{"autoLaunch": false, "buttonText": "", "enabled": false}, "passkey": M{"enabled": false}, "passwordLogin": M{"enabled": true},
			"server": M{"loginPageMessage": ""}})
	case "config":
		send(w, M{"ffmpeg": M{"realtime": M{"enabled": false, "resolutions": []int{}, "videoCodecs": []string{}}},
			"image": M{"fullsize": M{"enabled": true}, "preview": M{"size": 1440}, "thumbnail": M{"size": 250}},
			"machineLearning": M{"enabled": true, "clip": M{"enabled": false}, "duplicateDetection": M{"enabled": false},
				"facialRecognition": M{"enabled": true, "minFaces": me.MinFaces}, "ocr": M{"enabled": false}},
			"map":           M{"enabled": true, "darkStyle": mapDark, "lightStyle": mapLight},
			"notifications": M{"apprise": M{"enabled": false}, "smtp": M{"enabled": false}},
			"oauth":         M{"autoLaunch": false, "buttonText": "", "enabled": false}, "passkey": M{"enabled": false}, "passwordLogin": M{"enabled": true},
			"reverseGeocoding": M{"enabled": false}, "server": M{"externalDomain": "", "loginPageMessage": "", "publicUsers": true},
			"trash": M{"days": 30, "enabled": true}, "user": M{"deleteDelay": 7}})
	case "server/version":
		send(w, M{"major": 4, "minor": 0, "patch": 1, "prerelease": nil, "featureLevel": 0})
	case "server/about":
		send(w, M{"version": "v4.0.1", "versionUrl": "https://github.com/immich-app/immich/releases/tag/v4.0.1", "licensed": false})
	case "server/media-types":
		send(w, M{"image": []string{}, "video": []string{}, "sidecar": []string{}})
	case "server/ping":
		send(w, M{"res": "pong"})
	case "users/me":
		send(w, M{"id": me.ID, "email": me.Email, "name": me.Name, "avatarColor": me.Avatar, "profileImagePath": me.ProfileImage,
			"profileChangedAt": iso(me.ProfileChanged), "createdAt": iso(me.Created), "updatedAt": iso(me.Updated), "deletedAt": nil, "isAdmin": false,
			"license": nil, "oauthId": "", "quotaSizeInBytes": nil, "quotaUsageInBytes": 0, "shouldChangePassword": false, "status": "active",
			"storageLabel": null(me.StorageLabel), "clusterGroupId": me.ID})
	case "users/me/preferences":
		send(w, s.preferences())
	case "users/me/onboarding":
		send(w, M{"isOnboarded": true})
	case "users/me/calendar-heatmap":
		send(w, M{"from": iso(0), "to": iso(time.Now().UnixMilli()), "series": []any{}, "totalCount": 0})
	case "users":
		out := []M{}
		for _, u := range l.Users {
			out = append(out, userDto(u))
		}
		send(w, out)
	case "auth/status":
		send(w, M{"isElevated": s.isUnlocked(), "password": true, "pinCode": me.PinCode != ""})
	case "partners":
		out := []M{}
		for _, p := range l.Partners {
			if other := l.userByID[p.By]; q.str("direction") == "shared-with" && p.With == me.ID && other != nil {
				d := userDto(other)
				d["inTimeline"] = p.InTimeline
				out = append(out, d)
			}
		}
		send(w, out)
	case "timeline/buckets":
		s.buckets(w, q)
	case "timeline/bucket":
		s.bucket(w, q)
	case "assets/statistics":
		var img, vid int
		for _, a := range s.timeline(q) {
			if a.Type == "VIDEO" {
				vid++
			} else {
				img++
			}
		}
		send(w, M{"images": img, "videos": vid, "total": img + vid})
	case "albums":
		out := []M{}
		for _, a := range l.Albums {
			if id := q.str("assetId"); id != "" {
				ok := false
				for _, x := range a.Assets {
					ok = ok || x == id
				}
				if !ok {
					continue
				}
			}
			owned := len(a.Users) > 0 && a.Users[0].User == me.ID
			if s.canSee(a) && (!q.has("isOwned") || owned == q.is("isOwned")) && (!q.has("isShared") || (len(a.Users) > 1) == q.is("isShared")) {
				out = append(out, s.albumDto(a))
			}
		}
		sort.SliceStable(out, func(i, j int) bool { return out[i]["createdAt"].(string) > out[j]["createdAt"].(string) })
		send(w, out)
	case "albums/statistics":
		var own, shared, private int
		for _, a := range l.Albums {
			if len(a.Users) > 0 && a.Users[0].User == me.ID {
				own++
				if len(a.Users) == 1 {
					private++
				}
			}
			if s.canSee(a) && len(a.Users) > 1 {
				shared++
			}
		}
		send(w, M{"owned": own, "shared": shared, "notShared": private})
	case "people":
		s.people(w, q)
	case "search/person":
		name, out := fold(q.str("name")), []M{}
		for _, p := range l.People {
			if p.Owner == me.ID && p.Name != "" && strings.Contains(fold(p.Name), name) && (!p.Hidden || q.is("withHidden")) {
				out = append(out, personDto(p))
			}
		}
		send(w, out)
	case "search/explore":
		seen, cities, recent := map[string]bool{}, []M{}, []M{}
		counts := map[string]int{}
		as := s.visible()
		for _, a := range as {
			counts[a.Exif.City]++
		}
		for _, a := range as {
			if c := a.Exif.City; c != "" && !seen[c] && a.Type == "IMAGE" && counts[c] >= 5 && len(cities) < 12 {
				seen[c] = true
				cities = append(cities, M{"value": c, "data": s.assetDto(a)})
			}
		}
		byAdded := append([]*Asset(nil), as...)
		sort.SliceStable(byAdded, func(i, j int) bool { return byAdded[i].Created > byAdded[j].Created })
		for _, a := range byAdded[:min(12, len(byAdded))] {
			recent = append(recent, M{"value": iso(a.Created), "data": s.assetDto(a)})
		}
		send(w, []M{{"fieldName": "exifInfo.city", "items": cities}, {"fieldName": "createdAt", "items": recent}})
	case "search/cities":
		seen, out := map[string]bool{}, []*Asset{}
		for _, a := range s.visible() {
			if c := a.Exif.City; c != "" && !seen[c] {
				seen[c] = true
				out = append(out, a)
			}
		}
		sort.SliceStable(out, func(i, j int) bool { return out[i].Exif.City < out[j].Exif.City })
		send(w, s.assetDtos(out))
	case "search/suggestions":
		get := map[string]func(*Asset) string{
			"country": func(a *Asset) string { return a.Exif.Country }, "state": func(a *Asset) string { return a.Exif.State },
			"city": func(a *Asset) string { return a.Exif.City }, "camera-make": func(a *Asset) string { return a.Exif.Make },
			"camera-model": func(a *Asset) string { return a.Exif.Model }, "camera-lens-model": func(a *Asset) string { return a.Exif.Lens },
		}[q.str("type")]
		out := []any{}
		if get != nil {
			vals, d := map[string]bool{}, M{}
			for _, k := range []string{"country", "state", "make", "model", "lensModel"} {
				if q.has(k) {
					d[k] = q.str(k)
				}
			}
			for _, a := range s.search(d) {
				vals[get(a)] = true
			}
			delete(vals, "")
			keys := []string{}
			for v := range vals {
				keys = append(keys, v)
			}
			sort.Strings(keys)
			for _, v := range keys {
				out = append(out, v)
			}
		}
		if q.is("includeNull") {
			out = append(out, nil)
		}
		send(w, out)
	case "map/markers":
		vis := map[string]bool{"timeline": true, "archive": q.is("isArchived")}
		partners := map[string]bool{}
		if q.is("withPartners") {
			partners = s.partners(false)
		}
		var shared map[string]bool
		if q.is("withSharedAlbums") {
			shared = s.inMyAlbums()
		}
		after, okA := parseTime(q.str("fileCreatedAfter"))
		before, okB := parseTime(q.str("fileCreatedBefore"))
		out := []M{}
		for _, a := range l.Assets {
			if a.Deleted || !vis[a.Visibility] || !a.Exif.Lat.OK || !a.Exif.Lon.OK || !s.mine(a) && (!partners[a.Owner] && !shared[a.ID] || a.Visibility != "timeline") || q.is("isFavorite") && !(a.Favorite && s.mine(a)) ||
				okA && a.FileCreated < after || okB && a.FileCreated > before {
				continue
			}
			out = append(out, marker(a))
		}
		send(w, out)
	case "map/reverse-geocode":
		send(w, []any{})
	case "faces":
		out := []M{}
		if a := s.asset(r, q.str("id")); a != nil {
			for _, i := range a.Faces {
				f := &l.Faces[i]
				d := M{"id": f.ID, "imageWidth": f.W, "imageHeight": f.H, "boundingBoxX1": f.X1, "boundingBoxY1": f.Y1, "boundingBoxX2": f.X2,
					"boundingBoxY2": f.Y2, "sourceType": f.Source, "person": nil}
				if p := s.personOf(f); p != nil {
					d["person"] = personDto(p)
				}
				out = append(out, d)
			}
		}
		send(w, out)
	case "tags":
		out := []M{}
		for _, t := range l.Tags {
			if t.User == me.ID {
				out = append(out, tagDto(t))
			}
		}
		send(w, out)
	case "memories":
		send(w, s.memories(q))
	case "memories/statistics":
		delete(q.v, "size")
		delete(q.v, "page")
		send(w, M{"total": len(s.memories(q))})
	case "view/folder/unique-paths":
		set := map[string]bool{}
		for _, a := range s.visible() {
			set[folderOf(a.Path)] = true
		}
		out := []string{}
		for p := range set {
			out = append(out, p)
		}
		sort.Strings(out)
		send(w, out)
	case "view/folder":
		dir := strings.Trim(q.str("path"), "/")
		var out []*Asset
		for _, a := range s.visible() {
			if strings.Trim(folderOf(a.Path), "/") == dir {
				out = append(out, a)
			}
		}
		sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
		send(w, s.assetDtos(out))
	case "activities/statistics":
		send(w, M{"comments": 0, "likes": 0})
	case "server/version-history", "activities", "notifications", "shared-links", "stacks", "search/places", "sessions", "api-keys", "people/users",
		"plugins", "workflows", "duplicates":
		send(w, []any{})
	default:
		s.apiItem(w, r, seg, q)
	}
}

func marker(a *Asset) M {
	return M{"id": a.ID, "lat": a.Exif.Lat.V, "lon": a.Exif.Lon.V, "city": null(a.Exif.City), "state": null(a.Exif.State), "country": null(a.Exif.Country)}
}

// apiItem handles /collection/:id and /collection/:id/detail
func (s *View) apiItem(w http.ResponseWriter, r *http.Request, seg []string, q query) {
	l, me := s.lib(), s.user()
	if len(seg) < 2 {
		fail(w, 404, "Ta funkcja nie jest dostępna w podglądzie backupu")
		return
	}
	id, rest := seg[1], strings.Join(seg[2:], "/")
	switch seg[0] {
	case "assets":
		a := s.asset(r, id)
		if a == nil {
			break
		}
		switch rest {
		case "":
			send(w, s.assetDto(a))
			return
		case "thumbnail":
			s.thumbnail(w, r, a)
			return
		case "original":
			if p, name := s.original(a, q.is("edited")); p != "" {
				sendFile(w, r, p, name, mimeOf(name))
			} else {
				fail(w, 404, "Nie ma tego pliku w backupie: "+a.Name)
			}
			return
		case "video/playback":
			s.playback(w, r, a)
			return
		case "ocr", "metadata":
			send(w, []any{})
			return
		case "edits":
			send(w, M{"assetId": a.ID, "edits": []any{}})
			return
		}
	case "albums":
		a := l.albumByID[id]
		if a == nil || !s.canSee(a) {
			break
		}
		switch rest {
		case "":
			send(w, s.albumDto(a))
			return
		case "contributions":
			send(w, []any{})
			return
		case "map-markers":
			out := []M{}
			for _, x := range a.Assets {
				if y := l.byID[x]; y != nil && !y.Deleted && y.Visibility != "locked" && y.Exif.Lat.OK && y.Exif.Lon.OK {
					out = append(out, marker(y))
				}
			}
			send(w, out)
			return
		}
	case "people":
		p := l.person[me.ID+"/"+id]
		if p == nil {
			for _, x := range l.People {
				if x.ID == id {
					p = x
				}
			}
		}
		if p == nil {
			break
		}
		switch rest {
		case "":
			send(w, personDto(p))
			return
		case "statistics":
			send(w, M{"assets": len(s.timeline(query{map[string][]string{"personId": {id}, "visibility": {"timeline"}, "withPartners": {"true"}}}))})
			return
		case "thumbnail":
			s.personThumb(w, r, p)
			return
		}
	case "tags":
		if t := l.tagByID[id]; t != nil && rest == "" {
			send(w, tagDto(t))
			return
		}
	case "stacks":
		if m := l.stacked[id]; len(m) > 0 && rest == "" {
			// the main photo goes first
			as := []*Asset{}
			for _, a := range m {
				if a = s.asset(r, a.ID); a == nil {
					continue
				}
				if a.ID == l.Stacks[id] {
					as = append([]*Asset{a}, as...)
				} else {
					as = append(as, a)
				}
			}
			if len(as) == 0 {
				break
			}
			send(w, M{"id": id, "primaryAssetId": as[0].ID, "assets": s.assetDtos(as)})
			return
		}
	case "users":
		u := l.userByID[id]
		if u != nil && rest == "" {
			send(w, userDto(u))
			return
		}
		if u != nil && rest == "profile-image" && u.ProfileImage != "" {
			if p := s.paths.Find(u.ProfileImage); p != "" {
				sendFile(w, r, p, "", mimeOf(p))
				return
			}
		}
	case "cluster-groups":
		send(w, []any{})
		return
	}
	fail(w, 404, "Nie znaleziono w backupie")
}

func readOnly(w http.ResponseWriter) { fail(w, 403, "Backup jest tylko do odczytu") }

func (s *View) apiPost(w http.ResponseWriter, r *http.Request, path string) {
	d := M{}
	isForm := strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded")
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		fail(w, 413, "Za duże zapytanie")
		return
	}
	if isForm {
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		r.ParseForm()
		d["archiveName"] = r.PostForm.Get("archiveName")
		ids := []any{}
		for _, id := range strings.Split(r.PostForm.Get("assetIds"), ",") {
			ids = append(ids, id)
		}
		d["assetIds"] = ids
		d["edited"] = r.PostForm.Get("edited") == "true"
	} else if len(body) > 0 && json.Unmarshal(body, &d) != nil {
		fail(w, 400, "Nieprawidłowe zapytanie")
		return
	}
	ids := func() []string {
		out := []string{}
		vs, _ := d["assetIds"].([]any)
		for _, v := range vs {
			if x, ok := v.(string); ok {
				out = append(out, x)
			}
		}
		return out
	}
	switch path {
	case "search/metadata", "search/smart":
		s.searchPage(w, d)
	case "search/statistics":
		send(w, M{"total": len(s.search(d))})
	case "download/info":
		list := ids()
		if id, _ := d["albumId"].(string); id != "" {
			if a := s.lib().albumByID[id]; a != nil && s.canSee(a) {
				list = a.Assets
			}
		}
		limit := int64(4 << 30)
		if v, ok := d["archiveSize"].(float64); ok && v > 0 {
			limit = int64(v)
		}
		var archives []M
		var total, size int64
		cur := []string{}
		flush := func() {
			if len(cur) > 0 {
				archives = append(archives, M{"size": size, "assetIds": cur})
				cur, size = []string{}, 0
			}
		}
		// videos of live photos come along, except those that are embedded in the photo anyway
		for _, id := range append([]string(nil), list...) {
			if a := s.asset(r, id); a != nil && a.LiveVideo != "" {
				if v := s.lib().byID[a.LiveVideo]; v != nil && !strings.Contains(v.Path, "encoded-video/") {
					list = append(list, v.ID)
				}
			}
		}
		for _, id := range list {
			a := s.asset(r, id)
			if a == nil || a.Deleted {
				continue
			}
			if size+a.Exif.Size > limit {
				flush()
			}
			cur, size, total = append(cur, a.ID), size+a.Exif.Size, total+a.Exif.Size
		}
		flush()
		if archives == nil {
			archives = []M{}
		}
		send(w, M{"totalSize": total, "archives": archives})
	case "download/archive":
		name, _ := d["archiveName"].(string)
		s.archive(w, r, ids(), name, d["edited"] == true)
	case "auth/session/unlock":
		pin, _ := d["pinCode"].(string)
		if h := s.user().PinCode; h == "" || bcrypt.CompareHashAndPassword([]byte(h), []byte(pin)) != nil {
			fail(w, 400, "Wrong PIN code")
			return
		}
		s.unlock()
		w.WriteHeader(204)
	case "auth/session/lock":
		s.lock()
		w.WriteHeader(204)
	default:
		readOnly(w)
	}
}

func (s *View) preferences() M {
	on := M{"enabled": true, "sidebarWeb": true}
	return M{
		"albums": M{"defaultAssetOrder": "desc"}, "folders": on, "tags": on, "memories": M{"enabled": true, "sidebarWeb": true, "duration": 5},
		"people": M{"enabled": true, "sidebarWeb": true, "minimumFaces": s.user().MinFaces, "updateStrategy": "self"}, "ratings": M{"enabled": true},
		"sharedLinks": M{"enabled": false, "sidebarWeb": false}, "recentlyAdded": M{"sidebarWeb": true}, "cast": M{"gCastEnabled": false},
		"emailNotifications":   M{"enabled": false, "albumInvite": false, "albumUpdate": false},
		"appriseNotifications": M{"enabled": false, "albumInvite": false, "albumUpdate": false, "tag": "", "urls": []string{}, "useServerConfig": false},
		"download":             M{"archiveSize": 4 << 30, "includeEmbeddedVideos": false},
		"purchase":             M{"showSupportBadge": false, "hideBuyButtonUntil": "2124-01-01T00:00:00.000Z"},
	}
}

const (
	mapLight = "https://tiles.immich.cloud/v1/style/light.json"
	mapDark  = "https://tiles.immich.cloud/v1/style/dark.json"
)

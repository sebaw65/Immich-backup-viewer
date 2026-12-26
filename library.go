package main

import (
	"encoding/base64"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Bump when the structures below change, so an old index file is rebuilt.
const indexVersion = 2

type AssetFile struct {
	Type, Path string
	Edited     bool
}

type Exif struct {
	Make, Model, Lens, Orientation, City, State, Country, Description string
	Exposure, TimeZone, Projection                                    string
	W, H, Size, ISO, Taken, Modified                                  int64
	Rating, FNumber, Focal, Lat, Lon                                  Num
}

// Asset times are Unix milliseconds. Local holds the wall-clock time stored as if it were UTC.
type Asset struct {
	ID, Owner, Type, Path, Name, Library, LiveVideo, Stack, Duplicate, Visibility string
	Checksum, Thumbhash                                                           string
	Created, FileCreated, FileModified, Local, Updated, DeletedAt                 int64
	Duration                                                                      int64 // ms, -1 when unknown
	Deleted, Purged, Favorite, Offline, Edited                                    bool
	W, H                                                                          int64
	Files                                                                         []AssetFile
	Exif                                                                          Exif
	Tags                                                                          []string
	Faces                                                                         []int32
}

type Face struct {
	ID, Asset, Person, Source string
	W, H, X1, Y1, X2, Y2      int64
}

type User struct {
	ID, Email, Name, Avatar, ProfileImage, StorageLabel, PinCode string
	Created, Updated, ProfileChanged                             int64
	MinFaces                                                     int
}

type Person struct {
	ID, Owner, Name, Thumb, Birth, FaceID, Color string
	Hidden, Favorite                             bool
	Updated                                      int64
}

type AlbumUser struct{ User, Role string }

type Album struct {
	ID, Name, Description, Thumb, Order string
	Created, Updated                    int64
	Pinned, Activity                    bool
	Users                               []AlbumUser
	Assets                              []string
}

type Tag struct {
	ID, User, Value, Color, Parent string
	Created, Updated               int64
}

type Memory struct {
	ID, Owner, Type, Data                  string
	Saved                                  bool
	Created, Updated, At, Seen, Show, Hide int64
	Assets                                 []string
}

type Partner struct {
	By, With   string
	InTimeline bool
}

type Library struct {
	Version  int
	Source   string // identifies the dump this index was built from
	DumpName string
	MinFaces int
	Assets   []*Asset // newest first
	Faces    []Face
	Users    []*User
	People   []*Person
	Albums   []*Album
	Tags     []*Tag
	Memories []*Memory
	Partners []Partner
	Stacks   map[string]string // stack id -> primary asset id
	Release  string

	byID      map[string]*Asset
	userByID  map[string]*User
	albumByID map[string]*Album
	tagByID   map[string]*Tag
	stacked   map[string][]*Asset
	person    map[string]*Person // owner + "/" + person id
}

func b64(hexBytea string) string {
	b, err := hex.DecodeString(strings.TrimPrefix(hexBytea, `\x`))
	if err != nil || len(b) == 0 {
		return ""
	}
	return base64.StdEncoding.EncodeToString(b)
}

// Older versions store "0:01:02.345", newer ones milliseconds.
func parseDuration(s string) int64 {
	if s == "" {
		return -1
	}
	if !strings.Contains(s, ":") {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n <= 0 {
			return -1
		}
		return n
	}
	total := 0.0
	for _, p := range strings.Split(s, ":") {
		v, err := strconv.ParseFloat(p, 64)
		if err != nil {
			return -1
		}
		total = total*60 + v
	}
	if total <= 0 {
		return -1
	}
	return int64(total*1000 + 0.5)
}

func swapped(orientation string) bool {
	switch orientation {
	case "5", "6", "7", "8", "90", "-90", "270":
		return true
	}
	return false
}

func BuildLibrary(dump string, read *atomic.Int64) (*Library, error) {
	l := &Library{Version: indexVersion, DumpName: filepath.Base(dump), MinFaces: 3, Stacks: map[string]string{}}
	assets := map[string]*Asset{}
	albums := map[string]*Album{}
	memories := map[string]*Memory{}
	files := map[string][]AssetFile{}
	exifs := map[string]Exif{}
	tagged := map[string][]string{}
	users := map[string]*User{}
	albumOwner := map[string]string{}
	albumAssets := map[string][]string{}
	albumUsers := map[string][]AlbumUser{}
	memoryAssets := map[string][]string{}
	var latest int64

	h := map[string]func(*Row){}
	on := func(fn func(*Row), names ...string) {
		for _, n := range names {
			h[n] = fn
		}
	}

	on(func(r *Row) {
		a := &Asset{
			ID: r.Str("id"), Owner: r.Str("ownerId", "userId"), Type: r.Str("type"), Path: r.Str("originalPath"),
			Name: r.Str("originalFileName"), Library: r.Str("libraryId"), LiveVideo: r.Str("livePhotoVideoId"),
			Stack: r.Str("stackId"), Duplicate: r.Str("duplicateId"), Visibility: r.Str("visibility"),
			Checksum: b64(r.Str("checksum")), Thumbhash: b64(r.Str("thumbhash")),
			Created: r.Time("createdAt"), FileCreated: r.Time("fileCreatedAt"), FileModified: r.Time("fileModifiedAt"),
			Local: r.Time("localDateTime", "fileCreatedAt"), Updated: r.Time("updatedAt"), DeletedAt: r.Time("deletedAt"),
			Duration: parseDuration(r.Str("duration")), Deleted: !r.Null("deletedAt"), Purged: r.Str("status") == "deleted",
			Favorite: r.Bool("isFavorite", false), Offline: r.Bool("isOffline", false), Edited: r.Bool("isEdited", false),
			W: r.Int("width"), H: r.Int("height"),
		}
		if a.Visibility == "" {
			switch {
			case !r.Bool("isVisible", true):
				a.Visibility = "hidden"
			case r.Bool("isArchived", false):
				a.Visibility = "archive"
			default:
				a.Visibility = "timeline"
			}
		}
		if a.Type == "VIDEO" && a.Duration < 0 {
			a.Duration = 0
		}
		// before the separate file table, paths were columns of the asset
		for col, t := range map[string]string{"previewPath": "preview", "resizePath": "preview", "thumbnailPath": "thumbnail", "webpPath": "thumbnail", "encodedVideoPath": "encoded_video"} {
			if p := r.Str(col); p != "" {
				a.Files = append(a.Files, AssetFile{Type: t, Path: p})
			}
		}
		assets[a.ID] = a
	}, "asset", "assets")

	on(func(r *Row) {
		id := r.Str("assetId")
		files[id] = append(files[id], AssetFile{r.Str("type"), r.Str("path"), r.Bool("isEdited", false)})
	}, "asset_file", "asset_files")

	on(func(r *Row) {
		exifs[r.Str("assetId")] = Exif{
			Make: r.Str("make"), Model: r.Str("model"), Lens: r.Str("lensModel"), Orientation: r.Str("orientation"),
			City: r.Str("city"), State: r.Str("state"), Country: r.Str("country"), Description: r.Str("description"),
			Exposure: r.Str("exposureTime"), TimeZone: r.Str("timeZone"), Projection: r.Str("projectionType"),
			W: r.Int("exifImageWidth"), H: r.Int("exifImageHeight"), Size: r.Int("fileSizeInByte"), ISO: r.Int("iso"),
			Taken: r.Time("dateTimeOriginal"), Modified: r.Time("modifyDate"), Rating: r.Float("rating"),
			FNumber: r.Float("fNumber"), Focal: r.Float("focalLength"), Lat: r.Float("latitude"), Lon: r.Float("longitude"),
		}
	}, "asset_exif", "exif")

	on(func(r *Row) {
		if !r.Null("deletedAt") || !r.Bool("isVisible", true) {
			return
		}
		l.Faces = append(l.Faces, Face{
			ID: r.Str("id"), Asset: r.Str("assetId"), Person: r.Str("personGroupId", "personId"), Source: r.Str("sourceType"),
			W: r.Int("imageWidth"), H: r.Int("imageHeight"),
			X1: r.Int("boundingBoxX1"), Y1: r.Int("boundingBoxY1"), X2: r.Int("boundingBoxX2"), Y2: r.Int("boundingBoxY2"),
		})
	}, "asset_face", "asset_faces")

	on(func(r *Row) {
		l.People = append(l.People, &Person{
			ID: r.Str("personGroupId", "id"), Owner: r.Str("ownerId"), Name: r.Str("name"), Thumb: r.Str("thumbnailPath"),
			Birth: r.Str("birthDate"), FaceID: r.Str("faceAssetId"), Color: r.Str("color"),
			Hidden: r.Bool("isHidden", false), Favorite: r.Bool("isFavorite", false), Updated: r.Time("updatedAt"),
		})
	}, "person")

	on(func(r *Row) {
		if !r.Null("deletedAt") {
			return
		}
		u := &User{
			ID: r.Str("id"), Email: r.Str("email"), Name: r.Str("name"), Avatar: r.Str("avatarColor"),
			ProfileImage: r.Str("profileImagePath"), StorageLabel: r.Str("storageLabel"), PinCode: r.Str("pinCode"),
			Created: r.Time("createdAt"), Updated: r.Time("updatedAt"), ProfileChanged: r.Time("profileChangedAt"),
		}
		users[u.ID] = u
		l.Users = append(l.Users, u)
	}, "user", "users")

	minFaces := map[string]int{}
	on(func(r *Row) {
		if r.Str("key") != "preferences" {
			return
		}
		var p struct {
			People struct{ MinimumFaces int }
		}
		if json.Unmarshal([]byte(r.Str("value")), &p) == nil && p.People.MinimumFaces > 0 {
			minFaces[r.Str("userId")] = p.People.MinimumFaces
		}
	}, "user_metadata")

	on(func(r *Row) {
		if r.Str("key") != "system-config" {
			return
		}
		var c struct {
			MachineLearning struct{ FacialRecognition struct{ MinFaces int } }
		}
		if json.Unmarshal([]byte(r.Str("value")), &c) == nil && c.MachineLearning.FacialRecognition.MinFaces > 0 {
			l.MinFaces = c.MachineLearning.FacialRecognition.MinFaces
		}
	}, "system_metadata")

	on(func(r *Row) {
		if !r.Null("deletedAt") {
			return
		}
		a := &Album{
			ID: r.Str("id"), Name: r.Str("albumName"), Description: r.Str("description"), Thumb: r.Str("albumThumbnailAssetId"),
			Order: r.Str("order"), Created: r.Time("createdAt"), Updated: r.Time("updatedAt"),
			Pinned: r.Bool("isPinned", false), Activity: r.Bool("isActivityEnabled", true),
		}
		if a.Order == "" {
			a.Order = "desc"
		}
		albums[a.ID] = a
		albumOwner[a.ID] = r.Str("ownerId")
		l.Albums = append(l.Albums, a)
	}, "album", "albums")

	on(func(r *Row) {
		id := r.Str("albumId", "albumsId")
		albumAssets[id] = append(albumAssets[id], r.Str("assetId", "assetsId"))
	}, "album_asset", "albums_assets_assets")

	on(func(r *Row) {
		id := r.Str("albumId", "albumsId")
		albumUsers[id] = append(albumUsers[id], AlbumUser{r.Str("userId", "usersId"), r.Str("role")})
	}, "album_user", "albums_shared_users_users")

	on(func(r *Row) { l.Stacks[r.Str("id")] = r.Str("primaryAssetId") }, "stack", "asset_stack")

	on(func(r *Row) {
		l.Tags = append(l.Tags, &Tag{r.Str("id"), r.Str("userId"), r.Str("value", "name"), r.Str("color"), r.Str("parentId"), r.Time("createdAt"), r.Time("updatedAt")})
	}, "tag", "tags")
	on(func(r *Row) {
		id := r.Str("assetId", "assetsId")
		tagged[id] = append(tagged[id], r.Str("tagId", "tagsId"))
	}, "tag_asset")

	on(func(r *Row) {
		if !r.Null("deletedAt") {
			return
		}
		m := &Memory{
			ID: r.Str("id"), Owner: r.Str("ownerId"), Type: r.Str("type"), Data: r.Str("data"), Saved: r.Bool("isSaved", false),
			Created: r.Time("createdAt"), Updated: r.Time("updatedAt"), At: r.Time("memoryAt"), Seen: r.Time("seenAt"),
			Show: r.Time("showAt"), Hide: r.Time("hideAt"),
		}
		memories[m.ID] = m
		l.Memories = append(l.Memories, m)
	}, "memory", "memories")
	on(func(r *Row) {
		id := r.Str("memoriesId", "memoryId")
		memoryAssets[id] = append(memoryAssets[id], r.Str("assetId", "assetsId"))
	}, "memory_asset", "memories_assets_assets")

	on(func(r *Row) {
		l.Partners = append(l.Partners, Partner{r.Str("sharedById"), r.Str("sharedWithId"), r.Bool("inTimeline", false)})
	}, "partner", "partners")

	on(func(r *Row) {
		if t := r.Time("createdAt"); t >= latest {
			latest, l.Release = t, r.Str("version")
		}
	}, "version_history")

	if err := ParseDump(dump, read, h); err != nil {
		return nil, err
	}
	if len(users) == 0 {
		return nil, errNoCopy
	}

	same := map[string]string{} // repeated texts share memory
	intern := func(ps ...*string) {
		for _, p := range ps {
			if v, ok := same[*p]; ok {
				*p = v
			} else {
				same[*p] = *p
			}
		}
	}
	for id, a := range assets {
		if a.Purged {
			continue
		}
		a.Files = append(a.Files, files[id]...)
		a.Exif = exifs[id]
		e := &a.Exif
		intern(&a.Owner, &a.Type, &a.Library, &a.Visibility, &e.Make, &e.Model, &e.Lens, &e.Orientation, &e.City, &e.State, &e.Country, &e.Exposure, &e.TimeZone, &e.Projection)
		for i := range a.Files {
			intern(&a.Files[i].Type)
		}
		a.Tags = tagged[id]
		if a.W == 0 || a.H == 0 {
			a.W, a.H = a.Exif.W, a.Exif.H
			if swapped(a.Exif.Orientation) {
				a.W, a.H = a.H, a.W
			}
		}
		l.Assets = append(l.Assets, a)
	}
	sort.Slice(l.Assets, func(i, j int) bool {
		a, b := l.Assets[i], l.Assets[j]
		if a.FileCreated != b.FileCreated {
			return a.FileCreated > b.FileCreated
		}
		return a.Name > b.Name || a.Name == b.Name && a.ID > b.ID
	})
	for i := range l.Faces {
		if a := assets[l.Faces[i].Asset]; a != nil {
			a.Faces = append(a.Faces, int32(i))
		}
	}
	for id, a := range albums {
		a.Assets = albumAssets[id]
		// the interface treats the first album user as the owner
		us := albumUsers[id]
		if o := albumOwner[id]; o != "" {
			us = append([]AlbumUser{{o, "owner"}}, us...)
		}
		sort.SliceStable(us, func(i, j int) bool { return us[i].Role == "owner" && us[j].Role != "owner" })
		for _, u := range us {
			if users[u.User] != nil {
				a.Users = append(a.Users, u)
			}
		}
	}
	for id, m := range memories {
		m.Assets = memoryAssets[id]
	}
	for _, u := range l.Users {
		u.MinFaces = minFaces[u.ID]
		if u.MinFaces == 0 {
			u.MinFaces = l.MinFaces
		}
		if u.Avatar == "" {
			u.Avatar = "primary"
		}
	}
	sort.Slice(l.Users, func(i, j int) bool { return l.Users[i].Created < l.Users[j].Created })
	sort.Slice(l.Tags, func(i, j int) bool { return l.Tags[i].Value < l.Tags[j].Value })
	l.link()
	return l, nil
}

// link rebuilds the lookup maps that are not stored in the index file.
func (l *Library) link() {
	l.byID = make(map[string]*Asset, len(l.Assets))
	l.stacked = map[string][]*Asset{}
	for _, a := range l.Assets {
		l.byID[a.ID] = a
		if a.Stack != "" && !a.Deleted {
			l.stacked[a.Stack] = append(l.stacked[a.Stack], a)
		}
	}
	l.userByID, l.albumByID, l.tagByID = map[string]*User{}, map[string]*Album{}, map[string]*Tag{}
	for _, u := range l.Users {
		l.userByID[u.ID] = u
	}
	for _, a := range l.Albums {
		l.albumByID[a.ID] = a
	}
	for _, t := range l.Tags {
		l.tagByID[t.ID] = t
	}
	l.person = map[string]*Person{}
	for _, p := range l.People {
		l.person[p.Owner+"/"+p.ID] = p
	}
}

// stackSize counts the photos in the stack of an asset, without those in the locked folder.
func (l *Library) stackSize(a *Asset) int {
	n := 0
	if a.Stack != "" {
		for _, x := range l.stacked[a.Stack] {
			if x.Visibility != "locked" {
				n++
			}
		}
	}
	return n
}

func dumpSource(dump string) (string, error) {
	st, err := os.Stat(dump)
	if err != nil {
		return "", err
	}
	// name, size and time instead of the full path: the drive letter changes between computers
	return fmt.Sprintf("%s|%d|%d", st.Name(), st.Size(), st.ModTime().Truncate(2*time.Second).Unix()), nil
}

// OpenLibrary loads the saved index when it matches the dump, otherwise imports the dump.
func OpenLibrary(dump, index string, read *atomic.Int64) (*Library, error) {
	src, err := dumpSource(dump)
	if err != nil {
		return nil, err
	}
	if f, err := os.Open(index); err == nil {
		l := &Library{}
		err = gob.NewDecoder(f).Decode(l)
		f.Close()
		if err == nil && l.Version == indexVersion && l.Source == src {
			l.link()
			return l, nil
		}
	}
	l, err := BuildLibrary(dump, read)
	if err != nil {
		return nil, err
	}
	l.Source = src
	tmp := index + ".tmp"
	if f, err := os.Create(tmp); err == nil {
		err = gob.NewEncoder(f).Encode(l)
		if cerr := f.Close(); err == nil && cerr == nil {
			err = os.Rename(tmp, index)
		}
		if err != nil {
			logf("index not saved: %v", err)
			os.Remove(tmp)
		}
	}
	return l, nil
}

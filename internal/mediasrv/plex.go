package mediasrv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"trackferry/internal/library"
	"trackferry/internal/store"
)

// Plex is a Plex Media Server as the library. Where the other servers hand out a token at
// sign-in, Plex hands one out at plex.tv: the token is kept (the password never), or people
// paste a token made on the server itself. The library comes from the server's first music
// section; the songs are indexed by their ratingKey.
type Plex struct {
	base
	version string // this program's, as the server is told
	http    *http.Client
}

// NewPlex reads the Plex account kept in dir.
func NewPlex(dir, version string) (*Plex, error) {
	p := &Plex{base: base{kind: library.KindPlex, name: "Plex", prefix: "px:", path: filepath.Join(dir, "plex.json")}, version: version, http: httpClient()}
	return p, p.load()
}

// plexHost is where a token is asked for. Signing in with a password goes through it; every
// other call goes to the server itself.
const plexHost = "https://plex.tv"

// plexProduct names this program to plex.tv and to the server.
const plexProduct = "TrackFerry"

// pcontainer is what Plex wraps every answer in, whichever kind of thing it holds.
type pcontainer struct {
	Size              int    `json:"size"`
	TotalSize         int    `json:"totalSize"`
	FriendlyName      string `json:"friendlyName"`
	Version           string `json:"version"`
	MachineIdentifier string `json:"machineIdentifier"`
	Directory         []struct {
		Key   string `json:"key"`
		Title string `json:"title"`
		Type  string `json:"type"`
	} `json:"Directory"`
	Metadata []pitem `json:"Metadata"`
}

// pitem is a song, a playlist or one entry of a playlist.
type pitem struct {
	RatingKey            string  `json:"ratingKey"`
	Type                 string  `json:"type"`
	Title                string  `json:"title"`
	GrandparentTitle     string  `json:"grandparentTitle"` // the artist
	ParentTitle          string  `json:"parentTitle"`      // the album
	Index                int     `json:"index"`            // the song's number on its album
	ParentIndex          int     `json:"parentIndex"`      // its disc
	Duration             int64   `json:"duration"`         // ms
	AddedAt              int64   `json:"addedAt"`          // unix seconds
	UserRating           float64 `json:"userRating"`       // 0 to 10: the nearest thing Plex has to a mark
	ParentRatingKey      string  `json:"parentRatingKey"`
	GrandparentRatingKey string  `json:"grandparentRatingKey"`
	ParentThumb          string  `json:"parentThumb"`
	GrandparentThumb     string  `json:"grandparentThumb"`
	Thumb                string  `json:"thumb"`
	LeafCount            int     `json:"leafCount"`      // songs in a playlist
	PlaylistItemID       int64   `json:"playlistItemID"` // where a song stands in a playlist
	Media                []struct {
		Container    string `json:"container"`
		AudioCodec   string `json:"audioCodec"`
		SamplingRate int    `json:"samplingRate"`
		BitDepth     int    `json:"bitDepth"`
		Part         []struct {
			Key  string `json:"key"` // how to fetch the file
			File string `json:"file"`
			Size int64  `json:"size"`
		} `json:"Part"`
	} `json:"Media"`
}

// request asks the server; out, when not nil, reads a JSON answer. rng is a Range value or "".
func (p *Plex) request(ctx context.Context, a Account, method, path string, q url.Values, rng string) (*http.Response, error) {
	u, err := Base(a.URL)
	if err != nil {
		return nil, err
	}
	u.Path += path
	if q != nil {
		u.RawQuery = q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, ErrAddress
	}
	p.identify(req, a)
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, reach(err)
	}
	return resp, nil
}

// identify says who asks: Plex wants a token and the name of the program on every call.
func (p *Plex) identify(req *http.Request, a Account) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Product", plexProduct)
	req.Header.Set("X-Plex-Version", p.version)
	req.Header.Set("X-Plex-Client-Identifier", a.DeviceID)
	if a.Token != "" {
		req.Header.Set("X-Plex-Token", a.Token)
	}
}

// call asks the server and reads its JSON answer into out.
func (p *Plex) call(ctx context.Context, a Account, method, path string, q url.Values, out any) error {
	resp, err := p.request(ctx, a, method, path, q, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return statusError(resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	var wrapped struct {
		MediaContainer json.RawMessage `json:"MediaContainer"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&wrapped); err != nil {
		return errors.New("服务器的回答读不懂")
	}
	if len(wrapped.MediaContainer) == 0 {
		return nil
	}
	if err := json.Unmarshal(wrapped.MediaContainer, out); err != nil {
		return errors.New("服务器的回答读不懂")
	}
	return nil
}

func (p *Plex) do(ctx context.Context, method, path string, q url.Values, out any) error {
	a, err := p.account()
	if err != nil {
		return err
	}
	err = p.call(ctx, a, method, path, q, out)
	p.note(err)
	return err
}

// identity asks the server what it is: this also says whether the token is good.
func (p *Plex) identity(ctx context.Context, a Account) (pcontainer, error) {
	var out pcontainer
	err := p.call(ctx, a, http.MethodGet, "/", nil, &out)
	if err != nil {
		return out, err
	}
	if out.MachineIdentifier == "" {
		return out, errors.New("这个地址回答的不是 Plex")
	}
	return out, nil
}

// musicKeys says which of the server's sections hold music: Plex keeps music under artists.
func (p *Plex) musicKeys(ctx context.Context, a Account) ([]string, string, error) {
	var out pcontainer
	if err := p.call(ctx, a, http.MethodGet, "/library/sections", nil, &out); err != nil {
		return nil, "", err
	}
	var keys []string
	for _, d := range out.Directory {
		if strings.EqualFold(d.Type, "artist") {
			keys = append(keys, d.Key)
		}
	}
	return keys, out.FriendlyName, nil
}

// clientID is how this program is known to the server and to plex.tv; one per install.
func (p *Plex) clientID() string {
	if a, err := p.account(); err == nil && a.DeviceID != "" {
		return a.DeviceID
	}
	return deviceID()
}

// LoginKey links with a token made on the server. A token belongs to the account that made
// it, so no user is needed.
func (p *Plex) LoginKey(ctx context.Context, raw, _, key string) Report {
	key = strings.TrimSpace(key)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	s := newSteps()
	u, err := Base(raw)
	if err != nil {
		return s.fail(StepAddress, ErrAddress)
	}
	s.ok(StepAddress, u.Host)
	if key == "" {
		return s.fail(StepSignIn, ErrNoKey)
	}
	a := Account{URL: u.String(), Token: key, Key: true, DeviceID: p.clientID()}
	if err := p.verify(ctx, s, &a); err != nil {
		return s.r
	}
	return p.finish(ctx, s, a)
}

// Login signs in at plex.tv with the password and keeps the token it hands out, not the
// password. plex.tv has to be reachable for this; a token pasted instead needs no network
// beyond the server itself.
func (p *Plex) Login(ctx context.Context, raw, user, password string) Report {
	user = strings.TrimSpace(user)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	s := newSteps()
	u, err := Base(raw)
	if err != nil {
		return s.fail(StepAddress, ErrAddress)
	}
	s.ok(StepAddress, u.Host)
	if user == "" {
		return s.fail(StepSignIn, ErrNoUser)
	}
	id := p.clientID()
	form := url.Values{"user[login]": {user}, "user[password]": {password}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, plexHost+"/users/sign_in.json", strings.NewReader(form.Encode()))
	if err != nil {
		return s.fail(StepSignIn, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	p.identify(req, Account{DeviceID: id})
	resp, err := p.http.Do(req)
	if err != nil {
		return s.fail(StepSignIn, errors.New("连不上 plex.tv，改用 Plex 服务器上建的令牌连接"))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return s.fail(StepSignIn, ErrSignIn)
	}
	if resp.StatusCode >= 300 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return s.fail(StepSignIn, fmt.Errorf("plex.tv 报错（%d）", resp.StatusCode))
	}
	var signed struct {
		User struct {
			AuthToken string `json:"authToken"`
			Username  string `json:"username"`
		} `json:"user"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&signed); err != nil || signed.User.AuthToken == "" {
		return s.fail(StepSignIn, ErrSignIn)
	}
	s.ok(StepSignIn, "已登录 plex.tv，只保存服务器令牌")
	a := Account{URL: u.String(), User: signed.User.Username, Token: signed.User.AuthToken, DeviceID: id}
	if err := p.verify(ctx, s, &a); err != nil {
		return s.r
	}
	return p.finish(ctx, s, a)
}

// verify checks the address and the token against the server; ok false: s.r says why.
func (p *Plex) verify(ctx context.Context, s *steps, a *Account) error {
	info, err := p.identity(ctx, *a)
	if err != nil {
		var se statusError
		switch {
		case errors.As(err, &se) && (se == http.StatusUnauthorized || se == http.StatusForbidden):
			s.fail(StepSignIn, ErrKey)
		case errors.As(err, &se) && se == http.StatusServiceUnavailable:
			s.fail(StepConnect, errors.New("Plex 还在启动，等它返回 200 再连"))
		case errors.As(err, &se):
			s.fail(StepConnect, errors.New("这个地址回答的不是 Plex"))
		default:
			s.fail(StepConnect, err)
		}
		return err
	}
	s.ok(StepConnect, strings.TrimSpace(info.FriendlyName+" · Plex "+info.Version))
	if _, _, err := p.musicKeys(ctx, *a); err != nil {
		s.fail(StepConnect, err)
		return err
	}
	a.ServerName, a.ServerVersion, a.MachineID = info.FriendlyName, info.Version, info.MachineIdentifier
	return nil
}

// finish counts the songs in the first music section and keeps the account.
func (p *Plex) finish(ctx context.Context, s *steps, a Account) Report {
	keys, _, err := p.musicKeys(ctx, a)
	if err != nil {
		return s.fail(StepLibrary, err)
	}
	if len(keys) == 0 {
		return s.fail(StepLibrary, errors.New("Plex 上没有音乐库，先在服务器上建一个音乐媒体库"))
	}
	q := url.Values{"type": {"10"}, "X-Plex-Container-Start": {"0"}, "X-Plex-Container-Size": {"1"}}
	var first pcontainer
	if err := p.call(ctx, a, http.MethodGet, "/library/sections/"+url.PathEscape(keys[0])+"/all", q, &first); err != nil {
		return s.fail(StepLibrary, err)
	}
	lib := strconv.Itoa(first.TotalSize) + " 首"
	if first.TotalSize == 0 {
		lib = "这个音乐库还是空的，等服务器扫完"
	}
	s.ok(StepLibrary, lib)
	a.LinkedMS = time.Now().UnixMilli()
	if err := p.keep(a); err != nil {
		return s.fail(StepLibrary, err)
	}
	s.r.OK = true
	v := p.View()
	s.r.View = &v
	return s.r
}

// Logout forgets the account here. A token from plex.tv stays valid there: revoke it in the
// server's settings, or sign out every device.
func (p *Plex) Logout(context.Context) error { return p.forget() }

// primary is the first music section: the one the library mirrors.
func (p *Plex) primary(ctx context.Context, a Account) (string, error) {
	keys, _, err := p.musicKeys(ctx, a)
	if err != nil {
		return "", err
	}
	if len(keys) == 0 {
		return "", errors.New("Plex 上没有音乐库")
	}
	return keys[0], nil
}

// Rows reads a page of the section's songs, in the order they were added, so new ones come last.
func (p *Plex) Rows(ctx context.Context, page, size int) ([]library.Row, int, error) {
	a, err := p.account()
	if err != nil {
		return nil, 0, err
	}
	key, err := p.primary(ctx, a)
	if err != nil {
		p.note(err)
		return nil, 0, err
	}
	q := url.Values{"type": {"10"}, "sort": {"addedAt:asc"},
		"X-Plex-Container-Start": {strconv.Itoa((page - 1) * size)}, "X-Plex-Container-Size": {strconv.Itoa(size)}}
	var out pcontainer
	err = p.call(ctx, a, http.MethodGet, "/library/sections/"+url.PathEscape(key)+"/all", q, &out)
	p.note(err)
	if err != nil {
		return nil, 0, err
	}
	rows := make([]library.Row, 0, len(out.Metadata))
	for _, it := range out.Metadata {
		rows = append(rows, p.row(it))
	}
	total := out.TotalSize
	if total <= 0 {
		total = -1
	}
	return rows, total, nil
}

func (p *Plex) row(it pitem) library.Row {
	container, codec, size, rate, bits, file := "", "", int64(0), 0, 0, ""
	if len(it.Media) > 0 {
		m := it.Media[0]
		container, codec, rate, bits = m.Container, m.AudioCodec, m.SamplingRate, m.BitDepth
		if len(m.Part) > 0 {
			size, file = m.Part[0].Size, m.Part[0].File
		}
	}
	// The file's own suffix is the surest word on what it holds; the container is the fallback.
	suffix := strings.TrimPrefix(strings.ToLower(filepath.Ext(file)), ".")
	f := format(suffix, codec)
	if f == "" {
		f = format(container, codec)
	}
	name := strings.TrimSpace(it.Title)
	if c := strings.TrimSpace(suffix + " " + codec); c != "" {
		name += "（" + c + "）"
	}
	switch {
	case it.RatingKey == "" || strings.TrimSpace(it.Title) == "":
		return library.Row{Skip: "broken", Name: name}
	case strings.Contains(strings.ToLower(codec), "dts"):
		return library.Row{Skip: "dts", Name: name}
	case f == "":
		return library.Row{Skip: "format", Name: name}
	}
	t := store.TrackRow{Path: p.prefix + it.RatingKey, GUID: it.RatingKey, Root: p.root(), Size: size, Title: strings.TrimSpace(it.Title),
		Artist: strings.TrimSpace(it.GrandparentTitle), Album: strings.TrimSpace(it.ParentTitle), DurationMS: it.Duration, Format: f,
		SampleRate: rate, Bits: bits, Tagged: true, Favorite: it.UserRating > 0,
		TrackNo: max(it.Index, 0), DiscNo: max(it.ParentIndex, 0)}
	if it.AddedAt > 0 {
		t.AddedMS = it.AddedAt * 1000
	}
	if it.ParentRatingKey != "" {
		t.AlbumID = p.prefix + it.ParentRatingKey
	}
	t.Cover = p.cover(it)
	return library.Row{Track: t, FilePath: file, Name: name}
}

// cover is the cover ID of a song: its album's picture, else its artist's, else its own.
func (p *Plex) cover(it pitem) string {
	switch {
	case it.ParentThumb != "" && it.ParentRatingKey != "":
		return p.prefix + it.ParentRatingKey
	case it.GrandparentThumb != "" && it.GrandparentRatingKey != "":
		return p.prefix + it.GrandparentRatingKey
	case it.Thumb != "":
		return p.prefix + it.RatingKey
	}
	return ""
}

func (p *Plex) root() string {
	if a, err := p.account(); err == nil && a.ServerName != "" {
		return a.ServerName
	}
	return p.name
}

// stream fetches a path of the server that holds audio.
func (p *Plex) stream(ctx context.Context, path, rng string) (*http.Response, error) {
	a, err := p.account()
	if err != nil {
		return nil, err
	}
	resp, err := p.request(ctx, a, http.MethodGet, path, nil, rng)
	p.note(err)
	if err != nil {
		return nil, err
	}
	return audio(resp)
}

// partKey finds where a song's file lives: Plex answers that per song, not per library page.
func (p *Plex) partKey(ctx context.Context, guid string) (string, error) {
	var out pcontainer
	if err := p.do(ctx, http.MethodGet, "/library/metadata/"+url.PathEscape(guid), nil, &out); err != nil {
		return "", err
	}
	for _, it := range out.Metadata {
		for _, m := range it.Media {
			for _, part := range m.Part {
				if part.Key != "" {
					return part.Key, nil
				}
			}
		}
	}
	return "", ErrRefused
}

// Open fetches the file as it is kept.
func (p *Plex) Open(ctx context.Context, guid, rng string) (*http.Response, error) {
	key, err := p.partKey(ctx, guid)
	if err != nil {
		return nil, err
	}
	return p.stream(ctx, key, rng)
}

// MP3 has the server convert the song. Plex transcode asks in bits per second and hands the
// audio back as one MP3 stream.
func (p *Plex) MP3(ctx context.Context, guid string, kbps, _ int, w io.Writer) (time.Duration, error) {
	kbps = max(kbps, 128)
	a, err := p.account()
	if err != nil {
		return 0, err
	}
	q := url.Values{
		"path": {"/library/metadata/" + guid}, "mediaIndex": {"0"}, "partIndex": {"0"},
		"protocol": {"http"}, "maxAudioBitrate": {strconv.Itoa(kbps * 1000)}, "audioBoost": {"100"},
		"session": {deviceID()}, "directPlay": {"0"}, "directStream": {"0"},
	}
	resp, err := p.request(ctx, a, http.MethodGet, "/music/:/transcode/universal/start.mp3", q, "")
	p.note(err)
	if err != nil {
		return 0, err
	}
	resp, err = audio(resp)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, err = io.Copy(w, resp.Body)
	return 0, err
}

// Cover fetches a cover by the ID kept on the song.
func (p *Plex) Cover(ctx context.Context, id, size string) (*http.Response, error) {
	a, err := p.account()
	if err != nil {
		return nil, err
	}
	px, _ := strconv.Atoi(size)
	px = max(px, 160)
	path := "/library/metadata/" + url.PathEscape(id) + "/thumb/" + strconv.Itoa(px) + "/" + strconv.Itoa(px)
	resp, err := p.request(ctx, a, http.MethodGet, path, nil, "")
	p.note(err)
	if err != nil {
		return nil, err
	}
	return image(resp)
}

// Lyrics reads nothing: Plex keeps no lyrics the server hands out. Other sources fill in.
func (p *Plex) Lyrics(context.Context, string) (string, error) { return "", nil }

// Favorite marks a song, or takes the mark away: Plex has ratings, not stars, so a mark is a
// top rating and taking it away is no rating at all.
func (p *Plex) Favorite(ctx context.Context, guid string, on bool) error {
	rating := "0"
	if on {
		rating = "10"
	}
	q := url.Values{"key": {guid}, "identifier": {"com.plexapp.plugins.library"}, "rating": {rating}}
	return p.do(ctx, http.MethodPut, "/:/rate", q, nil)
}

// Favorites lists nothing: Plex has no way to ask for the marked songs of a section, and the
// marks of a section read back song by song. The page shows the other sources' marks.
func (p *Plex) Favorites(context.Context) ([]library.RemoteSong, error) { return nil, nil }

// Playlists lists the audio playlists of the server.
func (p *Plex) Playlists(ctx context.Context) ([]library.RemoteList, error) {
	var out pcontainer
	if err := p.do(ctx, http.MethodGet, "/playlists", url.Values{"playlistType": {"audio"}}, &out); err != nil {
		return nil, err
	}
	lists := make([]library.RemoteList, 0, len(out.Metadata))
	for _, it := range out.Metadata {
		l := library.RemoteList{GUID: it.RatingKey, Name: it.Title, Tracks: it.LeafCount}
		if it.Thumb != "" {
			l.Cover = p.prefix + it.RatingKey
		}
		lists = append(lists, l)
	}
	return lists, nil
}

// playlist reads a playlist's entries, each saying where it stands in the playlist.
func (p *Plex) playlist(ctx context.Context, id string) ([]pitem, error) {
	var out pcontainer
	err := p.do(ctx, http.MethodGet, "/playlists/"+url.PathEscape(id)+"/items", nil, &out)
	return out.Metadata, err
}

func (p *Plex) PlaylistSongs(ctx context.Context, id string) ([]library.RemoteSong, error) {
	all, err := p.playlist(ctx, id)
	if err != nil {
		return nil, err
	}
	out := make([]library.RemoteSong, 0, len(all))
	for _, it := range all {
		if it.Type != "" && it.Type != "track" {
			continue
		}
		out = append(out, library.RemoteSong{GUID: it.RatingKey, Title: it.Title, Artist: it.GrandparentTitle,
			Album: it.ParentTitle, DurationMS: it.Duration})
	}
	return out, nil
}

// CreatePlaylist makes an empty audio playlist; songs go in one by one after it.
func (p *Plex) CreatePlaylist(ctx context.Context, name string, _ []byte) (string, error) {
	q := url.Values{"type": {"audio"}, "title": {name}, "smart": {"0"}}
	var out pcontainer
	if err := p.do(ctx, http.MethodPost, "/playlists", q, &out); err != nil {
		return "", err
	}
	if len(out.Metadata) == 0 || out.Metadata[0].RatingKey == "" {
		return "", errors.New("服务器没有说新歌单的编号")
	}
	return out.Metadata[0].RatingKey, nil
}

// PutInPlaylist adds a song to a playlist, or takes every copy of it out. Plex names a song
// in a playlist by the server's own ID, so the playlist has to be read to take one out.
func (p *Plex) PutInPlaylist(ctx context.Context, playlist, guid string, on bool) (bool, error) {
	a, err := p.account()
	if err != nil {
		return false, err
	}
	path := "/playlists/" + url.PathEscape(playlist) + "/items"
	if on {
		if a.MachineID == "" {
			return false, errors.New("服务器没有给过它的编号，重新连接一次 Plex")
		}
		uri := "server://" + a.MachineID + "/com.plexapp.plugins.library/library/metadata/" + guid
		if err := p.do(ctx, http.MethodPut, path, url.Values{"uri": {uri}}, nil); err != nil {
			return false, err
		}
		return true, nil
	}
	all, err := p.playlist(ctx, playlist)
	if err != nil {
		return false, err
	}
	changed := false
	for _, it := range all {
		if it.RatingKey != guid || it.PlaylistItemID == 0 {
			continue
		}
		if err := p.do(ctx, http.MethodDelete, path+"/"+strconv.FormatInt(it.PlaylistItemID, 10), nil, nil); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// TriggerScan 让 Plex 立即重扫所有媒体库。
func (p *Plex) TriggerScan(ctx context.Context) error {
	return p.do(ctx, http.MethodGet, "/library/sections/all/refresh", nil, nil)
}

// RecentRows 按入库时间倒序取最新的曲目：刚写进音乐目录的歌，下一次扫描就在最前面。
func (p *Plex) RecentRows(ctx context.Context, _ string, limit int) ([]library.Row, error) {
	a, err := p.account()
	if err != nil {
		return nil, err
	}
	key, err := p.primary(ctx, a)
	if err != nil {
		return nil, err
	}
	q := url.Values{"type": {"10"}, "sort": {"addedAt:desc"},
		"X-Plex-Container-Start": {"0"}, "X-Plex-Container-Size": {strconv.Itoa(max(limit, 30))}}
	var out pcontainer
	err = p.call(ctx, a, http.MethodGet, "/library/sections/"+url.PathEscape(key)+"/all", q, &out)
	p.note(err)
	if err != nil {
		return nil, err
	}
	rows := make([]library.Row, 0, len(out.Metadata))
	for _, it := range out.Metadata {
		rows = append(rows, p.row(it))
	}
	return rows, nil
}

var (
	_ library.Server           = (*Plex)(nil)
	_ library.PlaylistCreator  = (*Plex)(nil)
	_ library.Scanner          = (*Plex)(nil)
	_ library.RecentScanner    = (*Plex)(nil)
)
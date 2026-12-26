package main

// Runs the real routes against fake media servers and a fake sign-in service.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const token = "tok-secret"

var video = bytes.Repeat([]byte("0123456789abcdef"), 640)

const jfItem = `{"Id":"e1","Type":"Episode","Name":"Pilot","SeriesName":"Show","SeriesId":"s1","ParentIndexNumber":1,"IndexNumber":2,"RunTimeTicks":200,"UserData":{"PlayedPercentage":50,"PlaybackPositionTicks":70000000},
"MediaSources":[{"Id":"e1","DefaultAudioStreamIndex":1,"MediaStreams":[{"Type":"Audio","Index":1,"DisplayTitle":"Japanese"},{"Type":"Subtitle","Index":3,"Language":"eng","DisplayTitle":"English"}]}]}`

func plexFilm(id, container string) string { return plexVideo(id, container, "h264", 8, 9000) }
func plexVideo(id, container, codec string, depth, bitrate int) string {
	return fmt.Sprintf(`{"type":"movie","ratingKey":"%s","title":"Film","year":1999,"viewOffset":25000,"duration":100000,"Media":[{"container":"%s","videoCodec":"%s","audioCodec":"aac","bitrate":%d,
"Part":[{"id":5,"key":"/library/parts/5/1/file.%s","Stream":[{"streamType":1,"id":10,"index":0,"codec":"%s","bitDepth":%d},{"streamType":2,"id":11,"index":1,"codec":"aac","displayTitle":"English","selected":true},
{"streamType":2,"id":14,"index":2,"codec":"ac3","displayTitle":"Japanese"},{"streamType":3,"id":12,"index":3,"codec":"pgs","displayTitle":"English signs"},{"streamType":3,"id":13,"index":2,"codec":"ass","displayTitle":"English"},
{"streamType":3,"id":15,"codec":"srt","key":"/library/streams/15","displayTitle":"English file"}]}]}]}`, id, container, codec, bitrate, container, codec, depth)
}
func plexBox(kind, inner string) string { return `{"MediaContainer":{"` + kind + `":[` + inner + `]}}` }

func jellyfin() map[string]string {
	return map[string]string{
		"/UserViews":                `{"Items":[{"Name":"Anime","Id":"lib1","CollectionType":"tvshows"},{"Name":"Music","Id":"m","CollectionType":"music"}]}`,
		"/Users/u1/Views":           `{"Items":[{"Name":"Anime","Id":"lib1","CollectionType":"tvshows"}]}`,
		"/UserItems/Resume":         `{"Items":[]}`,
		"/Users/u1/Items/Resume":    `{"Items":[` + jfItem + `]}`,
		"/Sessions":                 `[{"UserName":"ann","Client":"Web","NowPlayingItem":` + jfItem + `,"PlayState":{"PositionTicks":50,"IsPaused":true}},{"UserName":"idle"}]`,
		"/Items":                    `{"Items":[` + jfItem + `]}`,
		"/Items/e1/Images/Primary":  "poster",
		"/Items/e1/Images/Backdrop": "wide",
		"/Items/e1/PlaybackInfo":    `{"PlaySessionId":"ps","MediaSources":[{"Id":"e1","TranscodingUrl":"/videos/e-1/master.m3u8?ApiKey=` + token + `"}]}`,
		"/videos/e-1/master.m3u8":   "#EXTM3U\n#EXT-X-MAP:URI=\"/videos/e-1/init.mp4\"\nmain.m3u8?ApiKey=" + token + "\n/videos/e-1/abs.m3u8\n",
		"/videos/e-1/hls1/0.ts":     string(video),
		"/Videos/ActiveEncodings":   "",
	}
}

func plexRoutes() map[string]string {
	return map[string]string{
		"/library/sections/all":       plexBox("Directory", `{"key":"1","title":"Movies","type":"movie"},{"key":"2","title":"Photos","type":"photo"}`),
		"/status/sessions":            `{"MediaContainer":{"size":0}}`,
		"/library/sections/1/all":     plexBox("Metadata", plexFilm("7", "mp4")),
		"/library/metadata/7":         plexBox("Metadata", plexFilm("7", "mp4")),
		"/library/metadata/8":         plexBox("Metadata", plexFilm("8", "mkv")),
		"/library/metadata/20":        plexBox("Metadata", plexVideo("20", "mkv", "hevc", 10, 9000)),
		"/library/metadata/21":        plexBox("Metadata", plexVideo("21", "mkv", "h264", 10, 9000)),
		"/library/metadata/22":        plexBox("Metadata", plexVideo("22", "mkv", "hevc", 8, 60000)),
		"/library/streams/15":         "1\n00:00:01,000 --> 00:00:02,000\nFrom a file\n\n",
		"/hubs/search":                plexBox("Hub", `{"type":"movie","Metadata":[`+plexFilm("7", "mp4")+`]}`),
		"/hubs/continueWatching":      plexBox("Hub", `{"title":"Continue Watching","Metadata":[{"type":"episode","ratingKey":"9","title":"Pilot","grandparentTitle":"Show","grandparentRatingKey":"3","parentIndex":1,"index":2}]}`),
		"/hubs/promoted":              plexBox("Hub", `{"title":"Weiterschauen","hubIdentifier":"home.continue","Metadata":[`+plexFilm("7", "mp4")+`]},{"title":"Holiday List","Metadata":[`+plexFilm("7", "mp4")+`]},{"title":"Songs","Metadata":[{"type":"album","ratingKey":"4"}]},{"title":"New Seasons","Metadata":[{"type":"season","ratingKey":"5","parentRatingKey":"3","title":"Season 1","parentTitle":"Show"}]}`),
		"/library/parts/5":            "",
		"/library/parts/5/1/file.mp4": string(video),
		plexTranscode + "decision":    `{"MediaContainer":{"generalDecisionCode":1001}}`,
		plexTranscode + "start.m3u8":  "#EXTM3U\n",
		plexTranscode + "ping":        "",
		plexTranscode + "stop":        "",
	}
}

type world struct {
	t          *testing.T
	base, silo string
	plex       map[string]string
	mu         sync.Mutex
	seen       []*url.URL
	saved      []Connection
	allowed    map[string]bool // Plex sessions that may read the file as it is
	refuse     bool
}

func (w *world) fake(routes map[string]string, header string) string {
	s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.seen = append(w.seen, r.URL)
		body, ok := routes[r.URL.Path]
		// Like Plex 1.43: a file only for a session that asked, under the same name.
		q := r.URL.Query()
		session := cmp.Or(q.Get("X-Plex-Session-Identifier"), r.Header.Get("X-Plex-Session-Identifier"))
		if r.URL.Path == plexTranscode+"decision" && q.Get("directPlay") == "1" {
			body = `{"MediaContainer":{"generalDecisionCode":2000,"generalDecisionText":"Not enough bandwidth"}}`
			if !w.refuse {
				w.allowed[session], body = true, `{"MediaContainer":{"generalDecisionCode":1000}}`
			}
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/library/parts/5/1/") && !w.allowed[session]:
			rw.WriteHeader(503)
		case !strings.Contains(r.Header.Get(header), token):
			rw.WriteHeader(401)
		case !ok:
			rw.WriteHeader(404)
		default:
			if strings.Contains(r.URL.Path, "Images") {
				rw.Header().Set("Content-Type", "image/jpeg")
			} else {
				rw.Header().Set("Content-Type", "video/mp4")
			}
			http.ServeContent(rw, r, "", time.Time{}, strings.NewReader(body))
		}
	}))
	w.t.Cleanup(s.Close)
	return s.URL
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, plex: plexRoutes(), allowed: map[string]bool{}}
	thief := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("redirect followed, headers sent: %v", r.Header)
	}))
	redirect := httptest.NewServer(http.RedirectHandler(thief.URL, 302))
	silo := w.fake(jellyfin(), "Authorization")
	owned := []Connection{
		{"P", "plex", "P", w.fake(w.plex, "X-Plex-Token"), token, "", true, false},
		{"J", "jellyfin", "J", w.fake(jellyfin(), "Authorization"), token, "u1", true, false},
		{"E", "emby", "E", w.fake(jellyfin(), "X-Emby-Token"), token, "u1", true, false},
		{"S", "silo", "S", silo, token, "u1", true, false},
		{"D", "plex", "down", "http://127.0.0.1:9", token, "", true, false},
		{"R", "jellyfin", "redir", redirect.URL, token, "u1", true, false}}
	auth := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		c, _ := r.Cookie("who")
		internal := strings.HasPrefix(r.URL.Path, "/internal/")
		switch {
		case internal && r.Header.Get("X-Internal-Key") != "key":
			t.Error("internal route called without the key")
		case r.URL.Path == "/internal/connections" && r.Method == "POST":
			var d struct{ Add *Connection }
			json.NewDecoder(r.Body).Decode(&d)
			if d.Add != nil {
				w.saved = append(w.saved, *d.Add)
			}
			io.WriteString(rw, `{"data":{}}`)
		case internal && r.URL.Path != "/internal/session":
			io.WriteString(rw, `{"data":{"people":[]}}`)
		case !internal:
			fmt.Fprintf(rw, `{"path":%q,"ip":%q,"key":%q}`, r.URL.Path, r.Header.Get("X-Client-Ip"), r.Header.Get("X-Internal-Key"))
		case c != nil && c.Value == "owner" || c != nil && c.Value == "member":
			json.NewEncoder(rw).Encode(object{"id": c.Value, "role": c.Value, "connections": owned, "ownerUrls": []string{silo}})
		case c != nil && c.Value == "newcomer":
			json.NewEncoder(rw).Encode(object{"id": c.Value, "role": "member", "ownerUrls": []string{silo}})
		default:
			io.WriteString(rw, "null")
		}
	}))
	w.silo = silo
	at, _ := url.Parse(auth.URL)
	app := httptest.NewServer((&App{hub: newHub(), auth: at, key: "key", pins: map[string]*plexPin{}}).routes())
	w.base = app.URL
	t.Cleanup(func() { app.Close(); auth.Close(); redirect.Close(); thief.Close() })
	return w
}

// call sends a request as who ("" for a guest), checks the status, and checks that no token gets out.
func (w *world) call(who string, status int, path string, body any, headers ...string) []byte {
	w.t.Helper()
	method, reader := "GET", io.Reader(nil)
	if body != nil {
		raw, _ := json.Marshal(body)
		method, reader = "POST", bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, w.base+path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if who != "" {
		req.Header.Set("Cookie", "who="+who)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode != status {
		w.t.Errorf("%s %s as %q: %d, expected %d: %.200s", method, path, who, res.StatusCode, status, raw)
	}
	if bytes.Contains(raw, []byte(token)) {
		w.t.Errorf("token leaked by %s", path)
	}
	return raw
}

func (w *world) json(who, path string, body, out any) {
	w.t.Helper()
	if err := json.Unmarshal(w.call(who, 200, path, body), out); err != nil {
		w.t.Fatal(path, err)
	}
}

func TestWhoMayDoWhat(t *testing.T) {
	w := newWorld(t)
	for _, p := range []string{"/api/home", "/api/library?server=P&id=1&kind=movie", "/api/item?server=P&id=7", "/api/search?q=a", "/api/activity", "/api/people", "/api/settings", "/api/prefs", "/api/connections", "/api/connect/plex/x", "/poster?server=J&id=e1"} {
		w.call("", 401, p, nil)
		w.call("stranger", 401, p, nil)
	}
	for _, p := range []string{"/api/play", "/api/room/new", "/api/room/pick"} {
		w.call("", 401, p, object{"server": "P", "id": "7"})
	}
	w.call("", 401, "/api/people", object{"invite": "x"})
	for _, p := range []string{"/api/activity", "/api/people", "/api/settings", "/api/admin"} {
		w.call("member", 403, p, nil)
		w.call("owner", 200, p, nil)
	}
	w.call("member", 403, "/api/people", object{"invite": "x"})
	w.call("", 404, "/internal/people", nil) // the sign-in service's own routes are not reachable
	w.call("", 404, "/internal/session", nil)
	if got := string(w.call("", 200, "/api/auth/x", nil, "X-Client-Ip", "6.6.6.6", "X-Forwarded-For", "6.6.6.6")); !strings.Contains(got, `"ip":"127.0.0.1"`) {
		t.Error("a caller chose its own address for rate limits: ", got)
	}
	w.call("newcomer", 400, "/api/item?server=P&id=7", nil) // someone else's server
	w.call("newcomer", 400, "/api/play", object{"server": "P", "id": "7"})
	w.call("newcomer", 200, "/api/connections", object{"add": object{"type": "plex", "url": "http://127.0.0.1"}})
	if len(w.saved) > 0 {
		t.Error("a server was added without being checked")
	}
	w.call("owner", 400, "/api/settings", object{"address": "https://typo.example"})
	w.call("owner", 200, "/api/settings", object{"address": w.base})
	w.call("", 200, "/", nil)
}

func TestBrowsing(t *testing.T) {
	w := newWorld(t)
	var home struct {
		Libraries []Library
		Rows      []Row
		Errors    []Problem
	}
	w.json("member", "/api/home", nil, &home)
	var rows, failed []string
	for _, r := range home.Rows {
		rows = append(rows, r.ServerName+" "+r.Title)
	}
	for _, e := range home.Errors {
		failed = append(failed, e.Server)
	}
	if want := []string{"P Continue Watching", "E Continue Watching", "P Holiday List", "P New Seasons", "J Recently Added in Anime", "E Recently Added in Anime", "S Recently Added in Anime"}; !slices.Equal(rows, want) {
		t.Errorf("rows: %v", rows)
	}
	if !slices.Equal(failed, []string{"down", "redir"}) || len(home.Libraries) != 4 {
		t.Errorf("failed %v, libraries %v", failed, home.Libraries)
	}
	if got, want := home.Rows[4].Items[0], (Card{ID: "e1", Kind: "episode", Title: "Show", Sub: "Pilot", Code: "S1 E2", Percent: 50, Poster: "s1", Library: "lib1", Server: "J", ServerName: "J"}); got != want {
		t.Errorf("%+v", got)
	}
	if home.Rows[3].Items[0].ID != "3" || home.Rows[2].Items[0].Percent != 25 {
		t.Error("a season must open its show, and progress must show")
	}
	w.mu.Lock()
	delete(w.plex, "/hubs/continueWatching")
	delete(w.plex, "/hubs/promoted")
	w.mu.Unlock()
	w.json("member", "/api/home", nil, &home)
	if home.Rows[1].Title != "Recently Added in Movies" {
		t.Error("older Plex servers must fall back to recently added")
	}
	var item Item
	w.json("member", "/api/item?server=J&id=e1", nil, &item)
	if !item.Audio[0].Default || item.Subs[0] != (Track{ID: "3", Label: "English", Lang: "eng"}) || item.Episodes == nil || item.Resume != 7 || item.Length != 0.00002 {
		t.Errorf("%+v", item)
	}
	var list struct{ Items []Watching }
	w.json("member", "/api/search?q=film", nil, &list)
	if len(list.Items) != 4 {
		t.Error("search found", len(list.Items))
	}
	w.json("member", "/api/search?q=film&server=P", nil, &list)
	if len(list.Items) != 1 || list.Items[0].Server != "P" {
		t.Errorf("a search on one server found %+v", list.Items)
	}
	w.json("owner", "/api/activity", nil, &list)
	if len(list.Items) != 3 || list.Items[0].Percent != 25 || !list.Items[0].Paused || list.Items[2].User != "ann" {
		t.Errorf("%+v", list.Items)
	}
	if string(w.call("member", 200, "/poster?server=J&id=e1", nil)) != "poster" || string(w.call("member", 200, "/poster?server=J&id=e1&size=wide", nil)) != "wide" {
		t.Error("wrong picture")
	}
	for _, bad := range []string{"server=J&id=../x", "server=J&id=a%2Fb", "server=J&id=a%3Fb", "server=X&id=1", "server=J&id="} {
		w.call("member", 400, "/poster?"+bad, nil)
	}
}

type started struct {
	Play, URL string
	HLS       bool
}

func TestPlaying(t *testing.T) {
	w := newWorld(t)
	var p started
	w.json("member", "/api/play", object{"server": "P", "id": "7"}, &p)
	if got := w.call("", 206, p.URL, nil, "Range", "bytes=5-9"); p.HLS || !bytes.Equal(got, video[5:10]) {
		t.Errorf("an mp4 must be sent as is, with seeking: %q", got)
	}
	w.call("", 404, "/play/"+p.Play+"/library/metadata/7", nil)
	w.json("member", "/api/play", object{"server": "P", "id": "7", "quality": 4000}, &p)
	w.call("", 200, p.URL, nil)
	if q := w.seen[len(w.seen)-1].Query(); !p.HLS || q.Get("maxVideoBitrate") != "4000" || q.Get("videoResolution") != "1280x720" {
		t.Errorf("a file above the chosen quality must be converted down: %v", q)
	}

	w.json("member", "/api/play", object{"server": "P", "id": "8", "sub": "12"}, &p)
	w.call("", 200, p.URL+"?path=/library/metadata/999", nil)
	if q := w.seen[len(w.seen)-1].Query(); !p.HLS || q.Get("path") != "/library/metadata/8" || q.Get("subtitles") != "burn" {
		t.Errorf("a guest pointed a play at another title: %v", q)
	}
	w.call("", 200, "/api/ping/"+p.Play, object{})

	w.json("member", "/api/play", object{"server": "J", "id": "e1", "audio": "1", "sub": "3"}, &p)
	root := "/play/" + p.Play
	list := string(w.call("", 200, p.URL, nil))
	if !strings.Contains(list, `URI="`+root+`/videos/e-1/init.mp4"`) || !strings.Contains(list, "\n"+root+"/videos/e-1/abs.m3u8") {
		t.Error("playlist not rewritten: ", list)
	}
	if !bytes.Equal(w.call("", 200, root+"/videos/e-1/hls1/0.ts", nil), video) {
		t.Error("wrong piece")
	}
	for _, bad := range []string{"/Sessions", "/videos/other/master.m3u8", "/videos/e-1/%2e%2e/%2e%2e/Sessions", "/videos/e-1/..%2f..%2fSessions", "/videos/e-1/x%2fy"} {
		w.call("", 404, root+bad, nil)
	}
	w.call("", 200, "/api/stop/"+p.Play, object{})
	w.call("", 404, p.URL, nil)
	w.call("member", 400, "/api/play", object{"server": "J", "id": "../x"})
	w.call("member", 400, "/api/play", object{"server": "J", "id": "e1", "audio": "x"})
}

// How a file reaches the browser decides how fast it starts: as it is, repackaged, or converted.
func TestPlexChoices(t *testing.T) {
	w := newWorld(t)
	modern := []string{"hevc", "hevc-10", "h264-10", "mkv:h264", "ac3"}
	for _, c := range []struct {
		name, id, audio, sub string
		can                  []string
		draw                 bool
		quality              int
		how                  string
		subs                 bool
		profile, burn, put   string // parts of the request to Plex
	}{
		{name: "mkv the browser can open", id: "8", can: modern, how: "original"},
		{name: "mkv it can't", id: "8", how: "copy", profile: "container=mpegts&videoCodec=h264&", burn: "none"},
		{name: "subtitles drawn by the browser", id: "8", sub: "13", can: modern, draw: true, how: "original", subs: true},
		{name: "subtitles it can't draw", id: "8", sub: "13", can: modern, how: "convert", burn: "burn", put: "subtitleStreamID=13"},
		{name: "picture subtitles", id: "8", sub: "12", can: modern, draw: true, how: "convert", burn: "burn", put: "subtitleStreamID=12"},
		{name: "another soundtrack", id: "8", audio: "14", can: modern, how: "copy", profile: "aac,mp3,ac3)", put: "audioStreamID=14"},
		{name: "10-bit HEVC it plays", id: "20", can: modern, how: "copy", profile: "container=mp4&videoCodec=h264,hevc&"},
		{name: "10-bit HEVC it doesn't", id: "20", can: []string{"hevc"}, how: "convert", profile: "videoCodec=h264&"},
		{name: "10-bit anime it plays", id: "21", can: modern, how: "original"},
		{name: "10-bit anime it doesn't", id: "21", can: []string{"mkv:h264"}, how: "convert", profile: "video.bitDepth&value=8"},
		{name: "huge file as it is", id: "22", can: modern, how: "copy", profile: "h264,hevc"},
		{name: "huge file with a limit", id: "22", can: modern, quality: 8000, how: "convert"},
	} {
		w.mu.Lock()
		w.seen = nil
		w.mu.Unlock()
		var p struct {
			started
			How  string
			Subs bool
		}
		w.json("member", "/api/play", object{"server": "P", "id": c.id, "audio": c.audio, "sub": c.sub, "can": c.can, "draw": c.draw, "quality": c.quality}, &p)
		var decision, put string
		for _, u := range w.seen {
			if strings.HasSuffix(u.Path, "/decision") && u.Query().Get("directPlay") == "0" {
				q, _ := url.ParseQuery(u.RawQuery)
				decision = q.Get("X-Plex-Client-Profile-Extra")
				if c.burn != "" && q.Get("subtitles") != c.burn {
					t.Errorf("%s: subtitles=%s", c.name, q.Get("subtitles"))
				}
			}
			if u.Path == "/library/parts/5" {
				put = u.RawQuery
			}
		}
		if p.How != c.how || p.Subs != c.subs || p.HLS != (c.how != "original") || !strings.Contains(decision, c.profile) || put != c.put {
			t.Errorf("%s: %+v, profile %q, remembered %q", c.name, p, decision, put)
		}
	}
}

func TestJellyfinProfile(t *testing.T) {
	jelly, emby := EmbyFamily{Connection{Type: "jellyfin"}}, EmbyFamily{Connection{Type: "emby"}}
	text := func(e EmbyFamily, w Want) string { raw, _ := json.Marshal(e.browserProfile(w)); return string(raw) }
	modern := Want{Can: []string{"hevc", "mkv:h264", "opus"}, Draw: true}
	for _, c := range []struct {
		name, got string
		has, not  string
	}{
		{"modern", text(jelly, modern), `"AudioCodec":"aac,mp3,opus","Container":"mkv","Type":"Video","VideoCodec":"h264"`, `"Format":"ass","Method":"Encode"`},
		{"modern pieces", text(jelly, modern), `"VideoCodec":"h264,hevc"`, `"Container":"ts"`},
		{"emby", text(emby, modern), `"Container":"ts"`, `"Container":"mp4","Context"`},
		{"plain", text(jelly, Want{}), `"Format":"ass","Method":"Encode"`, "hevc,"},
		{"limited", text(jelly, Want{Kbps: 4000}), `"MaxStreamingBitrate":4000000`, "mkv"},
	} {
		if !strings.Contains(c.got, c.has) || strings.Contains(c.got, c.not) {
			t.Errorf("%s: %s", c.name, c.got)
		}
	}
}

func TestSubtitles(t *testing.T) {
	if !canExtract {
		t.Skip("needs ffmpeg")
	}
	w := newWorld(t)
	dir := t.TempDir()
	os.WriteFile(dir+"/s.ass", []byte("[Script Info]\nScriptType: v4.00+\n\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize\nStyle: Sign,My Font,40\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:00.10,0:00:00.90,Sign,,0,0,0,,{\\pos(1,2)}Hello\n"), 0o600)
	os.WriteFile(dir+"/f.ttf", append([]byte("\x00\x01\x00\x00"), "font bytes"...), 0o600)
	os.WriteFile(dir+"/cover.txt", []byte("not a font"), 0o600)
	out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=s=64x64:d=1", "-f", "lavfi", "-i", "sine=d=1", "-i", dir+"/s.ass", "-map", "0", "-map", "1", "-map", "2", "-c:v", "libx264", "-c:a", "aac", "-c:s", "ass",
		"-attach", dir+"/cover.txt", "-metadata:s:t:0", "mimetype=text/plain", "-attach", dir+"/f.ttf", "-metadata:s:t:1", "mimetype=font/ttf", "-metadata:s:t:1", "filename=../../escape.ttf", dir+"/v.mkv").CombinedOutput()
	if err != nil {
		t.Fatal(string(out))
	}
	file, _ := os.ReadFile(dir + "/v.mkv")
	w.mu.Lock()
	w.plex["/library/parts/5/1/file.mkv"] = string(file)
	w.mu.Unlock()
	play := func(sub string) string {
		var p started
		w.json("member", "/api/play", object{"server": "P", "id": "8", "sub": sub, "can": []string{"mkv:h264"}, "draw": true}, &p)
		return "/play/" + p.Play + "/-/"
	}
	inside := play("13")
	if got := string(w.call("", 200, inside+"subs", nil)); !strings.Contains(got, "{\\pos(1,2)}Hello") || !strings.Contains(got, "Style: Sign,My Font") {
		t.Errorf("styling lost: %s", got)
	}
	var fonts []int
	w.json("", inside+"fonts", nil, &fonts)
	if !slices.Equal(fonts, []int{1}) {
		t.Errorf("only real fonts count: %v", fonts)
	}
	if got := w.call("", 200, inside+"font/1", nil); !strings.HasSuffix(string(got), "font bytes") {
		t.Errorf("%q", got)
	}
	for _, bad := range []string{"font/0", "font/9", "font/-1", "font/x"} {
		w.call("", 404, inside+bad, nil)
	}
	if got := string(w.call("", 200, play("15")+"subs", nil)); !strings.Contains(got, "From a file") || !strings.Contains(got, "[Events]") {
		t.Errorf("a plain subtitle file must arrive in the same format: %s", got)
	}
	w.mu.Lock()
	w.plex["/library/parts/5/1/file.mkv"] = "not a video"
	w.mu.Unlock()
	w2 := play("12") // picture subtitles are burned in, so there is nothing to draw
	w.call("", 404, w2+"subs", nil)
}

type seenRoom struct {
	Now, At                                   int64
	Title                                     string
	Started, Playing, Waiting, Everyone, Host bool
	Take, Step                                int
	Pos                                       float64
	Missing                                   []string
	People                                    []struct {
		Name             string
		Host, Ready, You bool
	}
	Next *struct{ Title string }
}

// join opens a member's connection and returns the room as it arrives.
func (w *world) join(room, id, name, host string) (updates chan seenRoom, leave func()) {
	raw, _ := json.Marshal(object{"room": room, "member": id, "name": name, "host": host})
	ctx, leave := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", w.base+"/api/room/events", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 200 {
		w.t.Fatal("join: ", err, res)
	}
	updates = make(chan seenRoom, 100)
	go func() {
		defer res.Body.Close()
		for lines := json.NewDecoder(res.Body); ; {
			var r seenRoom
			if lines.Decode(&r) != nil {
				return
			}
			updates <- r
		}
	}()
	w.t.Cleanup(leave)
	return updates, leave
}

// until waits for the pushed room to look right.
func until(t *testing.T, updates chan seenRoom, what string, ok func(seenRoom) bool) seenRoom {
	t.Helper()
	for late := time.After(5 * time.Second); ; {
		select {
		case r := <-updates:
			if ok(r) {
				return r
			}
		case <-late:
			t.Fatal("never: ", what)
		}
	}
}

func TestRooms(t *testing.T) {
	w := newWorld(t)
	var made struct{ Room, Host string }
	w.json("member", "/api/room/new", object{"server": "J", "id": "e1", "poster": "e1", "title": "Show"}, &made)
	host, _ := w.join(made.Room, "h", "Jake", made.Host)
	ann, annLeaves := w.join(made.Room, "a", " Ann ", "guess")
	act := func(status int, id, do string, more object) seenRoom {
		t.Helper()
		call := object{"room": made.Room, "member": id, "do": do}
		maps.Copy(call, more)
		var r seenRoom
		raw := w.call("", status, "/api/room/act", call)
		json.Unmarshal(raw, &r)
		return r
	}

	// The lobby
	r := until(t, host, "both here", func(r seenRoom) bool { return len(r.People) == 2 })
	if r.Started || !r.Host || !r.People[0].Host || r.People[1].Name != "Ann" || r.People[1].Host {
		t.Errorf("%+v", r)
	}
	act(200, "a", "ready", object{"on": true})
	until(t, host, "Ann ready", func(r seenRoom) bool { return r.People[1].Ready })
	act(400, "a", "start", nil)
	act(400, "a", "everyone", object{"on": false})
	act(400, "x", "play", nil) // not in the room
	w.call("", 400, "/api/room/act", object{"room": made.Room, "member": "a", "do": "seek", "pos": -1})
	if string(w.call("", 200, "/api/room/"+made.Room+"/picture?size=wide", nil)) != "wide" {
		t.Error("guests must see what they are about to watch")
	}

	// Nobody starts until everyone has the video
	act(200, "h", "start", nil)
	r = until(t, ann, "started", func(r seenRoom) bool { return r.Started })
	if !r.Waiting || r.Playing || len(r.Missing) != 2 || r.Take != 1 {
		t.Errorf("%+v", r)
	}
	act(200, "h", "ready", object{"step": r.Step})
	if r = act(200, "a", "ready", object{"step": r.Step - 1}); r.Playing {
		t.Error("ready for an older moment must not count")
	}
	if r = act(200, "a", "ready", object{"step": r.Step}); !r.Playing || r.Waiting || r.At <= r.Now || r.At > r.Now+1000 {
		t.Errorf("must start together, a moment from now: %+v", r)
	}

	// Skipping waits again and keeps playing after; pausing meanwhile is respected
	r = act(200, "a", "seek", object{"pos": 40})
	if !r.Waiting || r.Pos != 40 {
		t.Errorf("%+v", r)
	}
	act(200, "h", "pause", nil)
	act(200, "h", "ready", object{"step": r.Step})
	if r = act(200, "a", "ready", object{"step": r.Step}); r.Playing || r.Waiting || r.Pos != 40 {
		t.Errorf("%+v", r)
	}
	if r = act(200, "a", "play", nil); !r.Playing || r.Pos != 40 {
		t.Errorf("%+v", r)
	}

	// Someone's video runs dry: hold once, not over and over
	r = act(200, "a", "stall", object{"step": r.Step})
	if !r.Waiting {
		t.Error("must wait for whoever is buffering")
	}
	act(200, "h", "ready", object{"step": r.Step})
	r = act(200, "a", "ready", object{"step": r.Step})
	if r = act(200, "a", "stall", object{"step": r.Step}); r.Waiting {
		t.Error("one slow connection must not hold everyone up again")
	}

	// Only the host has the remote
	act(200, "h", "everyone", object{"on": false})
	act(400, "a", "pause", nil)
	if r = act(200, "h", "pause", nil); r.Playing {
		t.Error("the host can always pause")
	}

	// The next title comes after a countdown, unless the host stays
	pick := object{"room": made.Room, "host": made.Host, "server": "P", "id": "7", "title": "Film", "delay": 1}
	w.call("member", 400, "/api/room/pick", object{"room": made.Room, "host": "guess", "server": "P", "id": "7"})
	w.call("", 401, "/api/room/pick", pick)
	w.call("member", 200, "/api/room/pick", pick)
	until(t, ann, "countdown", func(r seenRoom) bool { return r.Next != nil && r.Next.Title == "Film" })
	act(200, "h", "stay", nil)
	w.call("member", 200, "/api/room/pick", pick)
	r = until(t, ann, "next title", func(r seenRoom) bool { return r.Take == 2 })
	if r.Title != "Film" || !r.Waiting || r.Pos != 0 {
		t.Errorf("%+v", r)
	}
	var p started
	w.json("", "/api/room/play", object{"room": made.Room, "server": "J", "id": "e1"}, &p)
	if !strings.Contains(p.URL, "/library/parts/5/") {
		t.Error("a guest must only get the room's own title: ", p.URL)
	}

	// Nobody waits for someone who left
	act(200, "h", "ready", object{"step": r.Step})
	annLeaves()
	until(t, host, "goes on without Ann", func(r seenRoom) bool { return r.Take == 2 && r.Playing })
	w.join(made.Room, "a2", "Ann", "")
	if r = act(200, "h", "", nil); len(r.People) != 2 {
		t.Errorf("someone who comes back must not be there twice: %+v", r.People)
	}
	if r = act(200, "h", "lobby", nil); r.Started {
		t.Error("back to the lobby")
	}

	w.call("", 404, "/api/room/play", object{"room": "guess"})
	w.call("", 404, "/api/room/act", object{"room": "guess", "member": "a"})
	w.call("", 404, "/api/room/events", object{"room": "guess", "member": "a"})
	w.call("", 404, "/api/room/guess/picture", nil)
	w.call("", 400, "/api/room/act", object{"room": made.Room, "member": "h"}, "Content-Type", "text/plain")
}

func TestAddingServers(t *testing.T) {
	w := newWorld(t)
	var tries []string
	fake := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		tries = append(tries, r.URL.Path)
		switch r.URL.Path {
		case "/media/System/Info/Public":
			io.WriteString(rw, `{"ServerName":"Den","Version":"10.11"}`)
		case "/media/Users/AuthenticateByName":
			var d struct{ Username, Pw string }
			json.NewDecoder(r.Body).Decode(&d)
			if d.Username != "ann" || d.Pw != "right" {
				rw.WriteHeader(401)
				return
			}
			io.WriteString(rw, `{"AccessToken":"`+token+`","User":{"Id":"u9","Name":"Ann"}}`)
		default:
			rw.WriteHeader(404)
		}
	}))
	defer fake.Close()
	typed := strings.TrimPrefix(fake.URL, "http://") + "/media/web/index.html"
	add := func(password string) object {
		return object{"type": "jellyfin", "address": typed, "username": "ann", "password": password}
	}
	w.call("owner", 400, "/api/connect", add("wrong"))
	w.call("owner", 200, "/api/connect", add("right"))
	if len(w.saved) != 1 || w.saved[0].URL != fake.URL+"/media" || w.saved[0].Name != "Den" || w.saved[0].UserID != "u9" || w.saved[0].Token != token {
		t.Errorf("%+v", w.saved)
	}
	tries = nil
	if got := string(w.call("newcomer", 400, "/api/connect", add("right"))); !strings.Contains(got, "private network") || len(tries) > 0 {
		t.Errorf("an invited person reached into the home network: %s %v", got, tries)
	}
	for _, bad := range []string{"", "ftp://a", "http://u:p@a", "file:///etc/passwd"} {
		w.call("owner", 400, "/api/connect", object{"type": "emby", "address": bad})
	}
	w.call("owner", 400, "/api/connect", object{"type": "kodi"})
}

func TestPublicAddress(t *testing.T) {
	for ip, want := range map[string]bool{"8.8.8.8": true, "2606:4700::1": true, "127.0.0.1": false, "10.1.1.1": false, "192.168.1.1": false, "169.254.169.254": false,
		"100.100.1.1": false, "::1": false, "fd00::1": false, "fe80::1": false, "0.0.0.0": false} {
		if publicAddress(netip.MustParseAddr(ip)) != want {
			t.Error(ip)
		}
	}
}

func TestPlexSignIn(t *testing.T) {
	w := newWorld(t)
	approved := false
	server := func(id string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Plex-Token") != "" {
				t.Error("a token went to a server before it proved who it is")
			}
			io.WriteString(rw, `{"MediaContainer":{"machineIdentifier":"`+id+`"}}`)
		}))
	}
	relay, direct, imposter := server("m1"), server("m1"), server("other")
	plex := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v2/pins":
			io.WriteString(rw, `{"id":5,"code":"abc"}`)
		case r.URL.Path == "/api/v2/pins/5" && !approved:
			io.WriteString(rw, `{"authToken":null}`)
		case r.URL.Path == "/api/v2/pins/5":
			io.WriteString(rw, `{"authToken":"account-token"}`)
		case r.Header.Get("X-Plex-Token") == "account-token":
			fmt.Fprintf(rw, `[{"name":"Phone","provides":"client","clientIdentifier":"p","accessToken":"x"},{"name":"Den","provides":"server","owned":true,"clientIdentifier":"m1","accessToken":%q,
"connections":[{"uri":%q,"local":true},{"uri":"http://127.0.0.1:9","local":true},{"uri":%q,"relay":true},{"uri":%q}]}]`, token, imposter.URL, relay.URL, direct.URL)
		default:
			rw.WriteHeader(401)
		}
	}))
	old1, old2 := plexTV, plexClients
	plexTV, plexClients = plex.URL, plex.URL
	t.Cleanup(func() {
		plexTV, plexClients = old1, old2
		for _, s := range []*httptest.Server{relay, direct, imposter, plex} {
			s.Close()
		}
	})
	var pin struct{ Key, Code string }
	w.json("owner", "/api/connect/plex", object{}, &pin)
	var state struct {
		Approved bool
		Servers  []struct{ ID, Name string }
	}
	w.json("owner", "/api/connect/plex/"+pin.Key, nil, &state)
	if state.Approved || pin.Code != "abc" {
		t.Error("approved too early")
	}
	approved = true
	w.call("member", 404, "/api/connect/plex/"+pin.Key, nil) // someone else's approval
	w.json("owner", "/api/connect/plex/"+pin.Key, nil, &state)
	if !state.Approved || len(state.Servers) != 1 || state.Servers[0].Name != "Den" {
		t.Errorf("%+v", state)
	}
	w.call("owner", 400, "/api/connect", object{"type": "plex", "key": pin.Key, "servers": []string{}})
	var answer struct{ Failed map[string]string }
	w.json("owner", "/api/connect", object{"type": "plex", "key": pin.Key, "servers": []string{"p", "m1"}}, &answer)
	if len(answer.Failed) != 1 || answer.Failed["p"] == "" {
		t.Errorf("one server failing must not stop the others: %+v", answer)
	}
	if len(w.saved) != 1 || w.saved[0].URL != direct.URL || w.saved[0].Token != token {
		t.Errorf("must pick the direct address that proved itself: %+v", w.saved)
	}
	w.call("owner", 200, "/api/connect", object{"type": "plex", "key": pin.Key, "servers": []string{"m1"}})
	w.call("owner", 404, "/api/connect/plex/"+pin.Key, nil) // used up once everything worked
}

// A slow relay still counts, and a server that can't be reached says why.
func TestPlexReach(t *testing.T) {
	old := answerTime
	answerTime = 900 * time.Millisecond
	t.Cleanup(func() { answerTime = old })
	auth := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { io.WriteString(rw, `{"data":{}}`) }))
	t.Cleanup(auth.Close)
	auther, _ := url.Parse(auth.URL)
	app := &App{auth: auther}
	server := func(id string, wait time.Duration, status int) string {
		s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			time.Sleep(wait)
			rw.WriteHeader(status)
			io.WriteString(rw, `{"MediaContainer":{"machineIdentifier":"`+id+`"}}`)
		}))
		t.Cleanup(s.Close)
		return s.URL
	}
	const closed = "http://127.0.0.1:9"
	at := func(uri, kind string) string {
		return fmt.Sprintf(`{"uri":%q,"local":%t,"relay":%t}`, uri, kind == "local", kind == "relay")
	}
	for _, c := range []struct {
		connections, presence, want string
	}{
		{at(closed, "") + "," + at(server("m1", 500*time.Millisecond, 200), "relay"), "true", ""},
		{at(server("m1", 5*time.Second, 200), "") + "," + at(server("m1", 0, 200), ""), "true", ""}, // doesn't wait for the silent one
		{at(closed, ""), "false", "offline"},
		{at(closed, "local"), "true", "own home network"},
		{at(closed, ""), "true", "refused"},
		{at(server("m1", 0, 403), ""), "true", "HTTP 403"},
		{at(server("other", 0, 200), ""), "true", "something else"},
		{at(server("m1", 1200*time.Millisecond, 200), ""), "true", "in time"},
	} {
		var servers []plexServer
		began := time.Now()
		if err := json.Unmarshal([]byte(`[{"name":"Den","owned":true,"clientIdentifier":"m1","accessToken":"x","presence":`+c.presence+`,"connections":[`+c.connections+`]}]`), &servers); err != nil {
			t.Fatal(err)
		}
		err := app.addPlexServer(t.Context(), &User{ID: "u", Role: "owner"}, &plexPin{client: "c"}, servers, "m1")
		if got := fmt.Sprint(err); (c.want == "") != (err == nil) || !strings.Contains(got, c.want) && err != nil || strings.Contains(got, "127.0.0.1") {
			t.Errorf("wanted %q, got %v", c.want, err)
		}
		if took := time.Since(began); err == nil && took > 850*time.Millisecond {
			t.Errorf("took %v for %s", took, c.connections)
		}
	}
}

func TestOwnDomains(t *testing.T) {
	got := ownDomains([]plexAddress{
		{URI: "https://plex.example.com:32400"}, {URI: "http://plex.example.com:80"}, {URI: "https://media.example.com:8443/plex/"}, {URI: "https://done.example.com"},
		{URI: "https://203-0-113-5.abc.plex.direct:32400"}, {URI: "http://203.0.113.5:32400"}, {URI: "http://[2001:db8::1]:32400"}, {URI: "http://tower:32400", Local: true}, {URI: "https://relay.example.com:8443", Relay: true}})
	want := []plexAddress{{URI: "https://plex.example.com"}, {URI: "https://media.example.com/plex"}}
	if !slices.Equal(got, want) {
		t.Errorf("got %v", got)
	}
}

// Video goes straight from the media server only to the person whose sign-in it is.
func TestDirect(t *testing.T) {
	w := newWorld(t)
	at := w.fake(plexRoutes(), "X-Plex-Token")
	c := Connection{Type: "plex", URL: at, Token: token, Trusted: true, Own: true}
	h := newHub()
	link := func(c Connection, kbps int) string {
		_, play, err := h.StartPlay(t.Context(), adapterFor(c), Want{ID: "7", Kbps: kbps})
		if err != nil {
			t.Fatal(err)
		}
		return play.direct(t.Context())
	}
	if got := link(c, 0); got != "" {
		t.Error("a server on a private network must go through Binjy: ", got)
	}
	alsoPublic = strings.TrimPrefix(at, "http://")
	defer func() { alsoPublic = "" }()
	for _, kbps := range []int{0, 4000} { // the file itself, and a converted one
		got := link(c, kbps)
		res, err := http.Get(strings.Replace(got, "X-Plex-Token=", "ignored=", 1))
		if err != nil || res.StatusCode != 401 {
			t.Error("the fake server must want its header: ", got)
		}
		u, _ := url.Parse(got)
		if !strings.HasPrefix(got, at+"/") || u.Query().Get("X-Plex-Token") != token || u.Query().Get("X-Plex-Client-Identifier") == "" || kbps > 0 && u.Query().Get("path") != "/library/metadata/7" {
			t.Error("not a complete address: ", got)
		}
	}
	shared := c
	shared.Own = false
	if got := link(shared, 0); got != "" {
		t.Error("a shared server's sign-in must stay here: ", got)
	}

	made := h.NewRoom(roomTitle{on: adapterFor(c), id: "7"}).(object)
	friend := c
	friend.Token = "friend-" + token
	answer, err := h.JoinPlay(t.Context(), made["room"].(string), Want{}, sources{adapterFor(friend)})
	if err != nil {
		t.Fatal(err)
	}
	if u, _ := url.Parse(fmt.Sprint(answer.(object)["direct"])); u.Query().Get("X-Plex-Token") != friend.Token {
		t.Error("a friend with their own sign-in goes straight to the server, with that sign-in: ", u)
	}
	answer, err = h.JoinPlay(t.Context(), made["room"].(string), Want{}, sources{adapterFor(shared)})
	if raw, _ := json.Marshal(answer); err != nil || strings.Contains(string(raw), token) || strings.Contains(string(raw), "direct") {
		t.Errorf("a room guest got the host's sign-in: %s %v", raw, err)
	}

	named := func(kind, body string) Adapter {
		s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { io.WriteString(rw, body) }))
		t.Cleanup(s.Close)
		return adapterFor(Connection{Type: kind, URL: s.URL, Trusted: true, Own: true})
	}
	plex, jelly := `{"MediaContainer":{"machineIdentifier":"one"}}`, `{"Id":"one"}`
	other, here, box := named("plex", `{"MediaContainer":{"machineIdentifier":"two"}}`), named("plex", plex), named("jellyfin", jelly)
	all := sources{other, box, here}
	if all.same(t.Context(), named("plex", plex).Conn()) != here || all.same(t.Context(), named("jellyfin", jelly).Conn()) != box {
		t.Error("the same server at another address")
	}
	if all.same(t.Context(), named("plex", "{}").Conn()) != nil || all.same(t.Context(), named("emby", jelly).Conn()) != nil {
		t.Error("not the same server")
	}
	for _, kind := range []string{"jellyfin", "silo", "emby"} {
		if q := adapterFor(Connection{Type: kind, Token: token}).Pass("d"); q.Get("api_key") != token || (q.Get("ApiKey") == token) == (kind == "emby") {
			t.Error(kind, q)
		}
	}
}

func TestRemember(t *testing.T) {
	var said []string
	s := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		q := r.URL.Query()
		said = append(said, r.URL.Path+" "+q.Get("ratingKey")+q.Get("state")+q.Get("time")+"/"+q.Get("duration")+string(body))
	}))
	defer s.Close()
	for kind, want := range map[string][]string{
		"plex": {"/:/timeline 7playing1500/60000", "/:/timeline 7paused2000/60000", "/:/timeline 7stopped3000/60000"},
		"jellyfin": {`/Sessions/Playing /{"CanSeek":true,"IsPaused":false,"ItemId":"7","PlaySessionId":"","PositionTicks":15000000}`,
			`/Sessions/Playing/Progress /{"CanSeek":true,"IsPaused":true,"ItemId":"7","PlaySessionId":"","PositionTicks":20000000}`,
			`/Sessions/Playing/Stopped /{"CanSeek":true,"IsPaused":false,"ItemId":"7","PlaySessionId":"","PositionTicks":30000000}`}} {
		on := adapterFor(Connection{Type: kind, URL: s.URL, Token: token, Trusted: true})
		watch := func(p *Play) []string {
			said = nil
			p.remember(t.Context(), Place{1.5, 60, false}, false)
			p.remember(t.Context(), Place{2, 60, true}, false)
			p.remember(t.Context(), Place{3, 60, false}, true)
			p.remember(t.Context(), Place{4, 60, false}, false) // late
			return said
		}
		if got := watch(&Play{on: on, item: "7", mine: true}); !slices.Equal(got, want) {
			t.Errorf("%s: %q", kind, got)
		}
		if got := watch(&Play{on: on, item: "7"}); len(got) > 0 {
			t.Error("someone else's sign-in must not remember what a guest watched: ", got)
		}
		said = nil
		(&Play{on: on, item: "7", mine: true}).remember(t.Context(), Place{0, 60, false}, true)
		if len(said) > 0 {
			t.Error("a title nobody started must not lose its place: ", said)
		}
	}
}

func TestSound(t *testing.T) {
	all := []string{"mkv:h264", "engine"}
	h := newHub()
	w := newWorld(t)
	plex := adapterFor(Connection{Type: "plex", URL: w.fake(plexRoutes(), "X-Plex-Token"), Token: token, Trusted: true})
	for _, c := range []struct {
		id, audio string
		can       []string
		want      *Sound
	}{
		{"8", "", all, nil}, {"8", "11", all, nil}, {"8", "14", all, &Sound{1, "ac3"}}, // the second soundtrack needs the engine
		{"8", "", []string{"engine"}, &Sound{0, "aac"}},                // so does a container the browser can't open
		{"8", "14", []string{"mkv:h264"}, nil}, {"20", "14", all, nil}, // an old page, and a picture the browser can't show
	} {
		_, play, err := h.StartPlay(t.Context(), plex, Want{ID: c.id, Audio: c.audio, Can: c.can})
		if err != nil {
			t.Fatal(err)
		}
		if got := play.Sound; (got == nil) != (c.want == nil) || got != nil && *got != *c.want || got != nil && play.HLS {
			t.Errorf("plex %+v: %+v", c, got)
		}
	}
	for _, c := range []struct {
		source string
		can    []string
		audio  string
		want   *Sound
	}{
		{`{"Container":"mkv","MediaStreams":[{"Type":"Video","Codec":"h264"},{"Type":"Audio","Index":1,"Codec":"AC3"}]}`, all, "", &Sound{0, "ac3"}},
		{`{"Container":"mkv","DefaultAudioStreamIndex":2,"MediaStreams":[{"Type":"Audio","Index":1,"Codec":"aac"},{"Type":"Audio","Index":2,"Codec":"aac"}]}`, all, "", &Sound{1, "aac"}},
		{`{"Container":"mkv","MediaStreams":[{"Type":"Audio","Index":1,"Codec":"aac"},{"Type":"Audio","Index":2,"Codec":"dts"}]}`, all, "2", &Sound{1, "dts"}},
		{`{"Container":"mov,mp4,m4a","MediaStreams":[{"Type":"Audio","Index":1,"Codec":"aac"}]}`, all, "", nil},
		{`{"Container":"mkv","MediaStreams":[{"Type":"Audio","Index":1,"Codec":"ac3"}]}`, []string{"mkv:h264", "ac3"}, "", nil},
		{`{"Container":"avi","MediaStreams":[{"Type":"Audio","Index":1,"Codec":"ac3"}]}`, all, "", nil},
	} {
		var s embySource
		json.Unmarshal([]byte(c.source), &s)
		if got := s.sound(Want{Can: c.can, Audio: c.audio}); (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
			t.Errorf("%s: %+v", c.source, got)
		}
	}
}

func TestExpired(t *testing.T) {
	gone := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(401) }))
	defer gone.Close()
	on := func(own bool) Adapter {
		return adapterFor(Connection{ID: "x", Type: "plex", Name: "Den", URL: gone.URL, Token: token, Trusted: true, Own: own})
	}
	for own, want := range map[bool]string{true: "plex", false: ""} { // nobody can renew a sign-in that was shared with them
		if got := (sources{on(own)}).Home(t.Context()).(object)["errors"].([]Problem); len(got) != 1 || got[0].Expired != want {
			t.Errorf("own %v: %+v", own, got)
		}
	}
}

// A person's screens see and steer each other, and nobody else's.
func TestDevices(t *testing.T) {
	w := newWorld(t)
	type news struct {
		Devices []struct {
			ID, Name string
			State    *struct{ Title string }
		}
		Orders   []struct{ Do string }
		Replaced bool
	}
	join := func(who, id string) (chan news, func()) {
		ctx, stop := context.WithCancel(t.Context())
		req, _ := http.NewRequestWithContext(ctx, "POST", w.base+"/api/devices/events", strings.NewReader(`{"id":"`+id+`","name":"`+id+`","kind":"tv"}`))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: "who", Value: who})
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != 200 {
			t.Fatal(err, res)
		}
		got := make(chan news, 50)
		go func() {
			defer close(got)
			defer res.Body.Close()
			for lines := json.NewDecoder(res.Body); ; {
				var n news
				if lines.Decode(&n) != nil {
					return
				}
				got <- n
			}
		}()
		return got, stop
	}
	until := func(what string, from chan news, ok func(news) bool) {
		t.Helper()
		for late := time.After(3 * time.Second); ; {
			select {
			case n, open := <-from:
				if ok(n) {
					return
				}
				if !open {
					t.Fatal("hung up before: ", what)
				}
			case <-late:
				t.Fatal("never came: ", what)
			}
		}
	}
	phone, _ := join("owner", "phone")
	tv, _ := join("owner", "tv")
	stranger, _ := join("member", "stranger")
	until("both screens", phone, func(n news) bool { return len(n.Devices) == 2 })
	w.call("owner", 200, "/api/devices/state", object{"id": "tv", "state": object{"title": "Film"}})
	until("what plays", phone, func(n news) bool {
		return slices.ContainsFunc(n.Devices, func(d struct {
			ID, Name string
			State    *struct{ Title string }
		}) bool {
			return d.State != nil && d.State.Title == "Film"
		})
	})
	w.call("owner", 200, "/api/devices/do", object{"to": []string{"tv"}, "order": object{"do": "pause"}})
	until("the order", tv, func(n news) bool { return len(n.Orders) == 1 && n.Orders[0].Do == "pause" })
	w.call("member", 400, "/api/devices/do", object{"to": []string{"tv", "phone"}, "order": object{"do": "stop"}}) // someone else's
	w.call("member", 404, "/api/devices/state", object{"id": "tv", "state": nil})
	w.call("", 401, "/api/devices/do", object{"to": []string{"tv"}, "order": object{}})
	w.call("member", 200, "/api/devices/state", object{"id": "stranger", "state": nil})
	until("only their own", stranger, func(n news) bool {
		if len(n.Devices) != 1 {
			t.Error("saw someone else's screens: ", n.Devices)
		}
		return true
	})
	again, _ := join("owner", "tv") // a second tab
	until("the first tab to give up", tv, func(n news) bool { return n.Replaced })
	until("two screens still", again, func(n news) bool { return len(n.Devices) == 2 })
}

// The Windows app's own player gets the untouched file, and hears which tracks inside it to take.
func TestEverything(t *testing.T) {
	w := newWorld(t)
	w.plex["/library/metadata/7"] = plexBox("Metadata", plexVideo("7", "avi", "vc1", 10, 90000)) // nothing a browser could play
	p := &Plex{Connection{Type: "plex", URL: w.fake(w.plex, "X-Plex-Token"), Token: token, Trusted: true}}
	for _, c := range []struct {
		audio, sub string
		want       Pick
		file       string
	}{{"", "", Pick{1, 0}, ""}, {"14", "13", Pick{2, 2}, ""}, {"14", "12", Pick{2, 1}, ""}, {"", "15", Pick{1, 0}, "/library/streams/15"}} {
		play, err := p.Play(t.Context(), Want{ID: "7", Audio: c.audio, Sub: c.sub, Can: []string{"everything"}, Draw: true})
		if err != nil || play.How != "original" || play.HLS || play.Pick == nil || *play.Pick != c.want {
			t.Fatalf("%+v: %v, %+v", c, err, play)
		}
		if (play.Subs != nil) != (c.file != "") || c.file != "" && !strings.HasSuffix(play.Subs.URL, c.file) {
			t.Errorf("%+v: subtitles from %+v", c, play.Subs)
		}
	}
	// Android's leaves styled subtitles to the page. The picture ones and those in files of their own are fine.
	for sub, own := range map[string]bool{"": true, "12": true, "13": false, "15": true} {
		play, err := p.Play(t.Context(), Want{ID: "7", Sub: sub, Can: []string{"everything", "simple subtitles"}, Draw: true})
		if err != nil || (play.Pick != nil) != own {
			t.Errorf("subtitles %q on Android: %v, %+v", sub, err, play)
		}
	}
	w.refuse = true
	if play, err := p.Play(t.Context(), Want{ID: "7", Can: []string{"everything"}}); err != nil || play.How != "convert" || play.Why != "Not enough bandwidth" {
		t.Errorf("a refused original: %v, %+v", err, play)
	}
	var s embySource
	json.Unmarshal([]byte(`{"DefaultAudioStreamIndex":3,"MediaStreams":[{"Type":"Subtitle","Index":0,"IsExternal":true},{"Type":"Video","Index":1},{"Type":"Audio","Index":2},{"Type":"Audio","Index":3},{"Type":"Subtitle","Index":4},{"Type":"Subtitle","Index":5}]}`), &s)
	for want, got := range map[Pick]*Pick{{2, 0}: s.pick(Want{}), {1, 2}: s.pick(Want{Audio: "2", Sub: "5"}), {2, 1}: s.pick(Want{Sub: "4"}), {1, 0}: s.pick(Want{Audio: "2", Sub: "0"})} {
		if *got != want {
			t.Errorf("wanted %+v, got %+v", want, *got)
		}
	}
}

func TestScreens(t *testing.T) {
	for agent, want := range map[string][2]string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/144.0.0.0 Safari/537.36 BinjyDesktop/0.4.0":    {"Windows", "Windows app"},
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/144.0.0.0 Safari/537.36":                       {"Chrome", "Website"},
		"Mozilla/5.0 (Linux; Android 16; SM-S938U) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/144.0.0.0 Mobile Safari/537.36 BinjyApp/0.4.0": {"Chrome", "Android app"},
		"Mozilla/5.0 (Linux; Android 14; TV) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/144.0.0.0 Safari/537.36 BinjyApp/0.4.0 TV":           {"Chrome", "Android TV app"},
	} {
		r := httptest.NewRequest("POST", "/api/play", nil)
		r.Header.Set("User-Agent", agent)
		h := (&Plex{}).Headers("ABC." + screenOf(r))
		if got := [2]string{h.Get("X-Plex-Platform"), h.Get("X-Plex-Device-Name")}; got != want {
			t.Errorf("%s: %v", agent, got)
		}
	}
}

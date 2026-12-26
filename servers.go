package main

// Adapters that give Plex, Jellyfin, Emby and Silo one shape.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const convertKbps = 20000 // for video the server has to convert when no limit was chosen; as much as Plex itself gives 1080p

// Want is what one viewer asks for, and what their browser can do.
type Want struct {
	ID, Audio, Sub, Device string
	Kbps                   int      // 0 for the original, whatever its size
	Can                    []string // formats the browser said it plays, on top of H.264 with AAC or MP3 in MP4
	Draw                   bool     // the browser draws text subtitles itself
	On                     string   // which of Binjy's apps asks: a key of screens
}

// screens is what a media server's own dashboard calls each of Binjy's apps.
var screens = map[string]string{"windows": "Windows app", "mac": "Mac app", "linux": "Linux app", "android": "Android app", "tv": "Android TV app", "web": "Website"}

// screenOf tells them apart by what they call themselves.
func screenOf(r *http.Request) string {
	agent := r.UserAgent()
	has := func(s string) bool { return strings.Contains(agent, s) }
	switch {
	case has(" BinjyDesktop/") && has("Windows"):
		return "windows"
	case has(" BinjyDesktop/") && has("Mac OS X"):
		return "mac"
	case has(" BinjyDesktop/"):
		return "linux"
	case has(" BinjyApp/") && strings.HasSuffix(agent, " TV"):
		return "tv"
	case has(" BinjyApp/"):
		return "android"
	}
	return "web"
}

// screenName is the same for a play, which carries it behind its device id.
func screenName(device string) (on, name string) {
	_, on, _ = strings.Cut(device, ".")
	return on, cmp.Or(screens[on], screens["web"])
}

func (w Want) can(format string) bool { return slices.Contains(w.Can, format) }

// plain says whether these subtitles are too much for the app's own player: Android's leaves out most of what styled ones ask for.
func (w Want) plain(codec string) bool {
	return w.can("simple subtitles") && (codec == "ass" || codec == "ssa")
}

// page is the same wish for the page's own player.
func (w Want) page() Want {
	w.Can = slices.DeleteFunc(slices.Clone(w.Can), func(f string) bool { return f == "everything" })
	return w
}

// among keeps the formats this browser can play.
func (w Want) among(always string, formats ...string) string {
	for _, f := range formats {
		if w.can(f) {
			always += "," + f
		}
	}
	return always
}

// Subtitles says where to find a text track for the browser to draw.
type Subtitles struct {
	URL    string
	Stream int      // which stream of a whole video file, or -1 for a file that is only subtitles
	Styled bool     // already in the ASS format, so its styling is kept as is
	Fonts  []string // where the server offers the file's fonts; a whole video file brings its own
}

// Connection is one person's sign-in to one media server.
type Connection struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Name   string `json:"name"`
	URL    string `json:"url"`
	Token  string `json:"token"`
	UserID string `json:"userId"` // the person's id on a Jellyfin, Emby or Silo server
	// Trusted connections may point into the home network: the owner added them, or uses the same address.
	Trusted bool `json:"trusted"`
	// Own connections are this person's sign-in, so their own browser may use it. Shared ones are somebody else's.
	Own bool `json:"own"`
}

func (c *Connection) Conn() *Connection { return c }

type Card struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Title      string `json:"title"`
	Sub        string `json:"sub"`
	Code       string `json:"code"`
	Percent    int    `json:"percent"`
	Poster     string `json:"poster"`
	Library    string `json:"library,omitempty"` // known for the rows about one library
	Server     string `json:"server"`
	ServerName string `json:"serverName"`
}

type Library struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Kind       string `json:"kind"`
	Server     string `json:"server"`
	ServerName string `json:"serverName"`
}

type Row struct {
	Title      string `json:"title"`
	ServerName string `json:"serverName"`
	Items      []Card `json:"items"`
}

type Track struct {
	Lang    string `json:"lang"`
	ID      string `json:"id"`
	Label   string `json:"label"`
	Default bool   `json:"default"`
}

type Episode struct {
	ID      string `json:"id"`
	Season  *int   `json:"season"`
	Episode *int   `json:"episode"`
	Title   string `json:"title"`
}

type Item struct {
	Card
	Overview string    `json:"overview"`
	Resume   float64   `json:"resume"`
	Length   float64   `json:"length"`
	Rated    string    `json:"rated"`
	Episodes []Episode `json:"episodes"`
	Audio    []Track   `json:"audio"`
	Subs     []Track   `json:"subs"`
	Year     int       `json:"year"`
	Chapters []Chapter `json:"chapters"`
	Marks    []Mark    `json:"marks"`
}

type Chapter struct {
	Title string  `json:"title"`
	At    float64 `json:"at"`
}

// Mark is a part people like to skip: "intro" or "credits".
type Mark struct {
	Kind string  `json:"kind"`
	From float64 `json:"from"`
	To   float64 `json:"to"`
}

type Watching struct {
	Card
	User   string `json:"user"`
	Device string `json:"device"`
	Paused bool   `json:"paused"`
}

// Sound is a soundtrack inside a file: which one, counting from 0, and its format.
type Sound struct {
	Track int    `json:"track"`
	Codec string `json:"codec"`
}

// Pick says which tracks inside the file a player of its own should take, counting from 1 within each kind. 0 is none.
type Pick struct {
	Audio int `json:"audio"`
	Sub   int `json:"sub"`
}

// opens says whether the page's own engine can play this file as it is, so nothing has to be converted.
func (w Want) opens(container, audio string) bool {
	return w.can("engine") && slices.ContainsFunc(strings.Split(container, ","), func(c string) bool { return slices.Contains(engineFiles, c) }) && slices.Contains(engineSounds, audio)
}

var (
	engineFiles  = []string{"mkv", "matroska", "webm", "mp4", "m4v", "mov"}
	engineSounds = []string{"aac", "mp3", "ac3", "eac3", "dts", "dca", "truehd", "flac", "opus"}
)

// Play is one viewer's stream. Entry is the only address whose query is allowed;
// Prefix is the only folder below which further pieces may be fetched.
type Play struct {
	Entry, Prefix, Session, Device string
	HLS                            bool
	How                            string // "original", "copy" (video untouched, repackaged) or "convert"
	Subs                           *Subtitles
	Why                            string // the server's own reason for not giving the original
	Pick                           *Pick  // set for a player that opens everything itself
	Sound                          *Sound // set when the page has to open the file itself, with its own engine
	on                             Adapter
	used                           time.Time

	item       string
	mine       bool // the viewer's own sign-in, so the server may remember where they stopped
	telling    sync.Mutex
	told, done bool // whether the server knows it started, and that it stopped
}

// Place is where a viewer is, in seconds.
type Place struct {
	At, Length float64
	Paused     bool
}

// remember tells the media server where its own person is, for Continue Watching and for what they have seen.
func (p *Play) remember(ctx context.Context, at Place, stopped bool) error {
	p.telling.Lock() // so a late report never follows the last one
	defer p.telling.Unlock()
	if !p.mine || p.done || at.At < 0 || at.Length <= 0 || stopped && !p.told {
		return nil
	}
	state := "progress"
	if stopped {
		state = "stop"
	} else if !p.told {
		state = "start"
	}
	p.told, p.done = true, stopped
	return p.on.Remember(ctx, p, at, state)
}

type RowJob func(context.Context) ([]Row, error)

type Adapter interface {
	Conn() *Connection
	Headers(device string) http.Header
	Libraries(context.Context) ([]Library, error)
	Rows([]Library) []RowJob
	Items(ctx context.Context, library, kind string, start, size int) ([]Card, error)
	Search(context.Context, string) ([]Card, error)
	Item(context.Context, string) (*Item, error)
	// Picture sizes: "" is a poster, "wide" fills the screen, "card" is a small wide one, "still" is an episode's own picture, "logo" the title as artwork.
	Picture(id, size string) string
	Play(ctx context.Context, w Want) (*Play, error)
	// Pass signs a request in through its address, for a browser that goes to the server itself.
	Pass(device string) url.Values
	// Remember takes "start", "progress" or "stop".
	Remember(ctx context.Context, play *Play, at Place, state string) error
	Ping(context.Context, *Play) error
	Stop(context.Context, *Play) error
	Playing(context.Context) ([]Watching, error)
}

func adapterFor(c Connection) Adapter {
	if c.Type == "plex" {
		return &Plex{c}
	}
	return &EmbyFamily{c}
}

func isHTTP(u string) bool {
	return strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")
}

// ---------- requests

// statusError is a media server's refusal. userError is safe to show as written.
type statusError int

func (e statusError) Error() string { return fmt.Sprintf("HTTP %d", int(e)) }

type userError string

func (e userError) Error() string { return string(e) }

func newClient(dialer *net.Dialer) *http.Client {
	return &http.Client{
		Transport: &http.Transport{DialContext: dialer.DialContext, ResponseHeaderTimeout: 60 * time.Second, MaxIdleConnsPerHost: 32, IdleConnTimeout: 90 * time.Second},
		// Redirects are never followed: the server token would go along to wherever they point.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

var (
	anywhere = newClient(&net.Dialer{Timeout: 10 * time.Second})
	// outside is for servers that invited people add. Without it, a made-up "server" could make Binjy
	// read pages from the owner's home network.
	outside = newClient(&net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		ip, err := netip.ParseAddrPort(address)
		if err != nil || !publicAddress(ip.Addr().Unmap()) {
			return userError("That address is on a private network. Only the owner can add it first")
		}
		return nil
	}})
	carrierNAT = netip.MustParsePrefix("100.64.0.0/10") // also Tailscale
)

func publicAddress(ip netip.Addr) bool {
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !carrierNAT.Contains(ip)
}

func (c *Connection) client() *http.Client {
	if c.Trusted {
		return anywhere
	}
	return outside
}

// serverID is what the media server calls itself, whatever address it is reached at, or "".
func (c *Connection) serverID(ctx context.Context) string {
	var info struct {
		ID             string `json:"Id"`
		MediaContainer struct{ MachineIdentifier string }
	}
	path := "/System/Info/Public"
	if c.Type == "plex" {
		path = "/identity"
	}
	if fetch(ctx, c.client(), "GET", c.URL+path, nil, nil, &info) != nil {
		return ""
	}
	return info.ID + info.MediaContainer.MachineIdentifier
}

func send(ctx context.Context, client *http.Client, method, address string, h http.Header, body any) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, address, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Binjy") // Go's own name is often turned away as a bot
	for k, v := range h {
		req.Header[k] = v
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// fetch reads a JSON answer into out, which may be nil.
func fetch(ctx context.Context, client *http.Client, method, address string, h http.Header, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	res, err := send(ctx, client, method, address, h, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return statusError(res.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// explain never returns an address, because those can hold a token.
func explain(err error) string {
	var status statusError
	var user userError
	var syntax *json.SyntaxError
	var kind *json.UnmarshalTypeError
	switch {
	case errors.As(err, &user):
		return string(user)
	case errors.As(err, &status):
		switch status {
		case 401:
			return "It no longer accepts this sign-in. Connect it again under Settings"
		case 403:
			return "This sign-in isn't allowed to do that"
		case 404:
			return "Not found on the server"
		}
		return fmt.Sprintf("The server answered HTTP %d", int(status))
	case errors.As(err, &syntax), errors.As(err, &kind), errors.Is(err, io.EOF):
		return "Unexpected answer from the server"
	}
	return "Couldn't reach the server"
}

// ---------- shared pieces

func percent(position, duration float64) int {
	if position <= 0 || duration <= 0 {
		return 0
	}
	return int(math.Min(100, math.Round(100*position/duration)))
}

func newCard(id, kind, title, sub, poster string) Card {
	if title == "" {
		title = "Unknown"
	}
	if poster == "" {
		poster = id
	}
	return Card{ID: id, Kind: kind, Title: title, Sub: sub, Poster: poster}
}

func episodeCode(season, episode *int) string {
	if season == nil || episode == nil {
		return ""
	}
	return fmt.Sprintf("S%d E%d", *season, *episode)
}

func year(y int) string {
	if y == 0 {
		return ""
	}
	return strconv.Itoa(y)
}

// recentRows makes one job per library, so a broken library never hides the others.
func recentRows(libraries []Library, recent func(context.Context, Library) ([]Card, error)) []RowJob {
	jobs := []RowJob{}
	for _, l := range libraries {
		jobs = append(jobs, func(ctx context.Context) ([]Row, error) {
			items, err := recent(ctx, l)
			for i := range items {
				items[i].Library = l.ID
			}
			return []Row{{Title: "Recently Added in " + l.Title, Items: items}}, err
		})
	}
	return jobs
}

// ---------- Plex

type Plex struct{ Connection }

type plexItem struct {
	LibrarySectionID                                                                                      json.Number
	ContentRating                                                                                         string
	Type, RatingKey, Title, ParentRatingKey, ParentTitle, GrandparentTitle, GrandparentRatingKey, Summary string
	Year                                                                                                  int
	ParentIndex, Index                                                                                    *int
	ViewOffset, Duration                                                                                  float64
	Media                                                                                                 []plexMedia
	User                                                                                                  struct{ Title string }
	Player                                                                                                struct{ Product, State string }
	Chapter                                                                                               []struct {
		Tag             string
		StartTimeOffset float64
	}
	Marker []struct {
		Type                           string
		StartTimeOffset, EndTimeOffset float64
	}
}

type plexMedia struct {
	Bitrate                                         int
	Container, VideoCodec, AudioCodec, VideoProfile string
	Part                                            []struct {
		ID     json.Number
		Key    string
		Stream []struct {
			ID                                 json.Number
			LanguageCode                       string
			StreamType, Index                  int
			Codec, Key, Decision               string
			BitDepth, DOVIProfile              int
			DisplayTitle, ExtendedDisplayTitle string
			Selected                           bool
		}
	}
}

type plexContainer struct {
	Directory []struct{ Key, Title, Type string }
	Metadata  []plexItem
	Hub       []struct {
		Title, Type, HubIdentifier string
		Metadata                   []plexItem
	}
	GeneralDecisionCode int
	GeneralDecisionText string
}

func (p *Plex) Headers(device string) http.Header {
	h := http.Header{}
	h.Set("X-Plex-Token", p.Token)
	h.Set("X-Plex-Client-Identifier", device)
	h.Set("X-Plex-Session-Identifier", device) // without it Plex loses track of who reads the file, and stops them after five minutes
	h.Set("X-Plex-Product", "Binjy")
	on, name := screenName(device)
	h.Set("X-Plex-Device-Name", name)
	h.Set("X-Plex-Platform", "Chrome") // Plex converts for what this names, and picks the picture on its dashboard by it
	if on == "windows" {
		h.Set("X-Plex-Platform", "Windows")
	}
	return h
}

func (p *Plex) Pass(device string) url.Values {
	q := url.Values{}
	for name, v := range p.Headers(device) {
		q[name] = v
	}
	return q
}

func (p *Plex) get(ctx context.Context, path, device string, q url.Values) (*plexContainer, error) {
	var out struct{ MediaContainer plexContainer }
	err := fetch(ctx, p.client(), "GET", p.URL+path+"?"+q.Encode(), p.Headers(device), nil, &out)
	return &out.MediaContainer, err
}

func plexCard(m plexItem) Card {
	var c Card
	switch m.Type {
	case "episode":
		c = newCard(m.RatingKey, "episode", m.GrandparentTitle, m.Title, m.GrandparentRatingKey)
		c.Code = episodeCode(m.ParentIndex, m.Index)
	case "season":
		return newCard(m.ParentRatingKey, "show", m.ParentTitle, m.Title, m.RatingKey)
	default:
		c = newCard(m.RatingKey, m.Type, m.Title, year(m.Year), "")
	}
	c.Percent, c.Library = percent(m.ViewOffset, m.Duration), m.LibrarySectionID.String()
	return c
}

func plexCards(ms []plexItem) []Card {
	cards := []Card{}
	for _, m := range ms {
		switch m.Type {
		case "movie", "show", "season", "episode":
			cards = append(cards, plexCard(m))
		}
	}
	return cards
}

func (p *Plex) Libraries(ctx context.Context) ([]Library, error) {
	c, err := p.get(ctx, "/library/sections/all", "binjy", nil)
	if err != nil || len(c.Directory) == 0 { // where it was before Plex documented it
		c, err = p.get(ctx, "/library/sections", "binjy", nil)
	}
	var out []Library
	for _, d := range c.Directory {
		if d.Type == "movie" || d.Type == "show" {
			out = append(out, Library{ID: d.Key, Title: d.Title, Kind: d.Type})
		}
	}
	return out, err
}

func (p *Plex) Rows([]Library) []RowJob {
	return []RowJob{
		func(ctx context.Context) ([]Row, error) { return p.hubs(ctx, "/hubs/continueWatching") },
		func(ctx context.Context) ([]Row, error) {
			rows, err := p.hubs(ctx, "/hubs/promoted")
			if err != nil || len(rows) > 0 {
				return rows, err
			}
			libraries, err := p.Libraries(ctx)
			if err != nil {
				return nil, err
			}
			for _, job := range recentRows(libraries, p.recent) {
				more, err := job(ctx)
				if err != nil {
					return rows, err
				}
				rows = append(rows, more...)
			}
			return rows, nil
		},
	}
}

// hubs reads the rows Plex shows on its own home page, collections included.
func (p *Plex) hubs(ctx context.Context, path string) ([]Row, error) {
	c, err := p.get(ctx, path, "binjy", url.Values{"count": {"20"}})
	if errors.Is(err, statusError(404)) { // older Plex versions
		return nil, nil
	}
	var rows []Row
	for _, h := range c.Hub {
		if path == "/hubs/promoted" && (h.Title == "Continue Watching" || strings.Contains(strings.ToLower(h.HubIdentifier), "continue")) {
			continue // it has a request of its own, and would show twice
		}
		if items := plexCards(h.Metadata); len(items) > 0 {
			rows = append(rows, Row{Title: h.Title, Items: items})
		}
	}
	return rows, err
}

func (p *Plex) section(ctx context.Context, library, kind, sort string, start, size int) ([]Card, error) {
	c, err := p.get(ctx, "/library/sections/"+library+"/all", "binjy", url.Values{"type": {kind}, "sort": {sort},
		"X-Plex-Container-Start": {strconv.Itoa(start)}, "X-Plex-Container-Size": {strconv.Itoa(size)}})
	return plexCards(c.Metadata), err
}

func pickKind(kind, movie, other string) string {
	if kind == "movie" {
		return movie
	}
	return other
}

func (p *Plex) recent(ctx context.Context, l Library) ([]Card, error) {
	return p.section(ctx, l.ID, pickKind(l.Kind, "1", "4"), "addedAt:desc", 0, 20)
}

func (p *Plex) Items(ctx context.Context, library, kind string, start, size int) ([]Card, error) {
	return p.section(ctx, library, pickKind(kind, "1", "2"), "titleSort", start, size)
}

func (p *Plex) Search(ctx context.Context, text string) ([]Card, error) {
	c, err := p.get(ctx, "/hubs/search", "binjy", url.Values{"query": {text}, "limit": {"20"}})
	var out []Card
	for _, h := range c.Hub {
		if h.Type == "movie" || h.Type == "show" {
			out = append(out, plexCards(h.Metadata)...)
		}
	}
	return out, err
}

func (p *Plex) metadata(ctx context.Context, id string) (plexItem, error) {
	c, err := p.get(ctx, "/library/metadata/"+id, "binjy", url.Values{"includeChapters": {"1"}, "includeMarkers": {"1"}})
	if err == nil && len(c.Metadata) == 0 {
		err = statusError(404)
	}
	if err != nil {
		return plexItem{}, err
	}
	return c.Metadata[0], nil
}

func (p *Plex) Item(ctx context.Context, id string) (*Item, error) {
	m, err := p.metadata(ctx, id)
	if err != nil {
		return nil, err
	}
	out := &Item{Card: plexCard(m), Overview: m.Summary, Resume: m.ViewOffset / 1000, Length: m.Duration / 1000, Rated: m.ContentRating, Year: m.Year, Episodes: []Episode{}, Audio: []Track{}, Subs: []Track{}, Chapters: []Chapter{}, Marks: []Mark{}}
	for _, c := range m.Chapter {
		out.Chapters = append(out.Chapters, Chapter{c.Tag, c.StartTimeOffset / 1000})
	}
	for _, k := range m.Marker {
		if k.Type == "intro" || k.Type == "credits" {
			out.Marks = append(out.Marks, Mark{k.Type, k.StartTimeOffset / 1000, k.EndTimeOffset / 1000})
		}
	}
	if m.Type == "show" {
		c, err := p.get(ctx, "/library/metadata/"+id+"/allLeaves", "binjy", nil)
		if err != nil {
			return nil, err
		}
		for _, e := range c.Metadata {
			out.Episodes = append(out.Episodes, Episode{e.RatingKey, e.ParentIndex, e.Index, e.Title})
		}
		return out, nil
	}
	if len(m.Media) > 0 && len(m.Media[0].Part) > 0 {
		for _, t := range m.Media[0].Part[0].Stream {
			track := Track{ID: t.ID.String(), Label: t.ExtendedDisplayTitle, Default: t.Selected, Lang: t.LanguageCode}
			if track.Label == "" {
				track.Label = t.DisplayTitle
			}
			switch t.StreamType {
			case 2:
				out.Audio = append(out.Audio, track)
			case 3:
				out.Subs = append(out.Subs, track)
			}
		}
	}
	return out, nil
}

func (p *Plex) Picture(id, size string) string {
	width, height, art := "300", "450", "thumb"
	switch size {
	case "wide":
		width, height, art = "1280", "720", "art"
	case "card":
		width, height, art = "480", "270", "art"
	case "still":
		width, height = "480", "270"
	case "logo":
		width, height, art = "640", "260", "clearLogo"
	}
	q := url.Values{"width": {width}, "height": {height}, "minSize": {"1"}, "upscale": {"1"}, "url": {"/library/metadata/" + id + "/" + art}}
	if size == "logo" {
		q.Set("format", "png") // keeps it see-through
		q.Set("minSize", "0")
	}
	return "/photo/:/transcode?" + q.Encode()
}

const plexTranscode = "/video/:/transcode/universal/"

// allows asks Plex whether this viewer may have the file as it is. Newer servers answer 503 for a file nobody asked about first.
// If not, it says why: such as a limit its owner set for people away from home.
func (p *Plex) allows(ctx context.Context, w Want) (bool, string) {
	const any = "container=*&videoCodec=*&audioCodec=*&subtitleCodec=*)"
	q := url.Values{
		"path": {"/library/metadata/" + w.ID}, "mediaIndex": {"0"}, "partIndex": {"0"}, "protocol": {"http"}, "directPlay": {"1"}, "directStream": {"0"},
		"X-Plex-Client-Profile-Name": {"Generic"}, // what can be played is already settled, so this takes anything
		"X-Plex-Client-Profile-Extra": {"add-direct-play-profile(type=videoProfile&protocol=http&" + any + "+add-direct-play-profile(type=videoProfile&protocol=mp4&" + any +
			"+add-direct-play-profile(type=subtitleProfile&container=*&subtitleCodec=*)+add-settings(DirectPlayStreamSelection=true)"},
	}
	answer, err := p.get(ctx, plexTranscode+"decision", w.Device, q)
	if err == nil && answer.GeneralDecisionCode > 1000 { // some versions only take it the other way, for players that decide themselves
		q["hasMDE"], q["subtitles"], q["subtitleStreamID"] = []string{"1"}, []string{"none"}, []string{"0"}
		if again, err := p.get(ctx, plexTranscode+"decision", w.Device, q); err == nil {
			answer = again
		}
	}
	return err != nil || answer.GeneralDecisionCode <= 1000, answer.GeneralDecisionText // older servers may not know the question, and give the file anyway
}

func (p *Plex) Play(ctx context.Context, w Want) (*Play, error) {
	m, err := p.metadata(ctx, w.ID)
	if err != nil {
		return nil, err
	}
	if len(m.Media) == 0 || len(m.Media[0].Part) == 0 {
		return nil, userError("The server found nothing playable")
	}
	media, part := m.Media[0], m.Media[0].Part[0]
	small, why := w.Kbps == 0 || media.Bitrate <= w.Kbps, ""
	if w.can("everything") && small {
		small, why = p.allows(ctx, w)
	}
	if w.can("everything") && small {
		play, sounds, texts := &Play{Entry: part.Key, How: "original", Pick: &Pick{}}, 0, 0
		for _, t := range part.Stream {
			id := t.ID.String()
			switch {
			case t.StreamType == 2:
				sounds++
				if id == w.Audio || w.Audio == "" && t.Selected || play.Pick.Audio == 0 {
					play.Pick.Audio = sounds
				}
			case t.StreamType == 3 && t.Key != "": // a file of its own next to the video
				if id == w.Sub {
					play.Subs = &Subtitles{URL: p.URL + t.Key, Stream: -1, Styled: t.Codec == "ass" || t.Codec == "ssa"}
				}
			case t.StreamType == 3:
				texts++
				if id == w.Sub && w.plain(t.Codec) {
					return p.Play(ctx, w.page())
				} else if id == w.Sub {
					play.Pick.Sub = texts
				}
			}
		}
		return play, nil
	}
	playable, firstAudio, audioNow, subNow, sounds := media.VideoCodec == "h264" && !strings.Contains(media.VideoProfile, "10"), "", "", "", []Sound{}
	sound := &Sound{Codec: media.AudioCodec}
	audioCodec, burn := media.AudioCodec, w.Sub != ""
	var subs *Subtitles
	for _, t := range part.Stream {
		id := t.ID.String()
		switch t.StreamType {
		case 1:
			switch deep := t.BitDepth > 8; t.Codec {
			case "h264":
				playable = !deep || w.can("h264-10")
			case "hevc":
				// Dolby Vision profile 5 has no ordinary picture underneath: browsers show it green and purple.
				playable = t.DOVIProfile != 5 && (w.can("hevc-10") || !deep && w.can("hevc"))
			default:
				playable = w.can(t.Codec)
			}
		case 2:
			if firstAudio == "" {
				firstAudio = id
			}
			sounds = append(sounds, Sound{len(sounds), t.Codec})
			if t.Selected {
				audioNow = id
			}
			if id == w.Audio {
				audioCodec = t.Codec
			}
			if id == w.Audio || w.Audio == "" && t.Selected {
				sound = &sounds[len(sounds)-1]
			}
		case 3:
			if t.Selected {
				subNow = id
			}
			if id != w.Sub || !w.Draw {
				continue
			}
			switch t.Codec {
			case "srt", "subrip", "ass", "ssa", "vtt", "webvtt":
				burn = false
				subs = &Subtitles{URL: p.URL + part.Key, Stream: t.Index, Styled: t.Codec == "ass" || t.Codec == "ssa"}
				if t.Key != "" { // a file of its own next to the video
					subs.URL, subs.Stream = p.URL+t.Key, -1
				}
			}
		}
	}
	untouched := playable && !burn && small
	plays := audioCodec == "aac" || audioCodec == "mp3" || w.can(audioCodec)
	first := w.Audio == "" && (audioNow == "" || audioNow == firstAudio) || w.Audio == firstAudio || firstAudio == "" // browsers only play the first
	original := untouched && plays && first && (media.Container == "mp4" || media.Container == "mkv" && w.can("mkv:"+media.VideoCodec))
	// The page's engine reads text subtitles along with an MKV. Any other way, Binjy would have to read the whole film for them.
	inside := subs != nil && subs.Stream >= 0 && media.Container == "mkv"
	engine := untouched && (!original || inside) && w.opens(media.Container, sound.Codec)
	if engine || original {
		if untouched, why = p.allows(ctx, w); !untouched {
			engine, original = false, false
		}
	}
	if engine {
		return &Play{Entry: part.Key, How: "original", Subs: subs, Sound: sound}, nil
	}
	// Plex has no per-play track choice for these: it remembers the choice on the token owner's account.
	choice := url.Values{}
	if w.Audio != "" && w.Audio != audioNow {
		choice.Set("audioStreamID", w.Audio)
	}
	if burn && w.Sub != subNow {
		choice.Set("subtitleStreamID", w.Sub)
	}
	if len(choice) > 0 {
		if err := fetch(ctx, p.client(), "PUT", p.URL+"/library/parts/"+part.ID.String()+"?"+choice.Encode(), p.Headers(w.Device), nil, nil); err != nil {
			return nil, err
		}
	}
	if original {
		return &Play{Entry: part.Key, How: "original", Subs: subs}, nil
	}
	kbps, size, container, codecs := w.Kbps, "1920x1080", "mpegts", "h264"
	if kbps == 0 {
		kbps = convertKbps
	}
	if kbps < 2500 {
		size = "854x480"
	} else if kbps < 6000 {
		size = "1280x720"
	}
	if untouched {
		size, kbps = "4096x2160", max(200000, media.Bitrate)
		if media.VideoCodec != "h264" {
			container, codecs = "mp4", "h264,"+media.VideoCodec
		}
	}
	extra := "add-transcode-target(type=videoProfile&context=streaming&protocol=hls&container=" + container + "&videoCodec=" + codecs + "&audioCodec=" + w.among("aac,mp3", "ac3", "eac3") + ")"
	if !w.can("h264-10") {
		extra += "+add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.bitDepth&value=8)"
	}
	q := url.Values{
		"path": {"/library/metadata/" + w.ID}, "mediaIndex": {"0"}, "partIndex": {"0"}, "protocol": {"hls"}, "fastSeek": {"1"},
		"directPlay": {"0"}, "directStream": {"1"}, "directStreamAudio": {"1"}, "subtitles": {"none"},
		"videoBitrate": {strconv.Itoa(kbps)}, "maxVideoBitrate": {strconv.Itoa(kbps)}, "videoQuality": {"99"}, "videoResolution": {size}, "hasMDE": {"1"}, "transcodeSessionId": {w.Device}, "session": {w.Device}, // the names before and after Plex documented them
		"X-Plex-Client-Profile-Extra": {extra},
	}
	if burn {
		q.Set("subtitles", "burn")
	}
	decision, err := p.get(ctx, plexTranscode+"decision", w.Device, q)
	if err != nil {
		return nil, err
	}
	if decision.GeneralDecisionCode >= 2000 {
		return nil, userError("Plex refused to play this: " + decision.GeneralDecisionText)
	}
	how := "convert"
	if untouched {
		how = "copy"
	}
	for _, m := range decision.Metadata { // Plex has the last word
		for _, media := range m.Media {
			for _, part := range media.Part {
				for _, t := range part.Stream {
					if t.StreamType == 1 && t.Decision == "transcode" {
						how = "convert"
					}
				}
			}
		}
	}
	return &Play{Entry: plexTranscode + "start.m3u8?" + q.Encode(), Prefix: plexTranscode + "session/" + w.Device + "/", Session: w.Device, HLS: true, How: how, Subs: subs, Why: why}, nil
}

func (p *Plex) tell(ctx context.Context, what string, play *Play) error {
	if play.Session == "" {
		return nil
	}
	return fetch(ctx, p.client(), "GET", p.URL+plexTranscode+what+"?session="+play.Session, p.Headers(play.Device), nil, nil)
}
func (p *Plex) Ping(ctx context.Context, play *Play) error { return p.tell(ctx, "ping", play) }
func (p *Plex) Stop(ctx context.Context, play *Play) error { return p.tell(ctx, "stop", play) }

func (p *Plex) Remember(ctx context.Context, play *Play, at Place, state string) error {
	now := "playing"
	if state == "stop" {
		now = "stopped"
	} else if at.Paused {
		now = "paused"
	}
	ms := func(s float64) string { return strconv.Itoa(int(s * 1000)) }
	q := url.Values{"ratingKey": {play.item}, "key": {"/library/metadata/" + play.item}, "state": {now}, "time": {ms(at.At)}, "duration": {ms(at.Length)}}
	where := p.URL + "/:/timeline?" + q.Encode()
	if err := fetch(ctx, p.client(), "POST", where, p.Headers(play.Device), nil, nil); err == nil || ctx.Err() != nil {
		return err
	}
	return fetch(ctx, p.client(), "GET", where, p.Headers(play.Device), nil, nil) // older servers
}

func (p *Plex) Playing(ctx context.Context) ([]Watching, error) {
	c, err := p.get(ctx, "/status/sessions", "binjy", nil)
	var out []Watching
	for _, m := range c.Metadata {
		if m.RatingKey != "" {
			out = append(out, Watching{plexCard(m), m.User.Title, m.Player.Product, m.Player.State == "paused"})
		}
	}
	return out, err
}

// ---------- Jellyfin, Emby and Silo

type EmbyFamily struct{ Connection }

type embyItem struct {
	OfficialRating                 string
	ID                             string `json:"Id"`
	Type, Name, SeriesName         string
	SeriesID                       string `json:"SeriesId"`
	Overview                       string
	ProductionYear                 int
	ParentIndexNumber, IndexNumber *int
	RunTimeTicks                   float64
	MediaSources                   []embySource
	UserData                       struct{ PlayedPercentage, PlaybackPositionTicks float64 }
	Chapters                       []struct {
		Name, MarkerType   string
		StartPositionTicks float64
	}
}

type embySource struct {
	MediaAttachments []struct {
		DeliveryURL string `json:"DeliveryUrl"`
	}
	ID                                                  string `json:"Id"`
	Container                                           string
	SupportsDirectPlay                                  bool
	TranscodingURL                                      string `json:"TranscodingUrl"`
	DefaultAudioStreamIndex, DefaultSubtitleStreamIndex *int
	MediaStreams                                        []struct {
		Type, DisplayTitle, Language string
		Codec, DeliveryMethod        string
		DeliveryURL                  string `json:"DeliveryUrl"`
		Index                        int
		IsExternal                   bool
	}
}

type object = map[string]any

// sound is the soundtrack for the page's own engine, or nil when a browser plays the file by itself.
func (s embySource) pick(w Want) *Pick {
	out, sounds, texts := &Pick{}, 0, 0
	for _, t := range s.MediaStreams {
		index := strconv.Itoa(t.Index)
		switch {
		case t.IsExternal:
		case t.Type == "Audio":
			sounds++
			if index == w.Audio || out.Audio == 0 || w.Audio == "" && s.DefaultAudioStreamIndex != nil && *s.DefaultAudioStreamIndex == t.Index {
				out.Audio = sounds
			}
		case t.Type == "Subtitle":
			texts++
			if index == w.Sub {
				out.Sub = texts
			}
		}
	}
	return out
}

func (s embySource) sound(w Want) *Sound {
	sounds, chosen, video := 0, &Sound{}, "h264"
	for _, t := range s.MediaStreams {
		codec := strings.ToLower(t.Codec)
		if t.Type == "Video" && codec != "" {
			video = codec
		}
		if t.Type != "Audio" {
			continue
		}
		if index := strconv.Itoa(t.Index); index == w.Audio || w.Audio == "" && (sounds == 0 || s.DefaultAudioStreamIndex != nil && *s.DefaultAudioStreamIndex == t.Index) {
			chosen = &Sound{sounds, codec}
		}
		sounds++
	}
	container := strings.Split(strings.ToLower(s.Container), ",")
	plays := chosen.Track == 0 && (chosen.Codec == "" || chosen.Codec == "aac" || chosen.Codec == "mp3" || w.can(chosen.Codec))
	opens := s.Container == "" || slices.Contains(container, "mp4") || slices.Contains(container, "m4v") || slices.Contains(container, "mkv") && w.can("mkv:"+video)
	if plays && opens || !w.opens(strings.ToLower(s.Container), chosen.Codec) {
		return nil
	}
	return chosen
}

// browserProfile tells the server what this browser plays, so it converts as little as it can.
func (e *EmbyFamily) browserProfile(w Want) object {
	video, audio := w.among("h264", "hevc", "av1", "vp9"), w.among("aac,mp3", "ac3", "eac3", "opus", "flac")
	direct := []object{{"Type": "Video", "Container": "mp4,m4v", "VideoCodec": video, "AudioCodec": audio}}
	var mkv []string
	for _, codec := range strings.Split(video, ",") {
		if w.can("mkv:" + codec) {
			mkv = append(mkv, codec)
		}
	}
	if len(mkv) > 0 {
		direct = append(direct, object{"Type": "Video", "Container": "mkv", "VideoCodec": strings.Join(mkv, ","), "AudioCodec": audio})
	}
	oneSound := []object{{"Condition": "Equals", "Property": "IsSecondaryAudio", "Value": "false", "IsRequired": false}}
	if w.can("engine") {
		direct = append(direct, object{"Type": "Video", "Container": strings.Join(engineFiles, ","), "VideoCodec": video, "AudioCodec": strings.Join(engineSounds, ",")})
		oneSound = []object{}
	}
	hls := object{"Type": "Video", "Container": "ts", "Protocol": "hls", "Context": "Streaming", "VideoCodec": "h264", "AudioCodec": w.among("aac,mp3", "ac3", "eac3"),
		"MaxAudioChannels": "6", "MinSegments": 1, "SegmentLength": 3, "BreakOnNonKeyFrames": false}
	if video != "h264" && e.Type != "emby" { // the newer formats need MP4 pieces, which Emby doesn't make
		hls["Container"], hls["VideoCodec"] = "mp4", video
	}
	limit := func(property, most string) object {
		return object{"Condition": "LessThanEqual", "Property": property, "Value": most, "IsRequired": false}
	}
	depth := func(deep string) string {
		if w.can(deep) {
			return "10"
		}
		return "8"
	}
	text := "Encode"
	if w.Draw {
		text = "External"
	}
	subs := []object{}
	for _, f := range []string{"ass", "ssa", "srt", "subrip", "vtt", "webvtt"} {
		subs = append(subs, object{"Format": f, "Method": text})
	}
	for _, f := range []string{"mov_text", "pgssub", "pgs", "dvdsub", "dvbsub"} {
		subs = append(subs, object{"Format": f, "Method": "Encode"})
	}
	return object{
		"MaxStreamingBitrate": e.bitrate(w), "DirectPlayProfiles": direct, "TranscodingProfiles": []object{hls},
		"CodecProfiles": []object{
			{"Type": "Video", "Codec": "h264", "Conditions": []object{limit("VideoBitDepth", depth("h264-10")), limit("Width", "1920"), limit("VideoBitrate", "40000000")}},
			// Plain Dolby Vision has no ordinary picture underneath: browsers show it green and purple.
			{"Type": "Video", "Codec": "hevc", "Conditions": []object{limit("VideoBitDepth", depth("hevc-10")),
				{"Condition": "NotEquals", "Property": "VideoRangeType", "Value": "DOVI", "IsRequired": false}}},
			{"Type": "VideoAudio", "Conditions": oneSound}},
		"SubtitleProfiles": subs, "ContainerProfiles": []object{},
	}
}

func (e *EmbyFamily) bitrate(w Want) int {
	if w.Kbps == 0 {
		return 200_000_000
	}
	return w.Kbps * 1000
}

func (e *EmbyFamily) Headers(device string) http.Header {
	_, name := screenName(device)
	who := fmt.Sprintf(`MediaBrowser Client="Binjy", Device="%s", DeviceId="%s", Version="3.0"`, name, device)
	h := http.Header{}
	// Jellyfin is dropping X-Emby-Token; Emby expects it.
	if e.Type == "emby" {
		h.Set("X-Emby-Token", e.Token)
		h.Set("X-Emby-Authorization", who)
	} else {
		h.Set("Authorization", who+`, Token="`+e.Token+`"`)
	}
	return h
}

func (e *EmbyFamily) Pass(device string) url.Values {
	q := url.Values{"api_key": {e.Token}, "DeviceId": {device}}
	if e.Type != "emby" { // Jellyfin is dropping the older name
		q.Set("ApiKey", e.Token)
	}
	return q
}

func (e *EmbyFamily) get(ctx context.Context, path string, q url.Values, out any) error {
	q.Set("userId", e.UserID)
	return fetch(ctx, e.client(), "GET", e.URL+path+"?"+q.Encode(), e.Headers("binjy"), nil, out)
}

func embyCard(i embyItem) Card {
	c := newCard(i.ID, "movie", i.Name, year(i.ProductionYear), "")
	switch i.Type {
	case "Episode":
		c = newCard(i.ID, "episode", i.SeriesName, i.Name, i.SeriesID)
		c.Code = episodeCode(i.ParentIndexNumber, i.IndexNumber)
	case "Series":
		c.Kind = "show"
		return c // its percentage counts watched episodes, not a place to resume
	}
	c.Percent = percent(i.UserData.PlayedPercentage, 100)
	return c
}

// own picks the path about the signed-in person: Emby keeps the older spelling.
func (e *EmbyFamily) own(emby, others string) string {
	if e.Type == "emby" {
		return "/Users/" + e.UserID + emby
	}
	return others
}

func (e *EmbyFamily) Libraries(ctx context.Context) ([]Library, error) {
	var views struct {
		Items []struct {
			ID                   string `json:"Id"`
			Name, CollectionType string
		}
	}
	err := e.get(ctx, e.own("/Views", "/UserViews"), url.Values{}, &views)
	var out []Library
	for _, f := range views.Items {
		switch f.CollectionType {
		case "movies":
			out = append(out, Library{ID: f.ID, Title: f.Name, Kind: "movie"})
		case "tvshows":
			out = append(out, Library{ID: f.ID, Title: f.Name, Kind: "show"})
		}
	}
	return out, err
}

func (e *EmbyFamily) list(ctx context.Context, q url.Values) ([]Card, error) {
	var page struct{ Items []embyItem }
	q.Set("Recursive", "true")
	err := e.get(ctx, "/Items", q, &page)
	return embyCards(page.Items), err
}

func embyCards(items []embyItem) []Card {
	out := []Card{}
	for _, i := range items {
		out = append(out, embyCard(i))
	}
	return out
}

func (e *EmbyFamily) Rows(libraries []Library) []RowJob {
	resume := func(ctx context.Context) ([]Row, error) {
		var page struct{ Items []embyItem }
		err := e.get(ctx, e.own("/Items/Resume", "/UserItems/Resume"), url.Values{"MediaTypes": {"Video"}, "Limit": {"20"}}, &page)
		return []Row{{Title: "Continue Watching", Items: embyCards(page.Items)}}, err
	}
	return append([]RowJob{resume}, recentRows(libraries, func(ctx context.Context, l Library) ([]Card, error) {
		return e.list(ctx, url.Values{"ParentId": {l.ID}, "IncludeItemTypes": {pickKind(l.Kind, "Movie", "Episode")},
			"SortBy": {"DateCreated"}, "SortOrder": {"Descending"}, "Limit": {"20"}})
	})...)
}

func (e *EmbyFamily) Items(ctx context.Context, library, kind string, start, size int) ([]Card, error) {
	return e.list(ctx, url.Values{"ParentId": {library}, "IncludeItemTypes": {pickKind(kind, "Movie", "Series")},
		"SortBy": {"SortName"}, "SortOrder": {"Ascending"}, "StartIndex": {strconv.Itoa(start)}, "Limit": {strconv.Itoa(size)}})
}

func (e *EmbyFamily) Search(ctx context.Context, text string) ([]Card, error) {
	return e.list(ctx, url.Values{"SearchTerm": {text}, "IncludeItemTypes": {"Movie,Series"}, "Limit": {"20"}})
}

func (e *EmbyFamily) Item(ctx context.Context, id string) (*Item, error) {
	var page struct{ Items []embyItem }
	if err := e.get(ctx, "/Items", url.Values{"Ids": {id}, "Fields": {"Overview,MediaSources,MediaStreams,Chapters"}}, &page); err != nil {
		return nil, err
	}
	if len(page.Items) == 0 {
		return nil, statusError(404)
	}
	i := page.Items[0]
	out := &Item{Card: embyCard(i), Overview: i.Overview, Resume: i.UserData.PlaybackPositionTicks / 1e7, Length: i.RunTimeTicks / 1e7, Rated: i.OfficialRating, Year: i.ProductionYear, Episodes: []Episode{}, Audio: []Track{}, Subs: []Track{}, Chapters: []Chapter{}, Marks: []Mark{}}
	e.chapters(ctx, out, i)
	if out.Kind == "show" {
		page.Items = nil
		if err := e.get(ctx, "/Shows/"+id+"/Episodes", url.Values{}, &page); err != nil {
			return nil, err
		}
		for _, x := range page.Items {
			out.Episodes = append(out.Episodes, Episode{x.ID, x.ParentIndexNumber, x.IndexNumber, x.Name})
		}
		return out, nil
	}
	if len(i.MediaSources) > 0 {
		source := i.MediaSources[0]
		is := func(d *int, n int) bool { return d != nil && *d == n }
		for _, t := range source.MediaStreams {
			track := Track{ID: strconv.Itoa(t.Index), Label: t.DisplayTitle, Lang: t.Language}
			if track.Label == "" {
				track.Label = t.Language
			}
			if track.Label == "" {
				track.Label = "Track " + track.ID
			}
			switch t.Type {
			case "Audio":
				track.Default = is(source.DefaultAudioStreamIndex, t.Index)
				out.Audio = append(out.Audio, track)
			case "Subtitle":
				track.Default = is(source.DefaultSubtitleStreamIndex, t.Index)
				out.Subs = append(out.Subs, track)
			}
		}
	}
	return out, nil
}

// chapters fills in the chapters and the parts to skip. Emby mixes the two; Jellyfin 10.10 and newer keeps the parts apart.
func (e *EmbyFamily) chapters(ctx context.Context, out *Item, i embyItem) {
	from := -1.
	for _, c := range i.Chapters {
		at := c.StartPositionTicks / 1e7
		switch c.MarkerType {
		case "IntroStart":
			from = at
		case "IntroEnd":
			if from >= 0 {
				out.Marks = append(out.Marks, Mark{"intro", from, at})
			}
		case "CreditsStart":
			out.Marks = append(out.Marks, Mark{"credits", at, out.Length})
		default:
			out.Chapters = append(out.Chapters, Chapter{c.Name, at})
		}
	}
	if e.Type != "jellyfin" || out.Kind == "show" {
		return
	}
	var parts struct {
		Items []struct {
			Type                 string
			StartTicks, EndTicks float64
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if e.get(ctx, "/MediaSegments/"+out.ID, url.Values{}, &parts) != nil {
		return // older servers don't have them
	}
	for _, p := range parts.Items {
		if kind := map[string]string{"Intro": "intro", "Outro": "credits"}[p.Type]; kind != "" {
			out.Marks = append(out.Marks, Mark{kind, p.StartTicks / 1e7, p.EndTicks / 1e7})
		}
	}
}

func (e *EmbyFamily) Picture(id, size string) string {
	path := "/Items/" + id + "/Images/"
	switch size {
	case "wide":
		return path + "Backdrop?maxWidth=1280&quality=80"
	case "card":
		return path + "Backdrop?maxWidth=480&quality=80"
	case "still":
		return path + "Primary?maxWidth=480&quality=80"
	case "logo":
		return path + "Logo?maxWidth=640"
	}
	return path + "Primary?maxWidth=300&quality=85"
}

func (e *EmbyFamily) Play(ctx context.Context, w Want) (*Play, error) {
	profile := e.browserProfile(w)
	if w.can("everything") {
		profile["DirectPlayProfiles"], profile["CodecProfiles"] = []object{{"Type": "Video"}}, []object{}
		subs := []object{}
		for _, how := range []string{"Embed", "External"} {
			for _, f := range []string{"ass", "ssa", "srt", "subrip", "vtt", "webvtt", "mov_text", "pgssub", "pgs", "dvdsub", "dvbsub"} {
				subs = append(subs, object{"Format": f, "Method": how})
			}
		}
		profile["SubtitleProfiles"] = subs
	}
	body := object{"UserId": e.UserID, "DeviceProfile": profile, "MaxStreamingBitrate": e.bitrate(w), "AutoOpenLiveStream": true, "SubtitleStreamIndex": -1}
	sub := -1
	for name, value := range map[string]string{"AudioStreamIndex": w.Audio, "SubtitleStreamIndex": w.Sub} {
		if value == "" {
			continue
		}
		n, err := strconv.Atoi(value)
		if err != nil {
			return nil, userError("Unknown track")
		}
		body[name] = n
		if name == "SubtitleStreamIndex" {
			sub = n
		}
	}
	var info struct {
		PlaySessionID string `json:"PlaySessionId"`
		ErrorCode     string
		MediaSources  []embySource
	}
	if err := fetch(ctx, e.client(), "POST", e.URL+"/Items/"+w.ID+"/PlaybackInfo", e.Headers(w.Device), body, &info); err != nil {
		return nil, err
	}
	if len(info.MediaSources) == 0 {
		return nil, userError("The server found nothing playable")
	}
	source := info.MediaSources[0]
	play := &Play{Session: info.PlaySessionID}
	for _, t := range source.MediaStreams {
		if w.can("everything") && t.Type == "Subtitle" && t.Index == sub && !t.IsExternal && w.plain(t.Codec) {
			return e.Play(ctx, w.page())
		}
		if w.Draw && t.Type == "Subtitle" && t.Index == sub && t.DeliveryMethod == "External" && strings.HasPrefix(t.DeliveryURL, "/") {
			play.Subs = &Subtitles{URL: e.URL + t.DeliveryURL, Stream: -1, Styled: t.Codec == "ass" || t.Codec == "ssa"}
			for _, a := range source.MediaAttachments {
				if strings.HasPrefix(a.DeliveryURL, "/") {
					play.Subs.Fonts = append(play.Subs.Fonts, e.URL+a.DeliveryURL)
				}
			}
		}
	}
	if source.SupportsDirectPlay {
		q := url.Values{"static": {"true"}, "mediaSourceId": {source.ID}, "playSessionId": {info.PlaySessionID}}
		play.Entry, play.How = "/Videos/"+w.ID+"/stream?"+q.Encode(), "original"
		if w.can("everything") {
			play.Pick = source.pick(w)
			if play.Pick.Sub > 0 {
				play.Subs = nil // it's inside, with its own fonts
			}
			return play, nil
		}
		play.Sound = source.sound(w)
		return play, nil
	}
	// Jellyfin writes the id with dashes here, so the allowed folder comes from its own address: /videos/<id>/
	folder := strings.SplitN(source.TranscodingURL, "/", 4)
	if len(folder) < 4 || folder[0] != "" {
		return nil, userError("The server can't convert this file for a browser")
	}
	play.Entry, play.Prefix, play.HLS, play.How = source.TranscodingURL, "/"+folder[1]+"/"+folder[2]+"/", true, "copy"
	if at, err := url.Parse(source.TranscodingURL); err == nil {
		for _, why := range strings.Split(at.Query().Get("TranscodeReasons"), ",") {
			if strings.HasPrefix(why, "Video") || strings.HasPrefix(why, "Subtitle") || why == "ContainerBitrateExceedsLimit" {
				play.How = "convert"
			}
		}
	}
	return play, nil
}

// These servers restart a conversion themselves when the player asks for the next piece.
func (e *EmbyFamily) Remember(ctx context.Context, play *Play, at Place, state string) error {
	path := map[string]string{"progress": "/Progress", "stop": "/Stopped"}[state]
	body := object{"ItemId": play.item, "PlaySessionId": play.Session, "PositionTicks": int64(at.At * 1e7), "IsPaused": at.Paused, "CanSeek": true}
	return fetch(ctx, e.client(), "POST", e.URL+"/Sessions/Playing"+path, e.Headers(play.Device), body, nil)
}

func (e *EmbyFamily) Ping(context.Context, *Play) error { return nil }

func (e *EmbyFamily) Stop(ctx context.Context, play *Play) error {
	q := url.Values{"deviceId": {play.Device}, "playSessionId": {play.Session}}
	return fetch(ctx, e.client(), "DELETE", e.URL+"/Videos/ActiveEncodings?"+q.Encode(), e.Headers(play.Device), nil, nil)
}

func (e *EmbyFamily) Playing(ctx context.Context) ([]Watching, error) {
	var sessions []struct {
		UserName, Client string
		NowPlayingItem   *embyItem
		PlayState        struct {
			PositionTicks float64
			IsPaused      bool
		}
	}
	err := e.get(ctx, "/Sessions", url.Values{}, &sessions)
	var out []Watching
	for _, x := range sessions {
		if x.NowPlayingItem != nil {
			c := embyCard(*x.NowPlayingItem)
			c.Percent = percent(x.PlayState.PositionTicks, x.NowPlayingItem.RunTimeTicks)
			out = append(out, Watching{c, x.UserName, x.Client, x.PlayState.IsPaused})
		}
	}
	return out, err
}

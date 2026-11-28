package main

// Friends, presence, invites, mod manifests and friend-to-friend file transfers.
//
// Friends and requests are saved (encrypted, like secrets.bin) in data/social.bin.
// Presence, invites, manifests and transfers live in memory only: they are
// short-lived and it doesn't matter if the free server restarts.

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const socialPath = "data/social.bin"

type SocialUser struct {
	Key      string `json:"key"` // d:<discord id> | s:<steamid64>
	Name     string `json:"name"`
	Username string `json:"username,omitempty"`
	Avatar   string `json:"avatar,omitempty"`
	Seen     int64  `json:"seen"`
}

type socialDisk struct {
	Users    map[string]*SocialUser `json:"users"`
	Friends  map[string][]string    `json:"friends"`
	Requests map[string][]string    `json:"requests"` // to -> from
	Banned   map[string]*BanEntry   `json:"banned,omitempty"`
}

type BanEntry struct {
	Reason string `json:"reason,omitempty"`
	By     string `json:"by,omitempty"`
	At     int64  `json:"at"`
}

type UserPresence struct {
	Status    string    `json:"status"` // launcher | playing
	Page      string    `json:"page,omitempty"`
	Entry     string    `json:"entry,omitempty"`
	EntryName string    `json:"entryName,omitempty"`
	Mode      string    `json:"mode,omitempty"`
	Since     int64     `json:"since"`
	Seen      time.Time `json:"-"`
}

type Invite struct {
	ID        string `json:"id"`
	From      string `json:"from"`
	To        string `json:"to"`
	Entry     string `json:"entry"`
	EntryName string `json:"entryName"`
	Mode      string `json:"mode"`
	Kind      string `json:"kind,omitempty"` // "" = play together | "data" = the sender offers their mod files
	Size      int64  `json:"size,omitempty"`
	Files     int    `json:"files,omitempty"`
	Status    string `json:"status"` // pending | accepted | declined | cancelled
	Created   int64  `json:"created"`
	Updated   int64  `json:"updated"`
}

type manifestBlob struct {
	data []byte // gzip JSON, opaque to the server
	at   time.Time
}

type Transfer struct {
	ID      string    `json:"id"`
	Sender  string    `json:"sender"`
	To      string    `json:"to"`
	Files   []string  `json:"files"`
	Status  string    `json:"status"` // waiting | sending | done | failed
	Created time.Time `json:"-"`
	pipe    chan io.Reader
	done    chan error
}

type Social struct {
	a         *App
	mu        sync.Mutex
	loaded    bool
	sha       string
	disk      socialDisk
	presence  map[string]*UserPresence
	invites   map[string]*Invite
	manifests map[string]manifestBlob
	wantMan   map[string]time.Time
	transfers map[string]*Transfer
	dirty     bool
	saving    sync.Mutex
}

func newSocial(a *App) *Social {
	s := &Social{a: a, presence: map[string]*UserPresence{}, invites: map[string]*Invite{}, manifests: map[string]manifestBlob{},
		wantMan: map[string]time.Time{}, transfers: map[string]*Transfer{}}
	s.disk = socialDisk{Users: map[string]*SocialUser{}, Friends: map[string][]string{}, Requests: map[string][]string{}, Banned: map[string]*BanEntry{}}
	go s.saver()
	return s
}

func sessKey(se *Session) string {
	if strings.HasPrefix(se.ID, "steam:") {
		return "s:" + strings.TrimPrefix(se.ID, "steam:")
	}
	return "d:" + se.ID
}

// ensureLoaded reads data/social.bin once (caller holds s.mu).
func (s *Social) ensureLoaded() error {
	if s.loaded {
		return nil
	}
	if s.a.env.Repo == "" {
		return errors.New("SERVER_NOT_READY")
	}
	data, sha, err := s.a.gh.getFile(socialPath)
	if err != nil && !errors.Is(err, errNotFound) {
		return err
	}
	if err == nil {
		plain, err := s.a.secrets.open(data)
		if err != nil {
			return errors.New("cannot decrypt data/social.bin")
		}
		var d socialDisk
		if err := json.Unmarshal(plain, &d); err != nil {
			return err
		}
		if d.Users == nil {
			d.Users = map[string]*SocialUser{}
		}
		if d.Friends == nil {
			d.Friends = map[string][]string{}
		}
		if d.Requests == nil {
			d.Requests = map[string][]string{}
		}
		if d.Banned == nil {
			d.Banned = map[string]*BanEntry{}
		}
		s.disk, s.sha = d, sha
	}
	s.loaded = true
	return nil
}

// saver writes data/social.bin a few seconds after a change (batches bursts of changes).
func (s *Social) saver() {
	for {
		time.Sleep(4 * time.Second)
		s.mu.Lock()
		if !s.dirty || !s.loaded {
			s.mu.Unlock()
			continue
		}
		plain, _ := json.Marshal(s.disk)
		sha := s.sha
		s.dirty = false
		s.mu.Unlock()
		commit, err := s.a.gh.putFile(socialPath, s.a.secrets.seal(plain), sha, "Update friends")
		_ = commit
		if errors.Is(err, errConflict) {
			// someone edited the file by hand: take the new sha and write ours again
			if _, nsha, gerr := s.a.gh.getFile(socialPath); gerr == nil {
				s.mu.Lock()
				s.sha, s.dirty = nsha, true
				s.mu.Unlock()
			}
			continue
		}
		if err != nil {
			log.Printf("social save failed: %v", err)
			s.mu.Lock()
			s.dirty = true
			s.mu.Unlock()
			continue
		}
		if _, nsha, gerr := s.a.gh.getFile(socialPath); gerr == nil {
			s.mu.Lock()
			s.sha = nsha
			s.mu.Unlock()
		}
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func without(list []string, v string) []string {
	out := list[:0:0]
	for _, x := range list {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

func (s *Social) areFriends(a, b string) bool { return contains(s.disk.Friends[a], b) }

func (s *Social) online(key string) bool {
	p := s.presence[key]
	return p != nil && time.Since(p.Seen) < 75*time.Second
}

func (s *Social) userView(key string) map[string]any {
	u := s.disk.Users[key]
	v := map[string]any{"key": key, "online": s.online(key)}
	if u != nil {
		v["name"], v["username"], v["avatar"] = u.Name, u.Username, u.Avatar
	} else {
		v["name"] = strings.SplitN(key, ":", 2)[len(strings.SplitN(key, ":", 2))-1]
	}
	if s.online(key) {
		v["presence"] = s.presence[key]
	}
	return v
}

// requireUser: any signed-in player (Discord or Steam).
func (a *App) requireUser(next func(http.ResponseWriter, *http.Request, *Session, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			fail(w, 405, "METHOD", "")
			return
		}
		se, err := a.sessionFrom(r)
		if err != nil {
			fail(w, 401, "NOT_LOGGED_IN", "")
			return
		}
		a.social.mu.Lock()
		err = a.social.ensureLoaded()
		banned := err == nil && a.social.disk.Banned[sessKey(se)] != nil
		a.social.mu.Unlock()
		if err != nil {
			fail(w, 502, "GITHUB_ERROR", err.Error())
			return
		}
		if banned {
			fail(w, 403, "BANNED", "")
			return
		}
		next(w, r, se, sessKey(se))
	}
}

// POST /api/social/sync {status,page,entry,entryName,mode,steamFriends[]}
func (a *App) handleSocialSync(w http.ResponseWriter, r *http.Request, se *Session, me string) {
	var in struct {
		Status       string   `json:"status"`
		Page         string   `json:"page"`
		Entry        string   `json:"entry"`
		EntryName    string   `json:"entryName"`
		Mode         string   `json:"mode"`
		SteamFriends []string `json:"steamFriends"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&in)
	s := a.social
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	avatar := se.Avatar
	if strings.HasPrefix(me, "d:") && avatar != "" && !strings.HasPrefix(avatar, "http") {
		avatar = fmt.Sprintf("https://cdn.discordapp.com/avatars/%s/%s.png?size=128", se.ID, avatar)
	}
	u := s.disk.Users[me]
	if u == nil || u.Name != se.Name || u.Avatar != avatar || u.Username != se.Username || now.Unix()-u.Seen > 86400 {
		s.disk.Users[me] = &SocialUser{Key: me, Name: se.Name, Username: se.Username, Avatar: avatar, Seen: now.Unix()}
		s.dirty = true
	}
	p := s.presence[me]
	st := clip(in.Status, 16)
	if st != "playing" {
		st = "launcher"
	}
	if p == nil || p.Status != st || p.Entry != in.Entry || p.Mode != in.Mode {
		p = &UserPresence{Since: now.Unix()}
		s.presence[me] = p
	}
	p.Status, p.Page, p.Entry, p.EntryName, p.Mode, p.Seen = st, clip(in.Page, 24), clip(in.Entry, 64), clip(in.EntryName, 80), clip(in.Mode, 16), now

	// expire old in-memory things
	for id, iv := range s.invites {
		if now.Unix()-iv.Updated > 3600 {
			delete(s.invites, id)
		}
	}
	for k, m := range s.manifests {
		if now.Sub(m.at) > 6*time.Hour {
			delete(s.manifests, k)
		}
	}
	for id, t := range s.transfers {
		if now.Sub(t.Created) > 2*time.Hour {
			delete(s.transfers, id)
		}
	}

	friends := []map[string]any{}
	for _, f := range s.disk.Friends[me] {
		friends = append(friends, s.userView(f))
	}
	sort.Slice(friends, func(i, j int) bool {
		oi, oj := friends[i]["online"].(bool), friends[j]["online"].(bool)
		if oi != oj {
			return oi
		}
		return fmt.Sprint(friends[i]["name"]) < fmt.Sprint(friends[j]["name"])
	})
	requests := []map[string]any{}
	for _, f := range s.disk.Requests[me] {
		requests = append(requests, s.userView(f))
	}
	outgoing := []map[string]any{}
	for to, froms := range s.disk.Requests {
		if contains(froms, me) {
			outgoing = append(outgoing, s.userView(to))
		}
	}
	invites := []map[string]any{}
	for _, iv := range s.invites {
		if iv.To == me || iv.From == me {
			v := map[string]any{"invite": iv, "from": s.userView(iv.From), "to": s.userView(iv.To)}
			invites = append(invites, v)
		}
	}
	transfers := []*Transfer{}
	for _, t := range s.transfers {
		if t.Sender == me && t.Status == "waiting" {
			transfers = append(transfers, t)
		}
	}
	suggestions := []map[string]any{}
	if len(in.SteamFriends) > 0 {
		for i, id := range in.SteamFriends {
			if i >= 600 {
				break
			}
			k := "s:" + id
			if k != me && s.disk.Users[k] != nil && !s.areFriends(me, k) && !contains(s.disk.Requests[k], me) {
				suggestions = append(suggestions, s.userView(k))
			}
		}
	}
	_, want := s.wantMan[me]
	delete(s.wantMan, me)
	writeJSON(w, 200, map[string]any{"ok": true, "me": s.userView(me), "friends": friends, "requests": requests, "outgoing": outgoing,
		"invites": invites, "transfers": transfers, "suggestions": suggestions, "wantManifest": want})
}

var (
	reSteam64   = regexp.MustCompile(`^7656\d{13}$`)
	reDiscordID = regexp.MustCompile(`^\d{15,21}$`)
)

// findUser resolves what a player typed: Discord username, display name, Discord ID or SteamID64.
func (s *Social) findUser(q string) string {
	q = strings.TrimSpace(strings.TrimPrefix(q, "@"))
	if q == "" {
		return ""
	}
	if strings.HasPrefix(q, "d:") || strings.HasPrefix(q, "s:") {
		if s.disk.Users[q] != nil {
			return q
		}
		return ""
	}
	if m := regexp.MustCompile(`steamcommunity\.com/profiles/(7656\d{13})`).FindStringSubmatch(q); m != nil {
		q = m[1]
	}
	if reSteam64.MatchString(q) && s.disk.Users["s:"+q] != nil {
		return "s:" + q
	}
	if reDiscordID.MatchString(q) && s.disk.Users["d:"+q] != nil {
		return "d:" + q
	}
	lq := strings.ToLower(q)
	for k, u := range s.disk.Users {
		if strings.ToLower(u.Username) == lq {
			return k
		}
	}
	for k, u := range s.disk.Users {
		if strings.ToLower(u.Name) == lq {
			return k
		}
	}
	return ""
}

// POST /api/social/friend {action: add|accept|decline|remove|cancel, query, key}
func (a *App) handleSocialFriend(w http.ResponseWriter, r *http.Request, se *Session, me string) {
	var in struct {
		Action string `json:"action"`
		Query  string `json:"query"`
		Key    string `json:"key"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&in)
	s := a.social
	s.mu.Lock()
	defer s.mu.Unlock()
	target := in.Key
	if in.Action == "add" {
		target = s.findUser(in.Query)
		if target == "" && in.Key != "" && s.disk.Users[in.Key] != nil {
			target = in.Key
		}
		if target == "" {
			fail(w, 404, "USER_NOT_FOUND", in.Query)
			return
		}
	}
	if target == "" || target == me {
		fail(w, 400, "BAD_FRIEND", target)
		return
	}
	befriend := func() {
		if !s.areFriends(me, target) {
			s.disk.Friends[me] = append(s.disk.Friends[me], target)
			s.disk.Friends[target] = append(s.disk.Friends[target], me)
		}
		s.disk.Requests[me] = without(s.disk.Requests[me], target)
		s.disk.Requests[target] = without(s.disk.Requests[target], me)
	}
	switch in.Action {
	case "add":
		if s.areFriends(me, target) {
			writeJSON(w, 200, map[string]any{"ok": true, "already": true})
			return
		}
		if contains(s.disk.Requests[me], target) { // they asked first: become friends
			befriend()
		} else if !contains(s.disk.Requests[target], me) {
			if len(s.disk.Requests[target]) >= 100 {
				fail(w, 429, "TOO_MANY_REQUESTS", "")
				return
			}
			s.disk.Requests[target] = append(s.disk.Requests[target], me)
		}
	case "accept":
		if !contains(s.disk.Requests[me], target) {
			fail(w, 404, "REQUEST_NOT_FOUND", "")
			return
		}
		befriend()
	case "decline":
		s.disk.Requests[me] = without(s.disk.Requests[me], target)
	case "cancel":
		s.disk.Requests[target] = without(s.disk.Requests[target], me)
	case "remove":
		s.disk.Friends[me] = without(s.disk.Friends[me], target)
		s.disk.Friends[target] = without(s.disk.Friends[target], me)
	default:
		fail(w, 400, "BAD_REQUEST", in.Action)
		return
	}
	s.dirty = true
	writeJSON(w, 200, map[string]any{"ok": true, "user": s.userView(target)})
}

// POST /api/social/invite {action: send|accept|decline|cancel, to, id, entry, entryName, mode}
func (a *App) handleSocialInvite(w http.ResponseWriter, r *http.Request, se *Session, me string) {
	var in struct {
		Action    string `json:"action"`
		To        string `json:"to"`
		ID        string `json:"id"`
		Entry     string `json:"entry"`
		EntryName string `json:"entryName"`
		Mode      string `json:"mode"`
		Kind      string `json:"kind"`
		Size      int64  `json:"size"`
		Files     int    `json:"files"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&in)
	if in.Kind != "data" {
		in.Kind = ""
	}
	s := a.social
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	if in.Action == "send" {
		if !s.areFriends(me, in.To) {
			fail(w, 403, "NOT_FRIENDS", "")
			return
		}
		for _, iv := range s.invites { // one open invite per pair
			if iv.From == me && iv.To == in.To && iv.Status == "pending" && iv.Kind == in.Kind {
				iv.Status, iv.Updated = "cancelled", now
			}
		}
		iv := &Invite{ID: randHex(6), From: me, To: in.To, Entry: clip(in.Entry, 64), EntryName: clip(in.EntryName, 80), Mode: clip(in.Mode, 16),
			Kind: in.Kind, Size: in.Size, Files: in.Files, Status: "pending", Created: now, Updated: now}
		s.invites[iv.ID] = iv
		s.wantMan[in.To] = time.Now() // the friend's launcher uploads its mod list for the check
		writeJSON(w, 200, map[string]any{"ok": true, "invite": iv})
		return
	}
	iv := s.invites[in.ID]
	if iv == nil {
		fail(w, 404, "INVITE_NOT_FOUND", "")
		return
	}
	switch in.Action {
	case "accept", "decline":
		if iv.To != me {
			fail(w, 403, "NOT_FRIENDS", "")
			return
		}
		iv.Status = map[string]string{"accept": "accepted", "decline": "declined"}[in.Action]
	case "cancel":
		if iv.From != me {
			fail(w, 403, "NOT_FRIENDS", "")
			return
		}
		iv.Status = "cancelled"
	default:
		fail(w, 400, "BAD_REQUEST", in.Action)
		return
	}
	iv.Updated = now
	writeJSON(w, 200, map[string]any{"ok": true, "invite": iv})
}

// POST /api/social/manifest/put   body: gzip JSON (the launcher's mod list)
func (a *App) handleManifestPut(w http.ResponseWriter, r *http.Request, se *Session, me string) {
	data, err := io.ReadAll(io.LimitReader(r.Body, 12<<20))
	if err != nil || len(data) == 0 {
		fail(w, 400, "BAD_REQUEST", "empty manifest")
		return
	}
	a.social.mu.Lock()
	a.social.manifests[me] = manifestBlob{data: data, at: time.Now()}
	a.social.mu.Unlock()
	writeJSON(w, 200, map[string]any{"ok": true})
}

// POST /api/social/manifest/get {user}  -> gzip JSON, or {pending:true} while the friend's launcher uploads it
func (a *App) handleManifestGet(w http.ResponseWriter, r *http.Request, se *Session, me string) {
	var in struct {
		User    string `json:"user"`
		Refresh bool   `json:"refresh"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
	s := a.social
	s.mu.Lock()
	if !s.areFriends(me, in.User) {
		s.mu.Unlock()
		fail(w, 403, "NOT_FRIENDS", "")
		return
	}
	m, ok := s.manifests[in.User]
	if !ok || (in.Refresh && time.Since(m.at) > 30*time.Second) || time.Since(m.at) > 30*time.Minute {
		s.wantMan[in.User] = time.Now()
	}
	online := s.online(in.User)
	s.mu.Unlock()
	if !ok || (in.Refresh && time.Since(m.at) > 30*time.Second) {
		writeJSON(w, 200, map[string]any{"ok": true, "pending": true, "online": online})
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("X-Manifest-Age", fmt.Sprint(int(time.Since(m.at).Seconds())))
	w.Write(m.data)
}

var reTransferPath = regexp.MustCompile(`^data/[^:*?"<>|]+$`)

// POST /api/social/transfer/request {from, files[]} — ask a friend's launcher to send mod files.
func (a *App) handleTransferRequest(w http.ResponseWriter, r *http.Request, se *Session, me string) {
	var in struct {
		From  string   `json:"from"`
		Files []string `json:"files"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&in)
	if len(in.Files) == 0 || len(in.Files) > 50000 {
		fail(w, 400, "BAD_REQUEST", "files")
		return
	}
	for _, f := range in.Files {
		if !reTransferPath.MatchString(f) || strings.Contains(f, "..") {
			fail(w, 400, "BAD_INSTALL_PATH", f)
			return
		}
	}
	s := a.social
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.areFriends(me, in.From) {
		fail(w, 403, "NOT_FRIENDS", "")
		return
	}
	if !s.online(in.From) {
		fail(w, 409, "FRIEND_OFFLINE", "")
		return
	}
	t := &Transfer{ID: randHex(8), Sender: in.From, To: me, Files: in.Files, Status: "waiting", Created: time.Now(),
		pipe: make(chan io.Reader), done: make(chan error, 1)}
	s.transfers[t.ID] = t
	writeJSON(w, 200, map[string]any{"ok": true, "id": t.ID})
}

func (s *Social) transfer(id, who string, sender bool) *Transfer {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.transfers[id]
	if t == nil || (sender && t.Sender != who) || (!sender && t.To != who) {
		return nil
	}
	return t
}

// POST /api/social/transfer/recv?id=  — the requester waits here; the friend's upload is streamed straight through.
func (a *App) handleTransferRecv(w http.ResponseWriter, r *http.Request, se *Session, me string) {
	t := a.social.transfer(r.URL.Query().Get("id"), me, false)
	if t == nil {
		fail(w, 404, "TRANSFER_NOT_FOUND", "")
		return
	}
	select {
	case rd := <-t.pipe:
		w.Header().Set("Content-Type", "application/x-tar")
		w.WriteHeader(200)
		_, err := io.Copy(w, rd)
		t.done <- err
	case <-time.After(100 * time.Second):
		fail(w, 504, "FRIEND_OFFLINE", "the friend's launcher didn't send the files")
	case <-r.Context().Done():
	}
}

// POST /api/social/transfer/send?id=  body: tar stream of the requested files (from the friend who has them)
func (a *App) handleTransferSend(w http.ResponseWriter, r *http.Request, se *Session, me string) {
	t := a.social.transfer(r.URL.Query().Get("id"), me, true)
	if t == nil {
		fail(w, 404, "TRANSFER_NOT_FOUND", "")
		return
	}
	a.social.mu.Lock()
	t.Status = "sending"
	a.social.mu.Unlock()
	select {
	case t.pipe <- r.Body:
		err := <-t.done
		a.social.mu.Lock()
		if err != nil {
			t.Status = "failed"
		} else {
			t.Status = "done"
		}
		a.social.mu.Unlock()
		if err != nil {
			fail(w, 502, "TRANSFER_FAILED", err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	case <-time.After(100 * time.Second):
		a.social.mu.Lock()
		t.Status = "failed"
		a.social.mu.Unlock()
		fail(w, 504, "TRANSFER_FAILED", "the friend isn't receiving")
	}
}

// ---------------------------------------------------------------- Steam sign-in verified by the server

var (
	reClaimedID = regexp.MustCompile(`^https?://steamcommunity\.com/openid/id/(7656\d{13})/?$`)
	reXMLName   = regexp.MustCompile(`(?s)<steamID>\s*(?:<!\[CDATA\[)?(.*?)(?:\]\]>)?\s*</steamID>`)
	reXMLAvatar = regexp.MustCompile(`(?s)<avatarFull>\s*(?:<!\[CDATA\[)?(.*?)(?:\]\]>)?\s*</avatarFull>`)
)

// POST /api/auth/steam {params: {openid.*}} — the launcher forwards Steam's OpenID answer; the server checks it with Steam.
func (a *App) handleSteamVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "METHOD", "")
		return
	}
	var in struct {
		Params map[string]string `json:"params"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in)
	m := reClaimedID.FindStringSubmatch(in.Params["openid.claimed_id"])
	if m == nil || in.Params["openid.mode"] != "id_res" {
		fail(w, 400, "STEAM_FAILED", "")
		return
	}
	form := url.Values{}
	for k, v := range in.Params {
		if strings.HasPrefix(k, "openid.") {
			form.Set(k, v)
		}
	}
	form.Set("openid.mode", "check_authentication")
	resp, err := a.hc.PostForm(getenv("STEAM_BASE", "https://steamcommunity.com")+"/openid/login", form)
	if err != nil {
		fail(w, 502, "STEAM_FAILED", err.Error())
		return
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if !strings.Contains(string(body), "is_valid:true") {
		fail(w, 401, "STEAM_FAILED", "not valid")
		return
	}
	se := Session{ID: "steam:" + m[1], Name: m[1], Username: m[1], Exp: time.Now().Add(180 * 24 * time.Hour).Unix()}
	if resp, err := a.hc.Get(getenv("STEAM_BASE", "https://steamcommunity.com") + "/profiles/" + m[1] + "/?xml=1"); err == nil {
		x, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		resp.Body.Close()
		if n := reXMLName.FindSubmatch(x); n != nil {
			se.Name = html.UnescapeString(strings.TrimSpace(string(n[1])))
		}
		if av := reXMLAvatar.FindSubmatch(x); av != nil {
			se.Avatar = strings.TrimSpace(string(av[1]))
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "token": a.sign("ses", se), "id": m[1], "name": se.Name, "avatar": se.Avatar})
}

// POST /api/admin/ban {action: ban|unban|list, key, query, reason}
// A ban blocks a Discord/Steam user from mods, keys, friends and the team server.
// It does NOT touch their files — it only denies access, and it can be lifted.
func (a *App) handleBan(w http.ResponseWriter, r *http.Request, s *Session) {
	var in struct {
		Action string `json:"action"`
		Key    string `json:"key"`
		Query  string `json:"query"`
		Reason string `json:"reason"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&in)
	soc := a.social
	soc.mu.Lock()
	if err := soc.ensureLoaded(); err != nil {
		soc.mu.Unlock()
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	defer soc.mu.Unlock()
	if in.Action == "list" {
		list := []map[string]any{}
		for k, b := range soc.disk.Banned {
			v := soc.userView(k)
			v["reason"], v["at"], v["by"] = b.Reason, b.At, b.By
			list = append(list, v)
		}
		writeJSON(w, 200, map[string]any{"ok": true, "banned": list})
		return
	}
	target := in.Key
	if target == "" && in.Query != "" {
		target = soc.findUser(in.Query)
	}
	if target == "" {
		// allow banning a raw Discord ID that never signed in, so an admin can pre-empt
		q := strings.TrimSpace(in.Query)
		if reDiscordID.MatchString(q) {
			target = "d:" + q
		} else if reSteam64.MatchString(q) {
			target = "s:" + q
		}
	}
	if target == "" {
		fail(w, 404, "USER_NOT_FOUND", in.Query)
		return
	}
	owner := false
	if strings.HasPrefix(target, "d:") {
		if _, ow := a.isAdmin(strings.TrimPrefix(target, "d:")); ow {
			owner = true
		}
	}
	if owner {
		fail(w, 400, "CANNOT_BAN_OWNER", "")
		return
	}
	switch in.Action {
	case "ban":
		soc.disk.Banned[target] = &BanEntry{Reason: clip(in.Reason, 200), By: s.Name, At: time.Now().Unix()}
		// also drop them from everyone's friends and requests
		for k := range soc.disk.Friends {
			soc.disk.Friends[k] = without(soc.disk.Friends[k], target)
		}
		delete(soc.disk.Friends, target)
		for k := range soc.disk.Requests {
			soc.disk.Requests[k] = without(soc.disk.Requests[k], target)
		}
		delete(soc.disk.Requests, target)
		delete(soc.presence, target)
	case "unban":
		delete(soc.disk.Banned, target)
	default:
		fail(w, 400, "BAD_REQUEST", in.Action)
		return
	}
	soc.dirty = true
	writeJSON(w, 200, map[string]any{"ok": true, "user": soc.userView(target)})
}

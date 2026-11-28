// Xenoverse 2 Revamp Launcher — server
// Made by Revamp XV2 Team · Developed by NIX4 & Jenik ContonMods
//
// A small stateless web service meant for Render (free tier is fine).
// Players never talk to this server: their launchers read data/config.json
// straight from GitHub, so it doesn't matter if the server is asleep.
// The server is only used for:
//   - Discord login (OAuth2 code flow; the client secret stays here)
//   - Admin actions (background, news, links, publishing updates), which
//     are written to the GitHub repository (files + Releases).
package main

import (
	"bytes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const configPath = "data/config.json"

// ---------------------------------------------------------------- env

type Env struct {
	Port                string
	PublicURL           string
	SessionSecret       []byte
	SecretsKey          []byte
	DiscordClientID     string
	DiscordClientSecret string
	Admins              map[string]bool
	GitHubToken         string
	Repo                string
	Branch              string
	GitHubAPI           string
	GitHubUploads       string
	RawBase             string
	DiscordAPI          string
	DiscordAuthorize    string
}

func getenv(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func loadEnv() *Env {
	e := &Env{
		Port:                getenv("PORT", "10000"),
		PublicURL:           strings.TrimRight(getenv("PUBLIC_URL", getenv("RENDER_EXTERNAL_URL", "http://localhost:10000")), "/"),
		DiscordClientID:     getenv("DISCORD_CLIENT_ID", ""),
		DiscordClientSecret: getenv("DISCORD_CLIENT_SECRET", ""),
		GitHubToken:         getenv("GITHUB_TOKEN", ""),
		Repo:                strings.Trim(getenv("GITHUB_REPO", ""), "/ "),
		Branch:              getenv("GITHUB_BRANCH", "main"),
		GitHubAPI:           strings.TrimRight(getenv("GITHUB_API", "https://api.github.com"), "/"),
		GitHubUploads:       strings.TrimRight(getenv("GITHUB_UPLOADS", "https://uploads.github.com"), "/"),
		RawBase:             strings.TrimRight(getenv("RAW_BASE", "https://raw.githubusercontent.com"), "/"),
		DiscordAPI:          strings.TrimRight(getenv("DISCORD_API", "https://discord.com/api"), "/"),
		DiscordAuthorize:    getenv("DISCORD_AUTHORIZE_URL", "https://discord.com/oauth2/authorize"),
		Admins:              map[string]bool{},
	}
	for _, id := range regexp.MustCompile(`[\s,;]+`).Split(os.Getenv("ADMIN_DISCORD_IDS"), -1) {
		if id = strings.TrimSpace(id); id != "" {
			e.Admins[id] = true
		}
	}
	secret := os.Getenv("SESSION_SECRET")
	if len(secret) < 16 {
		log.Println("WARNING: SESSION_SECRET is missing or short; using a random one (logins reset on every restart)")
		b := make([]byte, 32)
		rand.Read(b)
		secret = hex.EncodeToString(b)
	}
	e.SessionSecret = []byte(secret)
	sk := sha256.Sum256([]byte("xv2-secrets:" + getenv("SECRETS_KEY", secret)))
	e.SecretsKey = sk[:]
	return e
}

// ---------------------------------------------------------------- config schema

type Release struct {
	Version       string        `json:"version"`
	Date          string        `json:"date"`
	Notes         string        `json:"notes"`
	URL           string        `json:"url"`
	FileName      string        `json:"fileName"`
	Size          int64         `json:"size"`
	SHA256        string        `json:"sha256"`
	Website       string        `json:"website,omitempty"`
	External      bool          `json:"external,omitempty"`
	Encrypted     bool          `json:"encrypted,omitempty"`
	Parts         []ReleasePart `json:"parts,omitempty"`
	InstallerSize int64         `json:"installerSize,omitempty"`
}

type ReleasePart struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
}

// Package = one entry the admin creates (shown under "Versions" in the launcher).
// The admin uploads a file for it and chooses where it gets installed on the
// players' PCs. Allowed roots are limited on purpose (player safety):
//
//	game        -> the Dragon Ball Xenoverse 2 folder
//	xv2appdata  -> %APPDATA%\Bandai Namco Games\DBXV2 (saves/config)
type Package struct {
	ID          string   `json:"id"`
	Type        string   `json:"type"` // files | patcher | x2m | tool | revamp
	Name        string   `json:"name"`
	Label       string   `json:"label"`
	Description string   `json:"description,omitempty"`
	Exe         string   `json:"exe,omitempty"` // tool: program to open, relative to the install folder
	Locked      bool     `json:"locked"`        // needs an access key; uploaded files are encrypted
	Icon        string   `json:"icon,omitempty"`
	Banner      string   `json:"banner,omitempty"` // background image shown when this entry is selected
	Accent      string   `json:"accent,omitempty"`
	IconShape   string   `json:"iconShape,omitempty"` // circle | rounded | square | hexagon | diamond
	Store       bool     `json:"store,omitempty"`     // shown in the Mod Store instead of the sidebar
	Category    string   `json:"category,omitempty"`
	Video       string   `json:"video,omitempty"`
	Gallery     []string `json:"gallery,omitempty"`
	Author      string   `json:"author,omitempty"`
	ComingSoon  bool     `json:"comingSoon,omitempty"` // shows "Coming soon" + a countdown, hides the download
	ReleaseAt   string   `json:"releaseAt,omitempty"`  // RFC3339 (UTC) release date for the countdown // theme colour (#rrggbb)
	Enabled     bool     `json:"enabled"`
	InstallRoot string   `json:"installRoot"`
	InstallPath string   `json:"installPath"`
	Extract     bool     `json:"extract"`
	Playable    bool     `json:"playable"`
	Release     *Release `json:"release"`
	Installer   string   `json:"installer,omitempty"`
	DataFile    string   `json:"dataFile,omitempty"`
	NeedsXv2ins bool     `json:"needsXv2ins,omitempty"`
	ModVersion  string   `json:"modVersion,omitempty"`
}

type News struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	Image  string `json:"image,omitempty"`
	Date   string `json:"date"`
	Author string `json:"author,omitempty"`
}

type Links struct {
	Discord string `json:"discord"`
	YouTube string `json:"youtube"`
	Twitter string `json:"twitter"`
	Website string `json:"website"`
}

type AdminEntry struct {
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"`
	AddedBy string `json:"addedBy,omitempty"`
	Date    string `json:"date,omitempty"`
}

// Theme of the built-in "original game" (vanilla) entry.
type VanillaTheme struct {
	Name        string `json:"name,omitempty"`
	Label       string `json:"label,omitempty"`
	Description string `json:"description,omitempty"`
	Icon        string `json:"icon,omitempty"`
	Banner      string `json:"banner,omitempty"`
	Accent      string `json:"accent,omitempty"`
	IconShape   string `json:"iconShape,omitempty"`
}

type StoreTheme struct {
	Title      string `json:"title,omitempty"`
	Background string `json:"background,omitempty"`
	Accent     string `json:"accent,omitempty"`
}

type Supporter struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Avatar    string            `json:"avatar,omitempty"`
	Tier      string            `json:"tier,omitempty"`
	CharName  string            `json:"charName,omitempty"`
	CharRace  string            `json:"charRace,omitempty"`
	Preset    string            `json:"preset,omitempty"`
	CharImage string            `json:"charImage,omitempty"`
	Note      string            `json:"note,omitempty"`
	Socials   map[string]string `json:"socials,omitempty"`
}

type SupportLink struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Image       string `json:"image,omitempty"`
	Description string `json:"description,omitempty"`
}

// The launcher itself, published from the admin panel. Players' launchers update to it.
type LauncherRelease struct {
	Version  string `json:"version"`
	Date     string `json:"date"`
	Notes    string `json:"notes"`
	URL      string `json:"url"`
	Page     string `json:"page"`
	FileName string `json:"fileName"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
}

type Config struct {
	Schema          int              `json:"schema"`
	UpdatedAt       string           `json:"updatedAt"`
	Server          string           `json:"server"`
	Background      string           `json:"background"`
	Accent          string           `json:"accent,omitempty"`
	DiscordClientID string           `json:"discordClientId"`
	PresenceImage   string           `json:"presenceImage"`
	Links           Links            `json:"links"`
	Vanilla         *VanillaTheme    `json:"vanilla,omitempty"`
	Store           *StoreTheme      `json:"store,omitempty"`
	Supporters      []Supporter      `json:"supporters,omitempty"`
	SupportLinks    []SupportLink    `json:"supportLinks,omitempty"`
	Launcher        *LauncherRelease `json:"launcher,omitempty"`
	Packages        []Package        `json:"packages"`
	News            []News           `json:"news"`
	Admins          []AdminEntry     `json:"admins"`
}

func defaultConfig() Config {
	return Config{Schema: 1, Packages: []Package{}, News: []News{}, Admins: []AdminEntry{}}
}

func normalize(c *Config) {
	if c.Schema == 0 {
		c.Schema = 1
	}
	if c.Packages == nil {
		c.Packages = []Package{}
	}
	if c.News == nil {
		c.News = []News{}
	}
	if c.Admins == nil {
		c.Admins = []AdminEntry{}
	}
}

func packageIndex(c *Config, id string) int {
	for i := range c.Packages {
		if c.Packages[i].ID == id {
			return i
		}
	}
	return -1
}

// ---------------------------------------------------------------- GitHub

var (
	errNotFound = errors.New("not found")
	errConflict = errors.New("conflict")
)

type GH struct {
	env    *Env
	api    *http.Client
	upload *http.Client
}

type ghAsset struct {
	ID                 int64  `json:"id"`
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type ghRelease struct {
	ID      int64     `json:"id"`
	TagName string    `json:"tag_name"`
	HTMLURL string    `json:"html_url"`
	Assets  []ghAsset `json:"assets"`
}

func (g *GH) req(method, u string, body io.Reader, ctype string, length int64, client *http.Client) (*http.Response, error) {
	r, err := http.NewRequest(method, u, body)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+g.env.GitHubToken)
	r.Header.Set("Accept", "application/vnd.github+json")
	r.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	r.Header.Set("User-Agent", "XV2RevampLauncherServer/1.0")
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	if length >= 0 {
		r.ContentLength = length
	}
	return client.Do(r)
}

func ghError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	switch resp.StatusCode {
	case 404:
		return errNotFound
	case 409:
		return errConflict
	}
	return fmt.Errorf("github %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
}

func (g *GH) jsonCall(method, u string, in, out any) error {
	var body io.Reader
	length := int64(-1)
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
		length = int64(len(b))
	}
	ctype := ""
	if in != nil {
		ctype = "application/json"
	}
	resp, err := g.req(method, u, body, ctype, length, g.api)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return ghError(resp)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (g *GH) contentsURL(p string) string {
	return fmt.Sprintf("%s/repos/%s/contents/%s", g.env.GitHubAPI, g.env.Repo, p)
}

func (g *GH) getFile(p string) ([]byte, string, error) {
	var out struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
		SHA      string `json:"sha"`
	}
	if err := g.jsonCall("GET", g.contentsURL(p)+"?ref="+url.QueryEscape(g.env.Branch), nil, &out); err != nil {
		return nil, "", err
	}
	if out.Encoding != "base64" {
		return nil, out.SHA, nil
	}
	data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
	return data, out.SHA, err
}

func (g *GH) putFile(p string, content []byte, sha, message string) (string, error) {
	in := map[string]any{
		"message": message,
		"content": base64.StdEncoding.EncodeToString(content),
		"branch":  g.env.Branch,
	}
	if sha != "" {
		in["sha"] = sha
	}
	var out struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	err := g.jsonCall("PUT", g.contentsURL(p), in, &out)
	if err != nil && strings.Contains(err.Error(), "github 422") && sha != "" {
		err = errConflict
	}
	return out.Commit.SHA, err
}

func (g *GH) releaseByTag(tag string) (*ghRelease, error) {
	var r ghRelease
	err := g.jsonCall("GET", fmt.Sprintf("%s/repos/%s/releases/tags/%s", g.env.GitHubAPI, g.env.Repo, url.PathEscape(tag)), nil, &r)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// createRelease makes a GitHub release. Only launcher releases are marked "latest",
// so github.com/<repo>/releases/latest always points at the newest launcher.
func (g *GH) createRelease(tag, name, body string, latest bool) (*ghRelease, error) {
	var r ghRelease
	err := g.jsonCall("POST", fmt.Sprintf("%s/repos/%s/releases", g.env.GitHubAPI, g.env.Repo), map[string]any{
		"tag_name":         tag,
		"target_commitish": g.env.Branch,
		"name":             name,
		"body":             body,
		"make_latest":      map[bool]string{true: "true", false: "false"}[latest],
	}, &r)
	return &r, err
}

func (g *GH) updateRelease(id int64, name, body string, latest bool) error {
	return g.jsonCall("PATCH", fmt.Sprintf("%s/repos/%s/releases/%d", g.env.GitHubAPI, g.env.Repo, id), map[string]any{
		"name":        name,
		"body":        body,
		"make_latest": map[bool]string{true: "true", false: "false"}[latest],
	}, nil)
}

func (g *GH) deleteAsset(id int64) error {
	return g.jsonCall("DELETE", fmt.Sprintf("%s/repos/%s/releases/assets/%d", g.env.GitHubAPI, g.env.Repo, id), nil, nil)
}

func (g *GH) uploadAsset(releaseID int64, name string, body io.Reader, size int64) (*ghAsset, error) {
	u := fmt.Sprintf("%s/repos/%s/releases/%d/assets?name=%s", g.env.GitHubUploads, g.env.Repo, releaseID, url.QueryEscape(name))
	resp, err := g.req("POST", u, body, "application/octet-stream", size, g.upload)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, ghError(resp)
	}
	var a ghAsset
	return &a, json.NewDecoder(resp.Body).Decode(&a)
}

func (g *GH) rawURL(ref, p string) string {
	return fmt.Sprintf("%s/%s/%s/%s", g.env.RawBase, g.env.Repo, ref, p)
}

// ---------------------------------------------------------------- config store

type Store struct {
	mu      sync.Mutex
	gh      *GH
	env     *Env
	cache   *Config
	cacheAt time.Time
}

func (s *Store) load() (Config, string, error) {
	data, sha, err := s.gh.getFile(configPath)
	if errors.Is(err, errNotFound) {
		c := defaultConfig()
		return c, "", nil
	}
	if err != nil {
		return Config{}, "", err
	}
	var c Config
	if err := json.Unmarshal(data, &c); err != nil {
		return Config{}, "", fmt.Errorf("config.json is not valid JSON: %w", err)
	}
	normalize(&c)
	return c, sha, nil
}

func (s *Store) public(c Config) Config {
	if c.DiscordClientID == "" {
		c.DiscordClientID = s.env.DiscordClientID
	}
	if c.Server == "" {
		c.Server = s.env.PublicURL
	}
	return c
}

func (s *Store) Get() (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache != nil && time.Since(s.cacheAt) < 20*time.Second {
		return s.public(*s.cache), nil
	}
	c, _, err := s.load()
	if err != nil {
		return Config{}, err
	}
	s.cache, s.cacheAt = &c, time.Now()
	return s.public(c), nil
}

func marshalConfig(c Config) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	enc.Encode(c)
	return buf.Bytes()
}

func (s *Store) Update(message string, fn func(*Config) error) (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		c, sha, err := s.load()
		if err != nil {
			return Config{}, err
		}
		if err := fn(&c); err != nil {
			return Config{}, err
		}
		c.Schema = 1
		c.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		if c.Server == "" {
			c.Server = s.env.PublicURL
		}
		if c.DiscordClientID == "" {
			c.DiscordClientID = s.env.DiscordClientID
		}
		_, err = s.gh.putFile(configPath, marshalConfig(c), sha, message)
		if errors.Is(err, errConflict) {
			lastErr = err
			time.Sleep(400 * time.Millisecond)
			continue
		}
		if err != nil {
			return Config{}, err
		}
		s.cache, s.cacheAt = &c, time.Now()
		return s.public(c), nil
	}
	return Config{}, lastErr
}

// ---------------------------------------------------------------- signed tokens

type Session struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username"`
	Avatar   string `json:"avatar"`
	Exp      int64  `json:"exp"`
}

type oauthState struct {
	Port  int    `json:"port"`
	Nonce string `json:"nonce"`
	Exp   int64  `json:"exp"`
}

var b64 = base64.RawURLEncoding

func (a *App) sign(kind string, v any) string {
	payload, _ := json.Marshal(v)
	p := kind + "." + b64.EncodeToString(payload)
	m := hmac.New(sha256.New, a.env.SessionSecret)
	m.Write([]byte(p))
	return p + "." + b64.EncodeToString(m.Sum(nil))
}

func (a *App) verify(kind, tok string, v any) error {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || parts[0] != kind {
		return errors.New("bad token")
	}
	m := hmac.New(sha256.New, a.env.SessionSecret)
	m.Write([]byte(parts[0] + "." + parts[1]))
	sig, err := b64.DecodeString(parts[2])
	if err != nil || !hmac.Equal(sig, m.Sum(nil)) {
		return errors.New("bad signature")
	}
	payload, err := b64.DecodeString(parts[1])
	if err != nil {
		return err
	}
	return json.Unmarshal(payload, v)
}

// ---------------------------------------------------------------- app

type App struct {
	env     *Env
	gh      *GH
	store   *Store
	secrets *SecretStore
	limit   *limiter
	hc      *http.Client
	social  *Social
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func fail(w http.ResponseWriter, status int, code, detail string) {
	if detail != "" {
		log.Printf("error %s: %s", code, detail)
	}
	writeJSON(w, status, map[string]any{"ok": false, "code": code, "detail": detail})
}

func (a *App) sessionFrom(r *http.Request) (*Session, error) {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return nil, errors.New("missing token")
	}
	var s Session
	if err := a.verify("ses", strings.TrimSpace(h[7:]), &s); err != nil {
		return nil, err
	}
	if time.Now().Unix() > s.Exp {
		return nil, errors.New("expired")
	}
	return &s, nil
}

// isAdmin: owners come from ADMIN_DISCORD_IDS on the server (can't be removed
// from the app); admins are added/removed from the launcher and live in config.json.
func (a *App) isAdmin(id string) (admin bool, owner bool) {
	if id == "" {
		return false, false
	}
	if a.env.Admins[id] {
		return true, true
	}
	if a.env.Repo == "" {
		return false, false
	}
	c, err := a.store.Get()
	if err != nil {
		return false, false
	}
	for _, ad := range c.Admins {
		if ad.ID == id {
			return true, false
		}
	}
	return false, false
}

func (a *App) requireAdmin(next func(http.ResponseWriter, *http.Request, *Session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			fail(w, 405, "METHOD", "")
			return
		}
		s, err := a.sessionFrom(r)
		if err != nil {
			fail(w, 401, "NOT_LOGGED_IN", "")
			return
		}
		if a.env.GitHubToken == "" || a.env.Repo == "" {
			fail(w, 500, "SERVER_NOT_READY", "GITHUB_TOKEN / GITHUB_REPO are not set on the server")
			return
		}
		if ok, _ := a.isAdmin(s.ID); !ok {
			fail(w, 403, "NOT_ADMIN", "")
			return
		}
		next(w, r, s)
	}
}

func (a *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "Xenoverse 2 Revamp Launcher server is running.\nMade by Revamp XV2 Team - Developed by NIX4 & Jenik ContonMods\nRepo: %s (%s)\n", a.env.Repo, a.env.Branch)
}

func (a *App) handleConfig(w http.ResponseWriter, r *http.Request) {
	if a.env.Repo == "" {
		fail(w, 500, "SERVER_NOT_READY", "GITHUB_REPO is not set")
		return
	}
	c, err := a.store.Get()
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": c})
}

// ---- Discord OAuth

func (a *App) discordRedirectURI() string { return a.env.PublicURL + "/auth/discord/callback" }

func htmlPage(w http.ResponseWriter, status int, title, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>%s</title><body style="font-family:Segoe UI,Tahoma,sans-serif;background:#060d1f;color:#e8f1ff;display:grid;place-items:center;height:100vh;margin:0"><div style="text-align:center;max-width:520px;padding:24px"><h2>%s</h2><p style="color:#9db6d8">%s</p></div></body>`,
		html.EscapeString(title), html.EscapeString(title), html.EscapeString(msg))
}

func (a *App) handleDiscordLogin(w http.ResponseWriter, r *http.Request) {
	if a.env.DiscordClientID == "" || a.env.DiscordClientSecret == "" {
		htmlPage(w, 500, "Discord login is not configured", "Set DISCORD_CLIENT_ID and DISCORD_CLIENT_SECRET on the server.")
		return
	}
	port, err := strconv.Atoi(r.URL.Query().Get("port"))
	nonce := r.URL.Query().Get("nonce")
	if err != nil || port < 1024 || port > 65535 || len(nonce) < 8 || len(nonce) > 128 {
		htmlPage(w, 400, "Invalid request", "Please start the login from the launcher.")
		return
	}
	state := a.sign("st", oauthState{Port: port, Nonce: nonce, Exp: time.Now().Add(15 * time.Minute).Unix()})
	q := url.Values{}
	q.Set("client_id", a.env.DiscordClientID)
	q.Set("response_type", "code")
	q.Set("redirect_uri", a.discordRedirectURI())
	q.Set("scope", "identify")
	q.Set("state", state)
	q.Set("prompt", "none")
	http.Redirect(w, r, a.env.DiscordAuthorize+"?"+q.Encode(), http.StatusFound)
}

func (a *App) handleDiscordCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var st oauthState
	if err := a.verify("st", q.Get("state"), &st); err != nil || time.Now().Unix() > st.Exp {
		htmlPage(w, 400, "Login expired", "Please try again from the launcher.")
		return
	}
	back := fmt.Sprintf("http://127.0.0.1:%d/auth/discord/done", st.Port)
	if e := q.Get("error"); e != "" {
		http.Redirect(w, r, back+"?error="+url.QueryEscape(e)+"&nonce="+url.QueryEscape(st.Nonce), http.StatusFound)
		return
	}
	form := url.Values{}
	form.Set("client_id", a.env.DiscordClientID)
	form.Set("client_secret", a.env.DiscordClientSecret)
	form.Set("grant_type", "authorization_code")
	form.Set("code", q.Get("code"))
	form.Set("redirect_uri", a.discordRedirectURI())
	resp, err := a.hc.Post(a.env.DiscordAPI+"/oauth2/token", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		htmlPage(w, 502, "Discord is not reachable", err.Error())
		return
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		Error       string `json:"error"`
	}
	json.NewDecoder(resp.Body).Decode(&tok)
	resp.Body.Close()
	if tok.AccessToken == "" {
		htmlPage(w, 400, "Discord login failed", tok.Error)
		return
	}
	req, _ := http.NewRequest("GET", a.env.DiscordAPI+"/users/@me", nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	resp, err = a.hc.Do(req)
	if err != nil {
		htmlPage(w, 502, "Discord is not reachable", err.Error())
		return
	}
	var u struct {
		ID         string `json:"id"`
		Username   string `json:"username"`
		GlobalName string `json:"global_name"`
		Avatar     string `json:"avatar"`
	}
	json.NewDecoder(resp.Body).Decode(&u)
	resp.Body.Close()
	if u.ID == "" {
		htmlPage(w, 400, "Discord login failed", "Could not read your Discord profile.")
		return
	}
	name := u.GlobalName
	if name == "" {
		name = u.Username
	}
	ses := a.sign("ses", Session{ID: u.ID, Name: name, Username: u.Username, Avatar: u.Avatar, Exp: time.Now().Add(30 * 24 * time.Hour).Unix()})
	isAdm, _ := a.isAdmin(u.ID)
	log.Printf("discord login: %s (%s) admin=%v", u.Username, u.ID, isAdm)
	http.Redirect(w, r, back+"?token="+url.QueryEscape(ses)+"&nonce="+url.QueryEscape(st.Nonce), http.StatusFound)
}

func (a *App) handleMe(w http.ResponseWriter, r *http.Request) {
	s, err := a.sessionFrom(r)
	if err != nil {
		fail(w, 401, "NOT_LOGGED_IN", "")
		return
	}
	admin, owner := a.isAdmin(s.ID)
	a.social.mu.Lock()
	a.social.ensureLoaded()
	ban := a.social.disk.Banned[sessKey(s)]
	a.social.mu.Unlock()
	user := map[string]any{"id": s.ID, "name": s.Name, "username": s.Username, "avatar": s.Avatar, "admin": admin && ban == nil, "owner": owner, "exp": s.Exp}
	if ban != nil {
		user["banned"] = true
		user["banReason"] = ban.Reason
	}
	writeJSON(w, 200, map[string]any{"ok": true, "user": user, "owners": a.ownerIDs()})
}

// ---- admin

var imageTypes = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/jpg": ".jpg", "image/webp": ".webp", "image/gif": ".gif"}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (a *App) handleImage(w http.ResponseWriter, r *http.Request, s *Session) {
	ct := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
	ext, ok := imageTypes[ct]
	if !ok {
		fail(w, 400, "BAD_IMAGE", "unsupported image type "+ct)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 15<<20))
	if err != nil || len(data) == 0 {
		fail(w, 400, "IMAGE_TOO_LARGE", "max 15 MB")
		return
	}
	p := "data/images/" + time.Now().UTC().Format("20060102-150405") + "-" + randHex(3) + ext
	commit, err := a.gh.putFile(p, data, "", "Upload image ("+s.Name+")")
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "url": a.gh.rawURL(commit, p)})
}

var reAsset = regexp.MustCompile(`^asset:[a-z_]{1,24}$`)

func validURL(u string) bool {
	if u == "" || reAsset.MatchString(u) {
		return true
	}
	p, err := url.Parse(u)
	return err == nil && (p.Scheme == "https" || p.Scheme == "http") && p.Host != ""
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func (a *App) handleConfigUpdate(w http.ResponseWriter, r *http.Request, s *Session) {
	var in struct {
		Background      *string `json:"background"`
		Accent          *string `json:"accent"`
		DiscordClientID *string `json:"discordClientId"`
		PresenceImage   *string `json:"presenceImage"`
		Links           *Links  `json:"links"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		fail(w, 400, "BAD_REQUEST", err.Error())
		return
	}
	for _, u := range []*string{in.Background, in.PresenceImage} {
		if u != nil && !validURL(strings.TrimSpace(*u)) {
			fail(w, 400, "BAD_URL", *u)
			return
		}
	}
	var accent string
	if in.Accent != nil {
		var ok bool
		if accent, ok = cleanColor(*in.Accent); !ok {
			fail(w, 400, "BAD_COLOR", *in.Accent)
			return
		}
	}
	if in.Links != nil {
		for _, u := range []string{in.Links.Discord, in.Links.YouTube, in.Links.Twitter, in.Links.Website} {
			if !validURL(strings.TrimSpace(u)) {
				fail(w, 400, "BAD_URL", u)
				return
			}
		}
	}
	c, err := a.store.Update("Update launcher settings ("+s.Name+")", func(c *Config) error {
		if in.Background != nil {
			c.Background = strings.TrimSpace(*in.Background)
		}
		if in.Accent != nil {
			c.Accent = accent
		}
		if in.DiscordClientID != nil {
			c.DiscordClientID = clip(*in.DiscordClientID, 32)
		}
		if in.PresenceImage != nil {
			c.PresenceImage = strings.TrimSpace(*in.PresenceImage)
		}
		if in.Links != nil {
			c.Links = Links{Discord: strings.TrimSpace(in.Links.Discord), YouTube: strings.TrimSpace(in.Links.YouTube), Twitter: strings.TrimSpace(in.Links.Twitter), Website: strings.TrimSpace(in.Links.Website)}
		}
		return nil
	})
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": c})
}

func (a *App) handleNewsAdd(w http.ResponseWriter, r *http.Request, s *Session) {
	var in News
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		fail(w, 400, "BAD_REQUEST", err.Error())
		return
	}
	in.Title, in.Body, in.Image = clip(in.Title, 140), clip(in.Body, 6000), strings.TrimSpace(in.Image)
	if in.Title == "" {
		fail(w, 400, "NEWS_TITLE_REQUIRED", "")
		return
	}
	if !validURL(in.Image) {
		fail(w, 400, "BAD_URL", in.Image)
		return
	}
	in.ID = time.Now().UTC().Format("20060102150405") + randHex(2)
	in.Date = time.Now().UTC().Format("2006-01-02")
	in.Author = s.Name
	c, err := a.store.Update("Post news: "+in.Title, func(c *Config) error {
		c.News = append([]News{in}, c.News...)
		if len(c.News) > 50 {
			c.News = c.News[:50]
		}
		return nil
	})
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": c})
}

func (a *App) handleNewsDelete(w http.ResponseWriter, r *http.Request, s *Session) {
	var in struct {
		ID string `json:"id"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
	c, err := a.store.Update("Delete news ("+s.Name+")", func(c *Config) error {
		out := c.News[:0]
		for _, n := range c.News {
			if n.ID != in.ID {
				out = append(out, n)
			}
		}
		c.News = out
		return nil
	})
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": c})
}

var (
	reTag  = regexp.MustCompile(`[^0-9A-Za-z._-]+`)
	reFile = regexp.MustCompile(`[^0-9A-Za-z._()\[\] -]+`)
)

func decodeNotes(v string) string {
	if v == "" {
		return ""
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(v); err == nil {
			return string(b)
		}
	}
	return ""
}

// POST /api/admin/release?package=ID&version=1.0&name=file.zip[&link=https://...]
// Body: the file (streamed straight to GitHub Releases), or empty when link is used.
// Headers: X-Notes-B64 (base64 UTF-8 release notes), X-Website (optional URL)
func (a *App) handleRelease(w http.ResponseWriter, r *http.Request, s *Session) {
	q := r.URL.Query()
	pkgID := q.Get("package")
	version := clip(q.Get("version"), 40)
	notes := clip(decodeNotes(r.Header.Get("X-Notes-B64")), 8000)
	website := strings.TrimSpace(r.Header.Get("X-Website"))
	link := strings.TrimSpace(q.Get("link"))
	name := strings.TrimSpace(reFile.ReplaceAllString(q.Get("name"), "_"))
	drain := func() { io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20)) }
	cfg, err := a.store.Get()
	if err != nil {
		drain()
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	pi := packageIndex(&cfg, pkgID)
	if pi < 0 {
		drain()
		fail(w, 404, "PACKAGE_NOT_FOUND", pkgID)
		return
	}
	pkg := cfg.Packages[pi]
	if version == "" {
		drain()
		fail(w, 400, "VERSION_REQUIRED", "")
		return
	}
	if !validURL(website) || !validURL(link) {
		drain()
		fail(w, 400, "BAD_URL", "")
		return
	}
	if name == "" {
		name = reTag.ReplaceAllString(pkg.Name, "-") + "-" + reTag.ReplaceAllString(version, "_") + ".zip"
	}
	rel := Release{Version: version, Date: time.Now().UTC().Format("2006-01-02"), Notes: notes, Website: website, FileName: name}
	if link != "" && pkg.Locked {
		fail(w, 400, "LOCKED_NEEDS_UPLOAD", "")
		return
	}
	if link != "" {
		rel.URL, rel.External = link, true
	} else {
		if r.ContentLength <= 0 {
			fail(w, 400, "UPLOAD_EMPTY", "Content-Length is required")
			return
		}
		tag := "pkg-" + pkg.ID + "-v" + reTag.ReplaceAllString(version, "_")
		ghr, err := a.gh.releaseByTag(tag)
		if err == nil && ghr == nil {
			title := pkg.Name
			if pkg.Label != "" {
				title += " (" + pkg.Label + ")"
			}
			ghr, err = a.gh.createRelease(tag, title+" v"+version, notes, false)
		}
		if err != nil {
			drain()
			fail(w, 502, "GITHUB_ERROR", err.Error())
			return
		}
		for _, as := range ghr.Assets {
			if strings.EqualFold(as.Name, name) {
				a.gh.deleteAsset(as.ID)
			}
		}
		h := sha256.New()
		var src io.Reader = r.Body
		var ck ContentKey
		if pkg.Locked {
			var stream cipher.Stream
			ck, stream = newEncryption()
			src = &cipher.StreamReader{S: stream, R: r.Body}
			rel.Encrypted = true
		}
		log.Printf("uploading %s (%d bytes, encrypted=%v) to release %s", name, r.ContentLength, pkg.Locked, tag)
		asset, err := a.gh.uploadAsset(ghr.ID, name, io.TeeReader(src, h), r.ContentLength)
		if err != nil {
			fail(w, 502, "UPLOAD_FAILED", err.Error())
			return
		}
		rel.URL, rel.Size, rel.SHA256 = asset.BrowserDownloadURL, asset.Size, hex.EncodeToString(h.Sum(nil))
		if rel.Size == 0 {
			rel.Size = r.ContentLength
		}
		if pkg.Locked {
			if _, err := a.secrets.Update("Store content key for "+pkg.ID+" v"+version, func(sec *Secrets) error {
				sec.ContentKeys[contentKeyID(pkg.ID, version)] = ck
				return nil
			}); err != nil {
				fail(w, 502, "GITHUB_ERROR", err.Error())
				return
			}
		}
	}
	c, err := a.store.Update(fmt.Sprintf("Publish %s v%s (%s)", pkg.Name, version, s.Name), func(c *Config) error {
		i := packageIndex(c, pkgID)
		if i < 0 {
			return errors.New("package was deleted")
		}
		c.Packages[i].Release = &rel
		return nil
	})
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": c, "release": rel})
}

var installRoots = map[string]bool{"game": true, "xv2appdata": true}

// cleanInstallPath keeps a relative sub-folder like "data/ui" — no drive letters, no "..".
func cleanInstallPath(p string) (string, bool) {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	parts := []string{}
	for _, seg := range strings.Split(p, "/") {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." || strings.ContainsAny(seg, ":*?\"<>|") {
			return "", false
		}
		parts = append(parts, seg)
	}
	return strings.Join(parts, "/"), true
}

var reSlug = regexp.MustCompile(`[^a-z0-9]+`)

// POST /api/admin/package/save — create (no id) or edit a package.
func (a *App) handlePackageSave(w http.ResponseWriter, r *http.Request, s *Session) {
	var in struct {
		ID          string   `json:"id"`
		Type        string   `json:"type"`
		Name        string   `json:"name"`
		Label       string   `json:"label"`
		Description string   `json:"description"`
		Exe         string   `json:"exe"`
		Locked      *bool    `json:"locked"`
		Icon        string   `json:"icon"`
		Banner      string   `json:"banner"`
		Accent      string   `json:"accent"`
		ComingSoon  *bool    `json:"comingSoon"`
		ReleaseAt   string   `json:"releaseAt"`
		IconShape   string   `json:"iconShape"`
		Store       *bool    `json:"store"`
		Category    string   `json:"category"`
		Video       string   `json:"video"`
		Gallery     []string `json:"gallery"`
		Author      string   `json:"author"`
		Enabled     *bool    `json:"enabled"`
		InstallRoot string   `json:"installRoot"`
		InstallPath string   `json:"installPath"`
		Extract     *bool    `json:"extract"`
		Playable    *bool    `json:"playable"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		fail(w, 400, "BAD_REQUEST", err.Error())
		return
	}
	in.Name, in.Label, in.Description = clip(in.Name, 48), clip(in.Label, 24), clip(in.Description, 600)
	if in.Name == "" {
		fail(w, 400, "NAME_REQUIRED", "")
		return
	}
	switch in.Type {
	case "", "files":
		in.Type = "files"
	case "patcher":
		in.InstallRoot, in.InstallPath = "game", ""
	case "x2m", "tool", "revamp":
	default:
		fail(w, 400, "BAD_TYPE", in.Type)
		return
	}
	exe, ok := cleanInstallPath(in.Exe)
	if !ok || (exe != "" && !strings.HasSuffix(strings.ToLower(exe), ".exe")) {
		fail(w, 400, "BAD_EXE", in.Exe)
		return
	}
	if in.InstallRoot == "" {
		in.InstallRoot = "game"
	}
	if !installRoots[in.InstallRoot] {
		fail(w, 400, "BAD_INSTALL_PATH", in.InstallRoot)
		return
	}
	ip, ok := cleanInstallPath(in.InstallPath)
	if !ok {
		fail(w, 400, "BAD_INSTALL_PATH", in.InstallPath)
		return
	}
	if !validURL(strings.TrimSpace(in.Icon)) || !validURL(strings.TrimSpace(in.Banner)) {
		fail(w, 400, "BAD_URL", "")
		return
	}
	accent, ok := cleanColor(in.Accent)
	if !ok {
		fail(w, 400, "BAD_COLOR", in.Accent)
		return
	}
	if !validURL(strings.TrimSpace(in.Video)) {
		fail(w, 400, "BAD_URL", in.Video)
		return
	}
	gallery := []string{}
	for _, g := range in.Gallery {
		if g = strings.TrimSpace(g); g != "" && validURL(g) && len(gallery) < 12 {
			gallery = append(gallery, g)
		}
	}
	releaseAt := strings.TrimSpace(in.ReleaseAt)
	if releaseAt != "" {
		t, err := time.Parse(time.RFC3339, releaseAt)
		if err != nil {
			fail(w, 400, "BAD_DATE", releaseAt)
			return
		}
		releaseAt = t.UTC().Format(time.RFC3339)
	}
	var saved Package
	c, err := a.store.Update("Save package "+in.Name+" ("+s.Name+")", func(c *Config) error {
		i := -1
		if in.ID != "" {
			if i = packageIndex(c, in.ID); i < 0 {
				return errors.New("PACKAGE_NOT_FOUND")
			}
		} else {
			base := strings.Trim(reSlug.ReplaceAllString(strings.ToLower(in.Name+" "+in.Label), "-"), "-")
			if base == "" {
				base = "pkg"
			}
			if len(base) > 32 {
				base = base[:32]
			}
			id := base
			for n := 2; packageIndex(c, id) >= 0; n++ {
				id = fmt.Sprintf("%s-%d", base, n)
			}
			c.Packages = append(c.Packages, Package{ID: id, Enabled: true, Extract: true, Playable: true})
			i = len(c.Packages) - 1
		}
		p := &c.Packages[i]
		p.Type, p.Exe = in.Type, exe
		if in.Locked != nil {
			p.Locked = *in.Locked
		}
		p.Name, p.Label, p.Description = in.Name, in.Label, in.Description
		p.Icon, p.Banner, p.Accent = strings.TrimSpace(in.Icon), strings.TrimSpace(in.Banner), accent
		if in.ComingSoon != nil {
			p.ComingSoon = *in.ComingSoon
		}
		p.ReleaseAt = releaseAt
		p.IconShape = cleanShape(in.IconShape)
		if in.Store != nil {
			p.Store = *in.Store
		}
		p.Category, p.Video, p.Gallery, p.Author = clip(in.Category, 24), strings.TrimSpace(in.Video), gallery, clip(in.Author, 48)
		p.InstallRoot, p.InstallPath = in.InstallRoot, ip
		if in.Enabled != nil {
			p.Enabled = *in.Enabled
		}
		if in.Extract != nil {
			p.Extract = *in.Extract
		}
		if in.Playable != nil {
			p.Playable = *in.Playable
		}
		switch p.Type {
		case "patcher":
			p.Extract, p.Playable = true, false
		case "x2m":
			p.Extract, p.Playable = false, false
		case "tool":
			p.Playable = false
		}
		saved = *p
		return nil
	})
	if err != nil {
		if err.Error() == "PACKAGE_NOT_FOUND" {
			fail(w, 404, "PACKAGE_NOT_FOUND", in.ID)
			return
		}
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": c, "package": saved})
}

// POST /api/admin/package/delete {"id":"..."}
func (a *App) handlePackageDelete(w http.ResponseWriter, r *http.Request, s *Session) {
	var in struct {
		ID string `json:"id"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
	c, err := a.store.Update("Delete package "+in.ID+" ("+s.Name+")", func(c *Config) error {
		out := []Package{}
		for _, p := range c.Packages {
			if p.ID != in.ID {
				out = append(out, p)
			}
		}
		c.Packages = out
		return nil
	})
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": c})
}

// POST /api/admin/package/move {"id":"...","dir":-1|1} — reorder in the sidebar.
func (a *App) handlePackageMove(w http.ResponseWriter, r *http.Request, s *Session) {
	var in struct {
		ID  string `json:"id"`
		Dir int    `json:"dir"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
	c, err := a.store.Update("Reorder packages ("+s.Name+")", func(c *Config) error {
		i := packageIndex(c, in.ID)
		j := i + in.Dir
		if i >= 0 && j >= 0 && j < len(c.Packages) && (in.Dir == 1 || in.Dir == -1) {
			c.Packages[i], c.Packages[j] = c.Packages[j], c.Packages[i]
		}
		return nil
	})
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": c})
}

func (a *App) ownerIDs() []string {
	out := []string{}
	for id := range a.env.Admins {
		out = append(out, id)
	}
	return out
}

var reSnowflake = regexp.MustCompile(`^[0-9]{15,21}$`)

// POST /api/admin/admins {"add":"123...","name":"optional"} or {"remove":"123..."}
func (a *App) handleAdmins(w http.ResponseWriter, r *http.Request, s *Session) {
	var in struct {
		Add    string `json:"add"`
		Name   string `json:"name"`
		Remove string `json:"remove"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		fail(w, 400, "BAD_REQUEST", err.Error())
		return
	}
	in.Add, in.Remove = strings.TrimSpace(in.Add), strings.TrimSpace(in.Remove)
	if in.Add != "" && !reSnowflake.MatchString(in.Add) {
		fail(w, 400, "BAD_DISCORD_ID", in.Add)
		return
	}
	if in.Remove != "" && a.env.Admins[in.Remove] {
		fail(w, 400, "CANNOT_REMOVE_OWNER", in.Remove)
		return
	}
	msg := "Add admin " + in.Add
	if in.Add == "" {
		msg = "Remove admin " + in.Remove
	}
	c, err := a.store.Update(msg+" ("+s.Name+")", func(c *Config) error {
		out := []AdminEntry{}
		for _, ad := range c.Admins {
			if ad.ID != in.Remove && ad.ID != in.Add {
				out = append(out, ad)
			}
		}
		if in.Add != "" && !a.env.Admins[in.Add] {
			out = append(out, AdminEntry{ID: in.Add, Name: clip(in.Name, 40), AddedBy: s.Name, Date: time.Now().UTC().Format("2006-01-02")})
		}
		c.Admins = out
		return nil
	})
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": c, "owners": a.ownerIDs()})
}

// POST /api/admin/release/remove {"package":"..."} — unpublish the current file.
func (a *App) handleReleaseRemove(w http.ResponseWriter, r *http.Request, s *Session) {
	var in struct {
		Package string `json:"package"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
	c, err := a.store.Update("Unpublish "+in.Package+" ("+s.Name+")", func(c *Config) error {
		if i := packageIndex(c, in.Package); i >= 0 {
			c.Packages[i].Release = nil
		}
		return nil
	})
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": c})
}

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		h.ServeHTTP(w, r)
		if r.URL.Path != "/healthz" {
			log.Printf("%s %s (%s)", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
		}
	})
}

func main() {
	env := loadEnv()
	gh := &GH{env: env, api: &http.Client{Timeout: 45 * time.Second}, upload: &http.Client{}}
	app := &App{env: env, gh: gh, store: &Store{gh: gh, env: env}, secrets: &SecretStore{gh: gh, key: env.SecretsKey},
		limit: &limiter{fail: map[string][]time.Time{}}, hc: &http.Client{Timeout: 20 * time.Second}}
	app.social = newSocial(app)

	mux := http.NewServeMux()
	mux.HandleFunc("/", app.handleIndex)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })
	mux.HandleFunc("/api/config", app.handleConfig)
	mux.HandleFunc("/api/me", app.handleMe)
	mux.HandleFunc("/auth/discord/login", app.handleDiscordLogin)
	mux.HandleFunc("/auth/discord/callback", app.handleDiscordCallback)
	mux.HandleFunc("/api/admin/image", app.requireAdmin(app.handleImage))
	mux.HandleFunc("/api/admin/config", app.requireAdmin(app.handleConfigUpdate))
	mux.HandleFunc("/api/admin/news", app.requireAdmin(app.handleNewsAdd))
	mux.HandleFunc("/api/admin/news/delete", app.requireAdmin(app.handleNewsDelete))
	mux.HandleFunc("/api/admin/release", app.requireAdmin(app.handleRelease))
	mux.HandleFunc("/api/admin/release-part", app.requireAdmin(app.handleReleasePart))
	mux.HandleFunc("/api/admin/release-finish", app.requireAdmin(app.handleReleaseFinish))
	mux.HandleFunc("/api/admin/release/remove", app.requireAdmin(app.handleReleaseRemove))
	mux.HandleFunc("/api/admin/admins", app.requireAdmin(app.handleAdmins))
	mux.HandleFunc("/api/admin/package/save", app.requireAdmin(app.handlePackageSave))
	mux.HandleFunc("/api/admin/package/delete", app.requireAdmin(app.handlePackageDelete))
	mux.HandleFunc("/api/admin/package/move", app.requireAdmin(app.handlePackageMove))
	mux.HandleFunc("/api/admin/keys/create", app.requireAdmin(app.handleKeysCreate))
	mux.HandleFunc("/api/admin/keys/list", app.requireAdmin(app.handleKeysList))
	mux.HandleFunc("/api/admin/keys/edit", app.requireAdmin(app.handleKeysEdit))
	mux.HandleFunc("/api/keys/content", app.handleKeyContent)
	mux.HandleFunc("/api/admin/vanilla", app.requireAdmin(app.handleVanilla))
	mux.HandleFunc("/api/admin/store", app.requireAdmin(app.handleStoreTheme))
	mux.HandleFunc("/api/admin/supporters", app.requireAdmin(app.handleSupporters))
	mux.HandleFunc("/api/admin/ban", app.requireAdmin(app.handleBan))
	mux.HandleFunc("/api/admin/content-key", app.requireAdmin(app.handleAdminContentKey))
	mux.HandleFunc("/api/auth/steam", app.handleSteamVerify)
	mux.HandleFunc("/api/social/sync", app.requireUser(app.handleSocialSync))
	mux.HandleFunc("/api/social/friend", app.requireUser(app.handleSocialFriend))
	mux.HandleFunc("/api/social/invite", app.requireUser(app.handleSocialInvite))
	mux.HandleFunc("/api/social/manifest/put", app.requireUser(app.handleManifestPut))
	mux.HandleFunc("/api/social/manifest/get", app.requireUser(app.handleManifestGet))
	mux.HandleFunc("/api/social/transfer/request", app.requireUser(app.handleTransferRequest))
	mux.HandleFunc("/api/social/transfer/recv", app.requireUser(app.handleTransferRecv))
	mux.HandleFunc("/api/social/transfer/send", app.requireUser(app.handleTransferSend))
	mux.HandleFunc("/api/admin/launcher", app.requireAdmin(app.handleLauncherPublish))
	mux.HandleFunc("/download", app.handleDownload)

	log.Printf("XV2 Revamp server on :%s  public=%s  repo=%s@%s  admins=%d", env.Port, env.PublicURL, env.Repo, env.Branch, len(env.Admins))
	srv := &http.Server{Addr: ":" + env.Port, Handler: logRequests(mux), ReadHeaderTimeout: 20 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

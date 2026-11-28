package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var reColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// cleanColor accepts "" (= default theme) or #rrggbb.
func cleanColor(c string) (string, bool) {
	c = strings.TrimSpace(c)
	if c == "" {
		return "", true
	}
	if !reColor.MatchString(c) {
		return "", false
	}
	return strings.ToLower(c), true
}

// POST /api/admin/vanilla {name,label,description,icon,banner,accent} — theme of the original game entry.
func (a *App) handleVanilla(w http.ResponseWriter, r *http.Request, s *Session) {
	var in VanillaTheme
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		fail(w, 400, "BAD_REQUEST", err.Error())
		return
	}
	in.Name, in.Label, in.Description = clip(in.Name, 48), clip(in.Label, 24), clip(in.Description, 600)
	in.Icon, in.Banner = strings.TrimSpace(in.Icon), strings.TrimSpace(in.Banner)
	if !validURL(in.Icon) || !validURL(in.Banner) {
		fail(w, 400, "BAD_URL", "")
		return
	}
	acc, ok := cleanColor(in.Accent)
	if !ok {
		fail(w, 400, "BAD_COLOR", in.Accent)
		return
	}
	in.Accent = acc
	in.IconShape = cleanShape(in.IconShape)
	c, err := a.store.Update("Update original game theme ("+s.Name+")", func(c *Config) error {
		if in == (VanillaTheme{}) {
			c.Vanilla = nil
		} else {
			v := in
			c.Vanilla = &v
		}
		return nil
	})
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": c})
}

var reVersion = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,3}$`)

const launcherAssetName = "Xenoverse-2-Revamp-Launcher.exe"

func launcherReleaseBody(version, notes string) string {
	var b strings.Builder
	if strings.TrimSpace(notes) != "" {
		b.WriteString(strings.TrimSpace(notes))
		b.WriteString("\n\n---\n\n")
	}
	fmt.Fprintf(&b, "## Xenoverse 2 Revamp Launcher v%s\n\n", version)
	b.WriteString("**تحميل:** حمّل الملف `" + launcherAssetName + "` من الأسفل (Assets) وشغّله. تقدر تحطه في أي مكان، أو جنب `START.exe` في مجلد اللعبة.\n\n")
	b.WriteString("إذا طلعت لك نافذة **Windows protected your PC** اضغط **More info** ثم **Run anyway** (اللانشر غير موقّع رقمياً).\n\n")
	b.WriteString("**Download:** get `" + launcherAssetName + "` from Assets below and run it. If Windows SmartScreen shows *Windows protected your PC*, click **More info → Run anyway** (the launcher isn't code-signed).\n\n")
	b.WriteString("Already have the launcher? It updates itself automatically.\n\n")
	b.WriteString("Made by and all rights reserved to **Revamp XV2 Team** · Developed by **NIX4** & **Jenik ContonMods**\n")
	return b.String()
}

// POST /api/admin/launcher?version=1.1.0   body: the launcher .exe   header X-Notes-B64
// Publishes the launcher as the "latest" GitHub release; players' launchers update to it.
func (a *App) handleLauncherPublish(w http.ResponseWriter, r *http.Request, s *Session) {
	drain := func() { io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20)) }
	version := strings.TrimPrefix(strings.TrimSpace(r.URL.Query().Get("version")), "v")
	notes := clip(decodeNotes(r.Header.Get("X-Notes-B64")), 8000)
	if !reVersion.MatchString(version) {
		drain()
		fail(w, 400, "VERSION_REQUIRED", version)
		return
	}
	if r.ContentLength <= 0 || r.ContentLength > 300<<20 {
		drain()
		fail(w, 400, "UPLOAD_EMPTY", "Content-Length is required (max 300 MB)")
		return
	}
	tag := "launcher-v" + version
	title := "Xenoverse 2 Revamp Launcher v" + version
	body := launcherReleaseBody(version, notes)
	ghr, err := a.gh.releaseByTag(tag)
	if err == nil && ghr == nil {
		ghr, err = a.gh.createRelease(tag, title, body, true)
	} else if err == nil {
		err = a.gh.updateRelease(ghr.ID, title, body, true)
	}
	if err != nil {
		drain()
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	for _, as := range ghr.Assets {
		if strings.EqualFold(as.Name, launcherAssetName) {
			a.gh.deleteAsset(as.ID)
		}
	}
	h := sha256.New()
	log.Printf("uploading launcher v%s (%d bytes)", version, r.ContentLength)
	asset, err := a.gh.uploadAsset(ghr.ID, launcherAssetName, io.TeeReader(r.Body, h), r.ContentLength)
	if err != nil {
		fail(w, 502, "UPLOAD_FAILED", err.Error())
		return
	}
	rel := LauncherRelease{Version: version, Date: time.Now().UTC().Format("2006-01-02"), Notes: notes, URL: asset.BrowserDownloadURL,
		Page: ghr.HTMLURL, FileName: launcherAssetName, Size: asset.Size, SHA256: hex.EncodeToString(h.Sum(nil))}
	if rel.Size == 0 {
		rel.Size = r.ContentLength
	}
	c, err := a.store.Update(fmt.Sprintf("Publish launcher v%s (%s)", version, s.Name), func(c *Config) error {
		c.Launcher = &rel
		return nil
	})
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": c, "launcher": rel, "share": a.shareLink()})
}

// shareLink is the permanent download link for friends (always the newest launcher).
func (a *App) shareLink() string {
	return fmt.Sprintf("https://github.com/%s/releases/latest/download/%s", a.env.Repo, launcherAssetName)
}

// GET /download → newest launcher (handy short link on the server too).
func (a *App) handleDownload(w http.ResponseWriter, r *http.Request) {
	c, err := a.store.Get()
	if err == nil && c.Launcher != nil && c.Launcher.URL != "" {
		http.Redirect(w, r, c.Launcher.URL, http.StatusFound)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("https://github.com/%s/releases/latest", a.env.Repo), http.StatusFound)
}

var iconShapes = map[string]bool{"circle": true, "rounded": true, "square": true, "hexagon": true, "diamond": true, "shield": true}

func cleanShape(s string) string {
	if iconShapes[s] && s != "circle" {
		return s
	}
	return ""
}

// POST /api/admin/store {title, background, accent} — look of the Mod Store tab.
func (a *App) handleStoreTheme(w http.ResponseWriter, r *http.Request, s *Session) {
	var in StoreTheme
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		fail(w, 400, "BAD_REQUEST", err.Error())
		return
	}
	in.Title, in.Background = clip(in.Title, 48), strings.TrimSpace(in.Background)
	if !validURL(in.Background) {
		fail(w, 400, "BAD_URL", in.Background)
		return
	}
	acc, ok := cleanColor(in.Accent)
	if !ok {
		fail(w, 400, "BAD_COLOR", in.Accent)
		return
	}
	in.Accent = acc
	c, err := a.store.Update("Update Mod Store look ("+s.Name+")", func(c *Config) error {
		if in == (StoreTheme{}) {
			c.Store = nil
		} else {
			v := in
			c.Store = &v
		}
		return nil
	})
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": c})
}

var socialKeys = map[string]bool{"discord": true, "youtube": true, "twitter": true, "tiktok": true, "instagram": true, "twitch": true, "kick": true, "website": true}

// POST /api/admin/supporters {supporters:[...], supportLinks:[...]} — replaces both lists.
func (a *App) handleSupporters(w http.ResponseWriter, r *http.Request, s *Session) {
	var in struct {
		Supporters   []Supporter   `json:"supporters"`
		SupportLinks []SupportLink `json:"supportLinks"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&in); err != nil {
		fail(w, 400, "BAD_REQUEST", err.Error())
		return
	}
	if len(in.Supporters) > 200 || len(in.SupportLinks) > 12 {
		fail(w, 400, "BAD_REQUEST", "too many")
		return
	}
	sup := []Supporter{}
	for _, x := range in.Supporters {
		x.Name, x.Tier, x.CharName, x.CharRace, x.Preset, x.Note = clip(x.Name, 48), clip(x.Tier, 24), clip(x.CharName, 48), clip(x.CharRace, 32), clip(x.Preset, 64), clip(x.Note, 300)
		x.Avatar, x.CharImage = strings.TrimSpace(x.Avatar), strings.TrimSpace(x.CharImage)
		if x.Name == "" {
			continue
		}
		if !validURL(x.Avatar) || !validURL(x.CharImage) {
			fail(w, 400, "BAD_URL", x.Name)
			return
		}
		soc := map[string]string{}
		for k, v := range x.Socials {
			if v = strings.TrimSpace(v); socialKeys[k] && v != "" {
				if !validURL(v) {
					fail(w, 400, "BAD_URL", v)
					return
				}
				soc[k] = v
			}
		}
		x.Socials = soc
		if x.ID == "" {
			x.ID = randHex(4)
		}
		sup = append(sup, x)
	}
	links := []SupportLink{}
	for _, l := range in.SupportLinks {
		l.Name, l.Description, l.URL, l.Image = clip(l.Name, 48), clip(l.Description, 300), strings.TrimSpace(l.URL), strings.TrimSpace(l.Image)
		if l.Name == "" {
			continue
		}
		if !validURL(l.URL) || !validURL(l.Image) {
			fail(w, 400, "BAD_URL", l.Name)
			return
		}
		if l.ID == "" {
			l.ID = randHex(4)
		}
		links = append(links, l)
	}
	c, err := a.store.Update("Update supporters ("+s.Name+")", func(c *Config) error {
		c.Supporters, c.SupportLinks = sup, links
		return nil
	})
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": c})
}

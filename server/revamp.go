package main

// Multi-part release support, used by large installer-driven packages (type
// "revamp") whose payload is bigger than GitHub's 2 GiB per-asset limit.
//
// The admin's launcher splits the payload into parts, encrypts them itself
// (one continuous AES-256-CTR stream, using a content key it allocates with
// POST /api/admin/content-key?create=1), uploads each part here, then calls finish
// to record the ordered part list on the package's Release. The server never
// re-encrypts a part: it just stores the bytes as a release asset.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

func releaseTag(pkgID, version string) string {
	return "pkg-" + pkgID + "-v" + reTag.ReplaceAllString(version, "_")
}

// POST /api/admin/release-part?package=&version=&name=  (body = raw part bytes)
// Uploads one part as a release asset. Creates the release on first part.
func (a *App) handleReleasePart(w http.ResponseWriter, r *http.Request, s *Session) {
	q := r.URL.Query()
	pkgID := q.Get("package")
	version := clip(q.Get("version"), 40)
	name := strings.TrimSpace(reFile.ReplaceAllString(q.Get("name"), "_"))
	drain := func() { io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20)) }
	if version == "" || name == "" {
		drain()
		fail(w, 400, "BAD_REQUEST", "version and name required")
		return
	}
	if r.ContentLength <= 0 {
		fail(w, 400, "UPLOAD_EMPTY", "Content-Length is required")
		return
	}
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
	tag := releaseTag(pkg.ID, version)
	ghr, err := a.gh.releaseByTag(tag)
	if err == nil && ghr == nil {
		title := pkg.Name
		if pkg.Label != "" {
			title += " (" + pkg.Label + ")"
		}
		ghr, err = a.gh.createRelease(tag, title+" v"+version, "", false)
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
	asset, err := a.gh.uploadAsset(ghr.ID, name, io.TeeReader(r.Body, h), r.ContentLength)
	if err != nil {
		fail(w, 502, "UPLOAD_FAILED", err.Error())
		return
	}
	size := asset.Size
	if size == 0 {
		size = r.ContentLength
	}
	writeJSON(w, 200, map[string]any{"ok": true, "url": asset.BrowserDownloadURL, "size": size, "sha256": hex.EncodeToString(h.Sum(nil))})
}

// POST /api/admin/release-finish?package=&version=  (JSON body)
// Records the ordered part list + installer metadata on the package's Release.
func (a *App) handleReleaseFinish(w http.ResponseWriter, r *http.Request, s *Session) {
	q := r.URL.Query()
	pkgID := q.Get("package")
	version := clip(q.Get("version"), 40)
	var in struct {
		Parts         []ReleasePart `json:"parts"`
		InstallerSize int64         `json:"installerSize"`
		Installer     string        `json:"installer"`
		DataFile      string        `json:"dataFile"`
		ModVersion    string        `json:"modVersion"`
		NeedsXv2ins   bool          `json:"needsXv2ins"`
		Encrypted     bool          `json:"encrypted"`
		SHA256        string        `json:"sha256"`
		FileName      string        `json:"fileName"`
		Notes         string        `json:"notes"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		fail(w, 400, "BAD_REQUEST", err.Error())
		return
	}
	if version == "" || len(in.Parts) == 0 {
		fail(w, 400, "BAD_REQUEST", "version and parts required")
		return
	}
	var total int64
	for _, p := range in.Parts {
		if p.URL == "" || p.Size <= 0 {
			fail(w, 400, "BAD_PART", "")
			return
		}
		total += p.Size
	}
	rel := Release{
		Version: version, Date: time.Now().UTC().Format("2006-01-02"),
		Notes: clip(in.Notes, 8000), FileName: clip(in.FileName, 120),
		Size: total, SHA256: in.SHA256, Encrypted: in.Encrypted,
		Parts: in.Parts, InstallerSize: in.InstallerSize,
	}
	if len(rel.Parts) > 0 {
		rel.URL = rel.Parts[0].URL
	}
	c, err := a.store.Update(fmt.Sprintf("Publish multi-part %s v%s (%s)", pkgID, version, s.Name), func(c *Config) error {
		i := packageIndex(c, pkgID)
		if i < 0 {
			return errors.New("PACKAGE_NOT_FOUND")
		}
		p := &c.Packages[i]
		p.Release = &rel
		if in.Installer != "" {
			if iexe, ok := cleanInstallPath(in.Installer); ok {
				p.Installer = iexe
			}
		}
		if in.DataFile != "" {
			if df, ok := cleanInstallPath(in.DataFile); ok {
				p.DataFile = df
			}
		}
		p.NeedsXv2ins = in.NeedsXv2ins
		if in.ModVersion != "" {
			p.ModVersion = clip(in.ModVersion, 48)
		}
		return nil
	})
	if err != nil {
		if err.Error() == "PACKAGE_NOT_FOUND" {
			fail(w, 404, "PACKAGE_NOT_FOUND", pkgID)
			return
		}
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": c, "release": rel})
}

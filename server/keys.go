package main

// Access keys for locked packages.
//
// Files of a locked package are encrypted (AES-256-CTR) while they are streamed
// to GitHub, so the public download link is useless without the content key.
// The content keys and the access keys live in data/secrets.bin, which is
// encrypted with SECRETS_KEY (AES-256-GCM) before it is committed.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const secretsPath = "data/secrets.bin"

type AccessKey struct {
	Key        string   `json:"key"`
	Package    string   `json:"package"`
	Note       string   `json:"note"`
	MaxDevices int      `json:"maxDevices"`
	Devices    []string `json:"devices"`
	Created    string   `json:"created"`
	CreatedBy  string   `json:"createdBy"`
	Revoked    bool     `json:"revoked"`
	LastUsed   string   `json:"lastUsed,omitempty"`
}

type ContentKey struct {
	Key string `json:"key"`
	IV  string `json:"iv"`
}

type Secrets struct {
	ContentKeys map[string]ContentKey `json:"contentKeys"`
	Keys        []AccessKey           `json:"keys"`
}

type SecretStore struct {
	mu  sync.Mutex
	gh  *GH
	key []byte
}

func (s *SecretStore) seal(plain []byte) []byte {
	block, _ := aes.NewCipher(s.key)
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	rand.Read(nonce)
	return append([]byte("XV2S1"), gcm.Seal(nonce, nonce, plain, nil)...)
}

func (s *SecretStore) open(data []byte) ([]byte, error) {
	if len(data) < 5 || string(data[:5]) != "XV2S1" {
		return nil, errors.New("bad secrets file")
	}
	data = data[5:]
	block, _ := aes.NewCipher(s.key)
	gcm, _ := cipher.NewGCM(block)
	if len(data) < gcm.NonceSize() {
		return nil, errors.New("bad secrets file")
	}
	return gcm.Open(nil, data[:gcm.NonceSize()], data[gcm.NonceSize():], nil)
}

func (s *SecretStore) load() (Secrets, string, error) {
	sec := Secrets{ContentKeys: map[string]ContentKey{}, Keys: []AccessKey{}}
	data, sha, err := s.gh.getFile(secretsPath)
	if errors.Is(err, errNotFound) {
		return sec, "", nil
	}
	if err != nil {
		return sec, "", err
	}
	plain, err := s.open(data)
	if err != nil {
		return sec, "", errors.New("cannot decrypt data/secrets.bin (was SECRETS_KEY changed?)")
	}
	if err := json.Unmarshal(plain, &sec); err != nil {
		return sec, "", err
	}
	if sec.ContentKeys == nil {
		sec.ContentKeys = map[string]ContentKey{}
	}
	if sec.Keys == nil {
		sec.Keys = []AccessKey{}
	}
	return sec, sha, nil
}

func (s *SecretStore) Read() (Secrets, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sec, _, err := s.load()
	return sec, err
}

func (s *SecretStore) Update(message string, fn func(*Secrets) error) (Secrets, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		sec, sha, err := s.load()
		if err != nil {
			return sec, err
		}
		if err := fn(&sec); err != nil {
			return sec, err
		}
		plain, _ := json.Marshal(sec)
		_, err = s.gh.putFile(secretsPath, s.seal(plain), sha, message)
		if errors.Is(err, errConflict) {
			lastErr = err
			time.Sleep(400 * time.Millisecond)
			continue
		}
		return sec, err
	}
	return Secrets{}, lastErr
}

// ---------------------------------------------------------------- helpers

const keyAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

func newAccessKey() string {
	b := make([]byte, 12)
	rand.Read(b)
	var sb strings.Builder
	sb.WriteString("XV2R")
	for i, c := range b {
		if i%4 == 0 {
			sb.WriteByte('-')
		}
		sb.WriteByte(keyAlphabet[int(c)%len(keyAlphabet)])
	}
	return sb.String()
}

func normalizeKey(k string) string {
	k = strings.ToUpper(strings.TrimSpace(k))
	k = strings.NewReplacer(" ", "", "_", "-").Replace(k)
	return k
}

func contentKeyID(pkg, version string) string { return pkg + "@" + version }

func ensureContentKey(sec *Secrets, pkg, version string) (ContentKey, bool) {
	if sec.ContentKeys == nil {
		sec.ContentKeys = map[string]ContentKey{}
	}
	id := contentKeyID(pkg, version)
	if c, ok := sec.ContentKeys[id]; ok {
		return c, false
	}
	c, _ := newEncryption()
	sec.ContentKeys[id] = c
	return c, true
}

// encryptingReader wraps the upload stream with AES-256-CTR (same length as the input).
func newEncryption() (ContentKey, cipher.Stream) {
	key := make([]byte, 32)
	iv := make([]byte, aes.BlockSize)
	rand.Read(key)
	rand.Read(iv)
	block, _ := aes.NewCipher(key)
	return ContentKey{Key: hex.EncodeToString(key), IV: hex.EncodeToString(iv)}, cipher.NewCTR(block, iv)
}

// ---------------------------------------------------------------- brute-force protection

type limiter struct {
	mu   sync.Mutex
	fail map[string][]time.Time
}

func clientIP(r *http.Request) string {
	if f := r.Header.Get("X-Forwarded-For"); f != "" {
		return strings.TrimSpace(strings.Split(f, ",")[0])
	}
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	return host
}

func (l *limiter) blocked(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := time.Now().Add(-10 * time.Minute)
	list := l.fail[ip][:0]
	for _, t := range l.fail[ip] {
		if t.After(cut) {
			list = append(list, t)
		}
	}
	l.fail[ip] = list
	return len(list) >= 15
}

func (l *limiter) failed(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fail[ip] = append(l.fail[ip], time.Now())
}

// ---------------------------------------------------------------- handlers

var reDevice = regexp.MustCompile(`^[0-9a-f]{16,64}$`)

// POST /api/keys/content {"key","package","version","device"} — used by the launcher.
// version "" only checks the key (unlock). Otherwise returns the content key for that version.
func (a *App) handleKeyContent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "METHOD", "")
		return
	}
	ip := clientIP(r)
	if a.limit.blocked(ip) {
		fail(w, 429, "TOO_MANY_ATTEMPTS", "")
		return
	}
	var in struct {
		Key     string `json:"key"`
		Package string `json:"package"`
		Version string `json:"version"`
		Device  string `json:"device"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		fail(w, 400, "BAD_REQUEST", "")
		return
	}
	in.Key = normalizeKey(in.Key)
	if !reDevice.MatchString(in.Device) {
		fail(w, 400, "BAD_REQUEST", "device")
		return
	}
	var ck ContentKey
	code := ""
	_, err := a.secrets.Update("Key used", func(sec *Secrets) error {
		for i := range sec.Keys {
			k := &sec.Keys[i]
			if k.Key != in.Key {
				continue
			}
			if k.Revoked {
				code = "KEY_REVOKED"
				return errors.New(code)
			}
			if k.Package != in.Package {
				code = "KEY_WRONG_PACKAGE"
				return errors.New(code)
			}
			known := false
			for _, d := range k.Devices {
				if d == in.Device {
					known = true
				}
			}
			if !known {
				if k.MaxDevices > 0 && len(k.Devices) >= k.MaxDevices {
					code = "KEY_DEVICE_LIMIT"
					return errors.New(code)
				}
				k.Devices = append(k.Devices, in.Device)
			} else if in.Version != "" {
				// nothing to save; avoid a commit on every download
				if c, ok := sec.ContentKeys[contentKeyID(in.Package, in.Version)]; ok {
					ck = c
					return errors.New("NOCHANGE")
				}
				code = "CONTENT_KEY_MISSING"
				return errors.New(code)
			}
			k.LastUsed = time.Now().UTC().Format("2006-01-02")
			if in.Version != "" {
				c, ok := sec.ContentKeys[contentKeyID(in.Package, in.Version)]
				if !ok {
					code = "CONTENT_KEY_MISSING"
					return errors.New(code)
				}
				ck = c
			}
			return nil
		}
		code = "KEY_INVALID"
		return errors.New(code)
	})
	if err != nil && err.Error() != "NOCHANGE" {
		if code == "" {
			fail(w, 502, "GITHUB_ERROR", err.Error())
			return
		}
		if code == "KEY_INVALID" {
			a.limit.failed(ip)
		}
		fail(w, 403, code, "")
		return
	}
	res := map[string]any{"ok": true}
	if in.Version != "" {
		res["contentKey"], res["iv"] = ck.Key, ck.IV
	}
	writeJSON(w, 200, res)
}

// POST /api/admin/keys/create {"package","count","maxDevices","note"}
func (a *App) handleKeysCreate(w http.ResponseWriter, r *http.Request, s *Session) {
	var in struct {
		Package    string `json:"package"`
		Count      int    `json:"count"`
		MaxDevices int    `json:"maxDevices"`
		Note       string `json:"note"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
	if in.Count < 1 {
		in.Count = 1
	}
	if in.Count > 200 {
		in.Count = 200
	}
	if in.MaxDevices < 0 || in.MaxDevices > 100 {
		in.MaxDevices = 1
	}
	cfg, err := a.store.Get()
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	if packageIndex(&cfg, in.Package) < 0 {
		fail(w, 404, "PACKAGE_NOT_FOUND", in.Package)
		return
	}
	created := []AccessKey{}
	_, err = a.secrets.Update("Create access keys ("+s.Name+")", func(sec *Secrets) error {
		have := map[string]bool{}
		for _, k := range sec.Keys {
			have[k.Key] = true
		}
		for len(created) < in.Count {
			k := newAccessKey()
			if have[k] {
				continue
			}
			have[k] = true
			ak := AccessKey{Key: k, Package: in.Package, Note: clip(in.Note, 80), MaxDevices: in.MaxDevices, Devices: []string{},
				Created: time.Now().UTC().Format("2006-01-02"), CreatedBy: s.Name}
			sec.Keys = append(sec.Keys, ak)
			created = append(created, ak)
		}
		return nil
	})
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "keys": created})
}

// POST /api/admin/keys/list {"package"} (empty = all)
func (a *App) handleKeysList(w http.ResponseWriter, r *http.Request, s *Session) {
	var in struct {
		Package string `json:"package"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
	sec, err := a.secrets.Read()
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	out := []AccessKey{}
	for _, k := range sec.Keys {
		if in.Package == "" || k.Package == in.Package {
			out = append(out, k)
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "keys": out})
}

// POST /api/admin/keys/edit {"key","action":"revoke|restore|reset|delete"}
func (a *App) handleKeysEdit(w http.ResponseWriter, r *http.Request, s *Session) {
	var in struct {
		Key    string `json:"key"`
		Action string `json:"action"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
	in.Key = normalizeKey(in.Key)
	found := false
	_, err := a.secrets.Update("Edit access key: "+in.Action+" ("+s.Name+")", func(sec *Secrets) error {
		out := sec.Keys[:0]
		for _, k := range sec.Keys {
			if k.Key == in.Key {
				found = true
				switch in.Action {
				case "revoke":
					k.Revoked = true
				case "restore":
					k.Revoked = false
				case "reset":
					k.Devices = []string{}
				case "delete":
					continue
				}
			}
			out = append(out, k)
		}
		sec.Keys = out
		if !found {
			return errors.New("KEY_INVALID")
		}
		return nil
	})
	if err != nil {
		if !found {
			fail(w, 404, "KEY_INVALID", "")
			return
		}
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// POST /api/admin/content-key {package, version} — an admin can get an existing
// content key, or add ?create=1 to create one for a locked package release.
func (a *App) handleAdminContentKey(w http.ResponseWriter, r *http.Request, s *Session) {
	var in struct {
		Package string `json:"package"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&in); err != nil {
		fail(w, 400, "BAD_REQUEST", "")
		return
	}
	in.Package = strings.TrimSpace(in.Package)
	in.Version = strings.TrimSpace(in.Version)
	if in.Package == "" || in.Version == "" {
		fail(w, 400, "BAD_REQUEST", "package and version required")
		return
	}
	if r.URL.Query().Get("create") == "1" {
		var c ContentKey
		_, err := a.secrets.Update("Create content key for "+in.Package+" v"+in.Version, func(sec *Secrets) error {
			var created bool
			c, created = ensureContentKey(sec, in.Package, in.Version)
			if !created {
				return errors.New("NOCHANGE")
			}
			return nil
		})
		if err != nil && err.Error() != "NOCHANGE" {
			fail(w, 502, "GITHUB_ERROR", err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "contentKey": c.Key, "iv": c.IV})
		return
	}
	sec, err := a.secrets.Read()
	if err != nil {
		fail(w, 502, "GITHUB_ERROR", err.Error())
		return
	}
	c, ok := sec.ContentKeys[contentKeyID(in.Package, in.Version)]
	if !ok {
		fail(w, 404, "CONTENT_KEY_MISSING", "")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "contentKey": c.Key, "iv": c.IV})
}

package internal

import (
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
)

// UserMap is a uid->username cache that reloads itself when the underlying file
// changes.
//
// Users are created on running hosts all the time (package installs, container
// runtimes, LDAP-backed hosts whose local file is nearly empty), so a map loaded once
// at startup permanently mislabels processes. The reload check costs one os.Stat per
// collection pass.
type UserMap struct {
	path string

	mu      sync.RWMutex
	byUID   map[string]string
	modTime int64
	loaded  bool
}

// NewUserMap returns a UserMap for path. A missing or unreadable file is not an error:
// every lookup then falls back to the numeric UID, which is what containerised hosts
// with an empty /etc/passwd want.
func NewUserMap(path string) *UserMap {
	u := &UserMap{path: path}
	u.reloadIfStale()
	return u
}

// Resolve returns the username for a numeric UID string, or the UID itself when the
// user is unknown. The result is never empty.
func (u *UserMap) Resolve(uid string) string {
	if u == nil {
		if uid == "" {
			return "0"
		}
		return uid
	}
	u.reloadIfStale()

	u.mu.RLock()
	name, ok := u.byUID[uid]
	u.mu.RUnlock()

	if ok && name != "" {
		return name
	}
	if uid == "" {
		return "0"
	}
	return uid
}

// Path reports the file backing this map.
func (u *UserMap) Path() string { return u.path }

// Len reports how many UIDs are currently known, for logging and tests.
func (u *UserMap) Len() int {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return len(u.byUID)
}

func (u *UserMap) reloadIfStale() {
	if u.path == "" {
		return
	}

	var st os.FileInfo
	if info, err := os.Stat(u.path); err == nil {
		st = info
	}

	u.mu.Lock()
	defer u.mu.Unlock()

	if st == nil {
		// Unreadable right now: keep what we had, and only initialise once so a
		// permanently missing file does not re-log on every pass.
		if !u.loaded {
			u.byUID = map[string]string{}
			u.loaded = true
		}
		return
	}

	mod := st.ModTime().UnixNano()
	if u.loaded && mod == u.modTime {
		return
	}

	m, err := ParsePasswdFile(u.path)
	if err != nil {
		if !u.loaded {
			log.Printf("Warning: failed to read %s: %v (falling back to numeric UIDs)", u.path, err)
			u.byUID = map[string]string{}
			u.loaded = true
			u.modTime = mod
		}
		return
	}

	if u.loaded {
		log.Printf("Reloaded user map from %s (%d users)", u.path, len(m))
	}
	u.byUID = m
	u.modTime = mod
	u.loaded = true
}

// ParsePasswdFile builds the uid->username map. Malformed lines are skipped rather than
// aborting the parse, because passwd is hand-edited and one bad line must not lose
// every other user.
func ParsePasswdFile(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParsePasswd(data), nil
}

// ParsePasswd parses passwd-format bytes into a uid->username map.
func ParsePasswd(data []byte) map[string]string {
	m := make(map[string]string)
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) < 3 {
			continue
		}
		uid := strings.TrimSpace(parts[2])
		if uid == "" {
			continue
		}
		if _, err := strconv.ParseUint(uid, 10, 64); err != nil {
			continue
		}
		name := parts[0]
		if name == "" {
			continue
		}
		m[uid] = name
	}
	return m
}

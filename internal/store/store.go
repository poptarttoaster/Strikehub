// Package store persists StrikeHub configuration and backups as JSON under
// $XDG_CONFIG_HOME/strikehub (default ~/.config/strikehub). Writes are atomic
// (tmp file + fsync + rename) so a crash mid-save can't corrupt the config.
// A corrupt config.json is quarantined (moved aside, never deleted) and the
// daemon starts from defaults with a recovery note instead of dying or
// silently discarding the user's file.
package store

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Mode values mirror the device's onboard-profile mode bytes.
const (
	ModeOnboard  = 0x01 // hardware profiles own everything
	ModeSoftware = 0x02 // daemon owns settings, applies live, persists in config
)

// AnalogSet is one button's logical HITS settings (levels, not wire bytes).
type AnalogSet struct {
	Actuation int  `json:"actuation"` // 1..10
	Rapid     int  `json:"rapid"`     // 1..5
	RapidOff  bool `json:"rapidOff"`
	Haptics   int  `json:"haptics"` // 0=Off, 1..6
}

// Software holds the desired settings for software mode. In onboard mode the
// device sectors are the source of truth and these are unused.
type Software struct {
	DPIX    int       `json:"dpiX"`
	DPIY    int       `json:"dpiY"`
	RateHz  int       `json:"rateHz"`
	WiredHz int       `json:"wiredHz,omitempty"` // only meaningful once verified
	AnalogL AnalogSet `json:"analogL"`
	AnalogR AnalogSet `json:"analogR"`

	// SurfaceMode is the gaming-surface setting (0 = Auto, 1 = On, 2 = Off,
	// hidpp.Surface*). nil means "never configured": apply leaves the
	// device's current mode alone. The pointer keeps upgrades migration-safe
	// — configs saved before this field existed unmarshal to nil, so a
	// daemon update never silently flips the user's surface mode.
	SurfaceMode *int `json:"surfaceMode,omitempty"`

	// BunnyHopMs is the host bunny-hop (scroll-wheel filter) window:
	// nil means "never configured" — apply leaves the device's window
	// alone; 0 = explicitly off; otherwise 100..1000 ms in steps of 10. The
	// setting is volatile on the device, so apply re-issues it on every
	// connect. The pointer keeps upgrades migration-safe — configs saved
	// before this field existed unmarshal to nil, so a daemon update never
	// silently writes an unwanted off.
	BunnyHopMs *int `json:"bunnyHopMs,omitempty"`

	// LOD is the lift-off distance setting (1 = Low, 2 = Medium, 3 = High;
	// hidpp.LOD*): nil means "never configured" — apply leaves the device's
	// current LOD alone. The pointer keeps upgrades migration-safe — configs
	// saved before this field existed unmarshal to nil, so a daemon update
	// never silently flips the user's lift-off distance. The setting is
	// volatile on the device and only takes effect while the gaming surface
	// is Auto or On, so apply re-issues it on every connect (deferring while
	// the surface is Off).
	LOD *int `json:"lod,omitempty"`
}

// SoftwareProfile is a named, unlimited-count software-mode preset. Without
// game detection (unavailable under Wayland) profiles are applied manually or
// as the default; the daemon never claims auto-switching it cannot do.
type SoftwareProfile struct {
	Name     string   `json:"name"`
	Software Software `json:"software"`
}

// Config is the whole persisted daemon configuration.
type Config struct {
	Version        int      `json:"version"`
	Mode           int      `json:"mode"` // ModeOnboard | ModeSoftware
	LastActiveSlot int      `json:"lastActiveSlot"`
	DefaultSlot    int      `json:"defaultSlot"` // profile activated on connect / "default desktop"
	Software       Software `json:"software"`
	Autostart      bool     `json:"autostart"` // manage ~/.config/autostart entry

	// SoftwareProfiles are user-created software-mode presets (unlimited).
	SoftwareProfiles []SoftwareProfile `json:"softwareProfiles,omitempty"`
	// ActiveSoftware indexes SoftwareProfiles (-1 = none active).
	ActiveSoftware int `json:"activeSoftware"`

	// Locked pins the device to LockedSlot: profile switches are refused
	// while the lock is on, and reconnects re-activate the locked slot.
	Locked     bool `json:"locked"`
	LockedSlot int  `json:"lockedSlot"`
}

// BackupFile is an exportable snapshot: config plus raw profile sectors.
type BackupFile struct {
	Kind      string          `json:"kind"` // "strikehub-backup"
	Version   int             `json:"version"`
	CreatedAt string          `json:"createdAt"`
	Config    Config          `json:"config"`
	Profiles  []ProfileSector `json:"profiles"`
}

// ProfileSector is one raw onboard sector (base64) with its slot metadata.
type ProfileSector struct {
	Slot    int    `json:"slot"`
	Sector  int    `json:"sector"`
	Enabled bool   `json:"enabled"`
	Name    string `json:"name"`
	RawB64  string `json:"raw"` // base64 of the full sector incl. CRC
}

const currentVersion = 1

// Base returns the base configuration directory ($XDG_CONFIG_HOME when set
// and non-empty, otherwise ~/.config) without creating it. Files placed
// next to the config directory must follow the same override: the autostart
// entry lives in $XDG_CONFIG_HOME/autostart (review L1).
func Base() (string, error) {
	if base := os.Getenv("XDG_CONFIG_HOME"); base != "" {
		return base, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config"), nil
}

// Dir returns the config directory, creating it if needed.
func Dir() (string, error) {
	base, err := Base()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "strikehub")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// LoadConfig reads config.json; a missing file yields defaults, never an error
// (fresh install). Corrupt files are reported so the daemon can quarantine.
func LoadConfig() (*Config, error) {
	c, _, err := LoadConfigWithRecovery()
	return c, err
}

// LoadConfigWithRecovery loads the config, recovering from corruption the way
// the daemon should: a config.json that cannot be parsed is moved aside to
// config.corrupt-<ts>.json (never deleted — the user may still need it) and
// defaults are returned with a human-readable note describing what happened.
// A missing file is a fresh install: defaults, no note, no error.
func LoadConfigWithRecovery() (*Config, string, error) {
	dir, err := Dir()
	if err != nil {
		return nil, "", err
	}
	path := filepath.Join(dir, "config.json")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return DefaultConfig(), "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var c Config
	if err := json.Unmarshal(data, &c); err != nil {
		quarantined, qerr := QuarantineConfig()
		if qerr != nil {
			return nil, "", fmt.Errorf("corrupt config.json (%v) and quarantine failed (%v)", err, qerr)
		}
		note := fmt.Sprintf("config.json was corrupt (%v); quarantined to %s — started with defaults", err, filepath.Base(quarantined))
		cfg := DefaultConfig()
		return cfg, note, nil
	}
	if c.Version != currentVersion {
		// forward-compatible: unknown versions load as-is; we only write v1
	}
	c.normalize()
	return &c, "", nil
}

// DefaultConfig is the shipped starting state: onboard mode, slot 1 active,
// conservative software-mode defaults mirroring a typical gaming setup.
func DefaultConfig() *Config {
	return &Config{
		Version:        currentVersion,
		Mode:           ModeOnboard,
		LastActiveSlot: 1,
		DefaultSlot:    1,
		ActiveSoftware: -1,
		Software: Software{
			DPIX:    800,
			DPIY:    800,
			RateHz:  1000,
			AnalogL: AnalogSet{Actuation: 5, Rapid: 2, Haptics: 3},
			AnalogR: AnalogSet{Actuation: 5, Rapid: 2, Haptics: 3},
		},
	}
}

func (c *Config) normalize() {
	if c.Version == 0 {
		c.Version = currentVersion
	}
	if c.Mode != ModeOnboard && c.Mode != ModeSoftware {
		c.Mode = ModeOnboard
	}
	if c.LastActiveSlot < 1 {
		c.LastActiveSlot = 1
	}
	if c.DefaultSlot < 1 {
		c.DefaultSlot = 1
	}
	// ActiveSoftware indexes SoftwareProfiles with -1 meaning "none".
	// Index 0 is a valid active profile (the daemon assigns 0-based
	// indices), so only out-of-range or stale indices normalize to none.
	if c.ActiveSoftware >= len(c.SoftwareProfiles) {
		c.ActiveSoftware = -1
	}
	if c.Locked && c.LockedSlot < 1 {
		c.LockedSlot = c.DefaultSlot
	}
	clampSoftware(&c.Software)
	for i := range c.SoftwareProfiles {
		clampSoftware(&c.SoftwareProfiles[i].Software)
	}
}

func clampSoftware(s *Software) {
	clamp := func(v, lo, hi int) int {
		if v < lo {
			return lo
		}
		if v > hi {
			return hi
		}
		return v
	}
	s.DPIX = clamp(s.DPIX, 1, 44000)
	s.DPIY = clamp(s.DPIY, 1, 44000)
	rates := []int{125, 250, 500, 1000, 2000, 4000, 8000}
	ok := false
	for _, r := range rates {
		if s.RateHz == r {
			ok = true
		}
	}
	if !ok {
		s.RateHz = 1000
	}
	for _, a := range []*AnalogSet{&s.AnalogL, &s.AnalogR} {
		a.Actuation = clamp(a.Actuation, 1, 10)
		a.Rapid = clamp(a.Rapid, 1, 5)
		a.Haptics = clamp(a.Haptics, 0, 6)
	}
	// Gaming surface: only 0/1/2 are encodable (ModeStatus status1 bits
	// 1-2); anything else reverts to "never configured" so apply leaves the
	// device alone instead of writing a reserved value.
	if s.SurfaceMode != nil && (*s.SurfaceMode < 0 || *s.SurfaceMode > 2) {
		s.SurfaceMode = nil
	}
	// Bunny hop: nil stays "never configured"; 0 is the explicit off; only
	// 100..1000 ms in steps of 10 are encodable — the wire byte is ms/10, so
	// anything else cannot be encoded and reverts to "never configured" so
	// apply leaves the device alone instead of writing an off the user
	// never asked for.
	if s.BunnyHopMs != nil && *s.BunnyHopMs != 0 &&
		(*s.BunnyHopMs < 100 || *s.BunnyHopMs > 1000 || *s.BunnyHopMs%10 != 0) {
		s.BunnyHopMs = nil
	}
	// Lift-off distance: only 1/2/3 are encodable (the 0x2202 fn6 lod byte);
	// anything else reverts to "never configured" so apply leaves the device
	// alone instead of writing a reserved value.
	if s.LOD != nil && (*s.LOD < 1 || *s.LOD > 3) {
		s.LOD = nil
	}
}

// SaveConfig writes config.json atomically.
func SaveConfig(c *Config) error {
	c.normalize()
	dir, err := Dir()
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, "config.json"), mustJSON(c))
}

// SaveBackup writes a timestamped backup file and returns its path.
func SaveBackup(c *Config, profiles []ProfileSector) (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	bf := BackupFile{
		Kind:      "strikehub-backup",
		Version:   currentVersion,
		CreatedAt: time.Now().Format(time.RFC3339),
		Config:    *c,
		Profiles:  profiles,
	}
	name := "backup-" + time.Now().Format("2006-01-02T150405") + "-" + randSuffix() + ".json"
	path := filepath.Join(dir, name)
	if err := writeAtomic(path, mustJSON(bf)); err != nil {
		return "", err
	}
	return path, nil
}

// ListBackups returns backup file names, newest first.
func ListBackups() ([]string, error) {
	dir, err := Dir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "backup-") && strings.HasSuffix(e.Name(), ".json") {
			out = append(out, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(out)))
	return out, nil
}

// maxSectorBytes bounds a decoded onboard sector. Real sectors are a few
// hundred bytes (size comes from ProfileInfo); the cap only rejects absurd
// payloads while staying far above any legitimate sector.
const maxSectorBytes = 64 * 1024

// Validate checks the structural integrity of a backup: kind, version, mode
// and every embedded profile sector (slot/sector range, decodable base64,
// plausible length, unique slot/sector mapping). It runs before anything is
// applied so a corrupt backup can never leave the config half-restored. The
// device-dependent checks (exact size vs SectorSize, original CRC) run in the
// daemon's restore preflight, which knows the device layout.
func (bf *BackupFile) Validate() error {
	if bf.Kind != "strikehub-backup" {
		return fmt.Errorf("not a StrikeHub backup (kind %q)", bf.Kind)
	}
	if bf.Version < 1 || bf.Version > currentVersion {
		return fmt.Errorf("unsupported backup version %d (this build writes v1)", bf.Version)
	}
	if bf.Config.Mode != ModeOnboard && bf.Config.Mode != ModeSoftware {
		return fmt.Errorf("backup config has invalid mode %d", bf.Config.Mode)
	}
	seenSlot := make(map[int]int, len(bf.Profiles))
	seenSector := make(map[int]int, len(bf.Profiles))
	for i, ps := range bf.Profiles {
		if ps.Slot < 1 || ps.Slot > onboardSlotMax {
			return fmt.Errorf("profiles[%d]: slot %d out of range 1..%d", i, ps.Slot, onboardSlotMax)
		}
		if ps.Sector < 1 || ps.Sector > onboardSlotMax {
			return fmt.Errorf("profiles[%d] (slot %d): sector %d out of range 1..%d", i, ps.Slot, ps.Sector, onboardSlotMax)
		}
		// Two entries claiming the same slot or sector describe an
		// inconsistent document: the device cannot hold both, and a restore
		// would silently write one over the other (review H2).
		if first, dup := seenSlot[ps.Slot]; dup {
			return fmt.Errorf("profiles[%d] and profiles[%d]: duplicate slot %d — slot/sector mapping must be unique", first, i, ps.Slot)
		}
		seenSlot[ps.Slot] = i
		if first, dup := seenSector[ps.Sector]; dup {
			return fmt.Errorf("profiles[%d] and profiles[%d]: duplicate sector %d — slot/sector mapping must be unique", first, i, ps.Sector)
		}
		seenSector[ps.Sector] = i
		if ps.RawB64 == "" {
			return fmt.Errorf("profiles[%d] (slot %d): empty sector payload", i, ps.Slot)
		}
		raw, err := decodeSector(ps.RawB64)
		if err != nil {
			return fmt.Errorf("profiles[%d] (slot %d): %w", i, ps.Slot, err)
		}
		if len(raw) == 0 || len(raw) > maxSectorBytes {
			return fmt.Errorf("profiles[%d] (slot %d): sector payload %d bytes out of plausible range", i, ps.Slot, len(raw))
		}
	}
	return nil
}

// onboardSlotMax is the fixed onboard slot count (ProfileInfo reports 5;
// sectors 0x01..0x05). Duplicated here so the store stays dependency-free.
const onboardSlotMax = 5

func decodeSector(b64 string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("bad base64: %w", err)
	}
	return raw, nil
}

// LoadBackup reads a backup file by name (must not contain a path separator)
// and validates its structure before returning it.
func LoadBackup(name string) (*BackupFile, error) {
	if name == "" || strings.ContainsAny(name, "/\\") {
		return nil, fmt.Errorf("invalid backup name")
	}
	dir, err := Dir()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	var bf BackupFile
	if err := json.Unmarshal(data, &bf); err != nil {
		return nil, fmt.Errorf("corrupt backup: %w", err)
	}
	if err := bf.Validate(); err != nil {
		return nil, err
	}
	return &bf, nil
}

// QuarantineConfig moves a corrupt config aside so a fresh one can be written.
func QuarantineConfig() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	src := filepath.Join(dir, "config.json")
	dst := filepath.Join(dir, fmt.Sprintf("config.corrupt-%s.json", time.Now().Format("20060102-150405")))
	if err := os.Rename(src, dst); err != nil {
		return "", err
	}
	return dst, nil
}

// writeAtomic writes data to path atomically: the payload lands in a temp
// file, is fsynced (so a power loss cannot leave a zero-length config behind
// the rename), then renamed over the target. Rename is atomic on POSIX, so
// readers always see either the old or the new complete file.
func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func mustJSON(v any) []byte {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		// json marshal of these structs cannot fail
		panic(err)
	}
	return append(data, '\n')
}

func randSuffix() string {
	b := make([]byte, 3)
	rand.Read(b)
	return hex.EncodeToString(b)
}

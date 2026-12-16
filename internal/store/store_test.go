package store

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// useTempDir points the config directory at a fresh temp dir for one test.
// Every store entry point resolves through Dir(), so this isolates the test
// from the real ~/.config/strikehub.
func useTempDir(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)
	dir, err := Dir()
	if err != nil {
		t.Fatalf("Dir: %v", err)
	}
	return dir
}

func TestConfigRoundTrip(t *testing.T) {
	useTempDir(t)
	cfg := DefaultConfig()
	cfg.Mode = ModeSoftware
	cfg.Software.DPIX = 1600
	cfg.Software.DPIY = 1600
	cfg.Software.RateHz = 8000
	cfg.Software.AnalogL = AnalogSet{Actuation: 2, Rapid: 3, Haptics: 4}
	cfg.Locked = true
	cfg.LockedSlot = 3
	cfg.Autostart = true
	cfg.SoftwareProfiles = []SoftwareProfile{{Name: "fps", Software: Software{RateHz: 1000}}}
	cfg.ActiveSoftware = 0
	if err := SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	got, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got.Mode != cfg.Mode || got.Software.RateHz != 8000 || got.Software.DPIX != 1600 {
		t.Errorf("round trip lost fields: %+v", got)
	}
	if !got.Locked || got.LockedSlot != 3 || !got.Autostart {
		t.Errorf("lock/autostart lost: %+v", got)
	}
	if len(got.SoftwareProfiles) != 1 || got.SoftwareProfiles[0].Name != "fps" || got.ActiveSoftware != 0 {
		t.Errorf("software profiles lost: %+v", got.SoftwareProfiles)
	}
	if got.Software.AnalogL != cfg.Software.AnalogL {
		t.Errorf("analog lost: %+v", got.Software.AnalogL)
	}
}

func TestMissingConfigYieldsDefaults(t *testing.T) {
	useTempDir(t)
	cfg, note, err := LoadConfigWithRecovery()
	if err != nil {
		t.Fatalf("fresh install must not error: %v", err)
	}
	if note != "" {
		t.Errorf("fresh install must not produce a note: %q", note)
	}
	if cfg.Mode != ModeOnboard || cfg.LastActiveSlot != 1 {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
}

func TestCorruptConfigQuarantined(t *testing.T) {
	dir := useTempDir(t)
	garbage := []byte("{not valid json")
	if err := os.WriteFile(filepath.Join(dir, "config.json"), garbage, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, note, err := LoadConfigWithRecovery()
	if err != nil {
		t.Fatalf("corrupt config must recover with defaults, not error: %v", err)
	}
	if cfg.Mode != ModeOnboard {
		t.Errorf("expected defaults after recovery, got %+v", cfg)
	}
	if !strings.Contains(note, "corrupt") || !strings.Contains(note, "config.corrupt-") {
		t.Errorf("note should describe quarantine: %q", note)
	}
	// The corrupt file must be gone from config.json and preserved aside.
	if _, err := os.Stat(filepath.Join(dir, "config.json")); !os.IsNotExist(err) {
		t.Errorf("config.json should have been moved aside, stat err=%v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var found string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "config.corrupt-") {
			found = e.Name()
		}
	}
	if found == "" {
		t.Fatalf("no config.corrupt-* quarantine file in %v", entries)
	}
	data, err := os.ReadFile(filepath.Join(dir, found))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(garbage) {
		t.Errorf("quarantined file content mismatch: %q", data)
	}
}

// TestRate8000SurvivesNormalization is the persistence side of review
// finding 5: a desired 8000 Hz wireless rate must never be clamped away by
// the store (the wired ceiling defers the apply instead).
func TestRate8000SurvivesNormalization(t *testing.T) {
	useTempDir(t)
	cfg := DefaultConfig()
	cfg.Software.RateHz = 8000
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got.Software.RateHz != 8000 {
		t.Errorf("desired 8000 Hz was clamped to %d", got.Software.RateHz)
	}
	// A nonsense rate normalizes to the 1000 Hz default, not to 8000.
	cfg.Software.RateHz = 777
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	got, err = LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got.Software.RateHz != 1000 {
		t.Errorf("invalid rate should normalize to 1000, got %d", got.Software.RateHz)
	}
}

// TestBunnyHopClampRoundTrip pins the persistence semantics of the bunny-hop
// pointer (pre-push review finding 6): nil stays "never configured", 0 stays
// the explicit off, valid windows round-trip unchanged, and an unencodable
// value reverts to "never configured" instead of writing an off the user
// never asked for.
func TestBunnyHopClampRoundTrip(t *testing.T) {
	useTempDir(t)
	cfg := DefaultConfig()
	if cfg.Software.BunnyHopMs != nil {
		t.Fatal("default config must carry no bunny-hop window")
	}

	intPtr := func(v int) *int { return &v }
	cases := []struct {
		name string
		in   *int
		want *int
	}{
		{"never configured", nil, nil},
		{"explicit off", intPtr(0), intPtr(0)},
		{"valid window", intPtr(500), intPtr(500)},
		{"lowest bound", intPtr(100), intPtr(100)},
		{"highest bound", intPtr(1000), intPtr(1000)},
		{"unencodable ceiling", intPtr(1050), nil},
		{"off-grid step", intPtr(105), nil},
	}
	for _, tc := range cases {
		cfg.Software.BunnyHopMs = tc.in
		if err := SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		got, err := LoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case tc.want == nil && got.Software.BunnyHopMs != nil:
			t.Errorf("%s: got %d, want never configured", tc.name, *got.Software.BunnyHopMs)
		case tc.want != nil && got.Software.BunnyHopMs == nil:
			t.Errorf("%s: got never configured, want %d", tc.name, *tc.want)
		case tc.want != nil && *got.Software.BunnyHopMs != *tc.want:
			t.Errorf("%s: got %d, want %d", tc.name, *got.Software.BunnyHopMs, *tc.want)
		}
	}
}

// TestLODClampRoundTrip pins the persistence semantics of the lift-off
// distance pointer: nil stays "never configured", the three encodable
// values (1/2/3 — the fn6 LOD byte) round-trip unchanged, and anything
// else reverts to "never configured" instead of writing a reserved byte
// the user never asked for.
func TestLODClampRoundTrip(t *testing.T) {
	useTempDir(t)
	cfg := DefaultConfig()
	if cfg.Software.LOD != nil {
		t.Fatal("default config must carry no lift-off distance")
	}

	intPtr := func(v int) *int { return &v }
	cases := []struct {
		name string
		in   *int
		want *int
	}{
		{"never configured", nil, nil},
		{"low", intPtr(1), intPtr(1)},
		{"medium", intPtr(2), intPtr(2)},
		{"high", intPtr(3), intPtr(3)},
		{"zero is not encodable", intPtr(0), nil},
		{"beyond high", intPtr(4), nil},
		{"negative", intPtr(-1), nil},
	}
	for _, tc := range cases {
		cfg.Software.LOD = tc.in
		if err := SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		got, err := LoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case tc.want == nil && got.Software.LOD != nil:
			t.Errorf("%s: got %d, want never configured", tc.name, *got.Software.LOD)
		case tc.want != nil && got.Software.LOD == nil:
			t.Errorf("%s: got never configured, want %d", tc.name, *tc.want)
		case tc.want != nil && *got.Software.LOD != *tc.want:
			t.Errorf("%s: got %d, want %d", tc.name, *got.Software.LOD, *tc.want)
		}
	}
}

// TestOldConfigWithoutLOD is the upgrade-migration half for lift-off
// distance: configs and presets saved before the lod field existed must
// load with the preference nil ("never configured"), so a daemon update
// never silently writes a lift-off distance the user never chose. Saving
// such a config must not fabricate the key either (omitempty), and a
// preset that does carry an LOD must round-trip it.
func TestOldConfigWithoutLOD(t *testing.T) {
	dir := useTempDir(t)
	old := []byte(`{
		"version": 1,
		"mode": 2,
		"software": {"dpiX": 800, "dpiY": 600, "rateHz": 1000},
		"softwareProfiles": [
			{"name": "old preset", "software": {"dpiX": 1600, "dpiY": 1200, "rateHz": 1000}}
		],
		"activeSoftware": 0
	}`)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), old, 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := LoadConfig()
	if err != nil {
		t.Fatalf("old config must still load: %v", err)
	}
	if got.Software.LOD != nil {
		t.Errorf("old config without lod loaded %d, want never configured", *got.Software.LOD)
	}
	if len(got.SoftwareProfiles) != 1 || got.SoftwareProfiles[0].Software.LOD != nil {
		t.Errorf("old preset must load without an LOD: %+v", got.SoftwareProfiles)
	}

	// Re-saving must not fabricate the key while the preference stays nil.
	if err := SaveConfig(got); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"lod"`) {
		t.Errorf("re-saving a never-configured LOD wrote a lod key: %s", data)
	}

	// A preset that carries an LOD round-trips it unchanged.
	lod := 2
	got.SoftwareProfiles[0].Software.LOD = &lod
	if err := SaveConfig(got); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.SoftwareProfiles) != 1 || reloaded.SoftwareProfiles[0].Software.LOD == nil ||
		*reloaded.SoftwareProfiles[0].Software.LOD != lod {
		t.Errorf("preset LOD did not round-trip: %+v", reloaded.SoftwareProfiles)
	}
}

// TestActiveSoftwareNormalization pins the persistence semantics the daemon
// relies on: it assigns 0-based profile indices with -1 for "none", so a
// saved index of 0 must survive as "profile 0 active" — only stale or
// out-of-range indices normalize to none.
func TestActiveSoftwareNormalization(t *testing.T) {
	useTempDir(t)
	cfg := DefaultConfig()
	cfg.SoftwareProfiles = []SoftwareProfile{{Name: "a"}, {Name: "b"}}

	for _, tc := range []struct{ in, want int }{
		{0, 0},   // first profile active — the case the old rule broke
		{1, 1},   // second profile active
		{-1, -1}, // none
		{7, -1},  // stale index beyond the profile count
	} {
		cfg.ActiveSoftware = tc.in
		if err := SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		got, err := LoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if got.ActiveSoftware != tc.want {
			t.Errorf("ActiveSoftware %d round-tripped to %d, want %d", tc.in, got.ActiveSoftware, tc.want)
		}
	}
	// With no profiles at all, nothing can be active.
	cfg.SoftwareProfiles = nil
	cfg.ActiveSoftware = 0
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got.ActiveSoftware != -1 {
		t.Errorf("index 0 with no profiles must normalize to none, got %d", got.ActiveSoftware)
	}
}

func TestBackupRoundTrip(t *testing.T) {
	useTempDir(t)
	cfg := DefaultConfig()
	cfg.Mode = ModeOnboard
	cfg.LockedSlot = 2
	raw := make([]byte, 64)
	for i := range raw {
		raw[i] = byte(i + 1)
	}
	ps := ProfileSector{
		Slot: 1, Sector: 1, Enabled: true, Name: "profile one",
		RawB64: base64.StdEncoding.EncodeToString(raw),
	}
	path, err := SaveBackup(cfg, []ProfileSector{ps})
	if err != nil {
		t.Fatalf("SaveBackup: %v", err)
	}
	bf, err := LoadBackup(filepath.Base(path))
	if err != nil {
		t.Fatalf("LoadBackup: %v", err)
	}
	if bf.Kind != "strikehub-backup" || bf.Version != currentVersion {
		t.Errorf("unexpected backup header: %+v", bf)
	}
	if bf.Config.Mode != ModeOnboard || bf.Config.LockedSlot != 2 {
		t.Errorf("config lost in backup: %+v", bf.Config)
	}
	if len(bf.Profiles) != 1 {
		t.Fatalf("expected 1 profile sector, got %d", len(bf.Profiles))
	}
	got, err := base64.StdEncoding.DecodeString(bf.Profiles[0].RawB64)
	if err != nil || string(got) != string(raw) {
		t.Errorf("sector payload mismatch (err=%v)", err)
	}
	if bf.Profiles[0].Name != "profile one" || !bf.Profiles[0].Enabled {
		t.Errorf("sector metadata lost: %+v", bf.Profiles[0])
	}
}

func TestLoadBackupRejectsMalformed(t *testing.T) {
	dir := useTempDir(t)
	write := func(t *testing.T, name string, v any) {
		t.Helper()
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	goodSector := ProfileSector{Slot: 1, Sector: 1, Enabled: true, Name: "x",
		RawB64: base64.StdEncoding.EncodeToString(make([]byte, 16))}

	t.Run("path separator", func(t *testing.T) {
		if _, err := LoadBackup("../outside.json"); err == nil {
			t.Error("backup name with a separator must be rejected")
		}
		if _, err := LoadBackup("sub/backup.json"); err == nil {
			t.Error("backup name with a separator must be rejected")
		}
	})
	t.Run("corrupt json", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(dir, "backup-corrupt.json"), []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadBackup("backup-corrupt.json"); err == nil {
			t.Error("corrupt backup must be rejected")
		}
	})
	t.Run("wrong kind", func(t *testing.T) {
		write(t, "backup-kind.json", BackupFile{Kind: "something-else", Version: 1})
		if _, err := LoadBackup("backup-kind.json"); err == nil {
			t.Error("wrong kind must be rejected")
		}
	})
	t.Run("bad version", func(t *testing.T) {
		write(t, "backup-ver.json", BackupFile{Kind: "strikehub-backup", Version: 99})
		if _, err := LoadBackup("backup-ver.json"); err == nil {
			t.Error("future version must be rejected")
		}
	})
	t.Run("invalid mode", func(t *testing.T) {
		write(t, "backup-mode.json", BackupFile{Kind: "strikehub-backup", Version: 1,
			Config: Config{Mode: 42}})
		if _, err := LoadBackup("backup-mode.json"); err == nil {
			t.Error("invalid mode must be rejected")
		}
	})
	t.Run("slot out of range", func(t *testing.T) {
		bad := goodSector
		bad.Slot = onboardSlotMax + 1
		write(t, "backup-slot.json", BackupFile{Kind: "strikehub-backup", Version: 1,
			Config: Config{Mode: ModeOnboard}, Profiles: []ProfileSector{bad}})
		if _, err := LoadBackup("backup-slot.json"); err == nil {
			t.Error("slot beyond the device count must be rejected")
		}
	})
	t.Run("sector out of range", func(t *testing.T) {
		bad := goodSector
		bad.Sector = 0
		write(t, "backup-sector.json", BackupFile{Kind: "strikehub-backup", Version: 1,
			Config: Config{Mode: ModeOnboard}, Profiles: []ProfileSector{bad}})
		if _, err := LoadBackup("backup-sector.json"); err == nil {
			t.Error("sector 0 must be rejected")
		}
	})
	t.Run("bad base64", func(t *testing.T) {
		bad := goodSector
		bad.RawB64 = "not-base64!!"
		write(t, "backup-b64.json", BackupFile{Kind: "strikehub-backup", Version: 1,
			Config: Config{Mode: ModeOnboard}, Profiles: []ProfileSector{bad}})
		if _, err := LoadBackup("backup-b64.json"); err == nil {
			t.Error("invalid base64 payload must be rejected")
		}
	})
	t.Run("empty payload", func(t *testing.T) {
		bad := goodSector
		bad.RawB64 = ""
		write(t, "backup-empty.json", BackupFile{Kind: "strikehub-backup", Version: 1,
			Config: Config{Mode: ModeOnboard}, Profiles: []ProfileSector{bad}})
		if _, err := LoadBackup("backup-empty.json"); err == nil {
			t.Error("empty sector payload must be rejected")
		}
	})
}

func TestListBackups(t *testing.T) {
	useTempDir(t)
	cfg := DefaultConfig()
	for i := 0; i < 2; i++ {
		if _, err := SaveBackup(cfg, nil); err != nil {
			t.Fatal(err)
		}
	}
	names, err := ListBackups()
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 2 {
		t.Fatalf("expected 2 backups, got %v", names)
	}
	for _, n := range names {
		if !strings.HasPrefix(n, "backup-") || !strings.HasSuffix(n, ".json") {
			t.Errorf("unexpected backup name %q", n)
		}
	}
}

// TestValidateRejectsDuplicateMappings pins review H2: two entries claiming
// the same slot or the same sector describe an inconsistent document — the
// device cannot hold both and a restore would write one over the other.
func TestValidateRejectsDuplicateMappings(t *testing.T) {
	sector := func(slot, num int) ProfileSector {
		return ProfileSector{Slot: slot, Sector: num, Enabled: true, Name: "x",
			RawB64: base64.StdEncoding.EncodeToString(make([]byte, 16))}
	}
	bf := func(profiles ...ProfileSector) *BackupFile {
		return &BackupFile{Kind: "strikehub-backup", Version: 1,
			Config: Config{Mode: ModeOnboard}, Profiles: profiles}
	}

	t.Run("duplicate slot", func(t *testing.T) {
		err := bf(sector(1, 1), sector(1, 2)).Validate()
		if err == nil || !strings.Contains(err.Error(), "duplicate slot 1") {
			t.Errorf("duplicate slot must be rejected, got: %v", err)
		}
	})
	t.Run("duplicate sector", func(t *testing.T) {
		err := bf(sector(1, 1), sector(2, 1)).Validate()
		if err == nil || !strings.Contains(err.Error(), "duplicate sector 1") {
			t.Errorf("duplicate sector must be rejected, got: %v", err)
		}
	})
	t.Run("unique mappings accepted", func(t *testing.T) {
		// Valid v1 documents with distinct slot/sector pairs still pass —
		// compatibility is preserved (review H2).
		if err := bf(sector(1, 1), sector(2, 2), sector(3, 3), sector(4, 4)).Validate(); err != nil {
			t.Errorf("unique mappings must be accepted, got: %v", err)
		}
	})
}

// TestBaseXDGConfigHome pins the review-L1 base-directory rule: a set,
// non-empty XDG_CONFIG_HOME wins, and Base() creates nothing on disk
// (only Dir() creates directories).
func TestBaseXDGConfigHome(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)
	t.Setenv("HOME", t.TempDir()) // the fallback must not kick in

	got, err := Base()
	if err != nil {
		t.Fatalf("Base: %v", err)
	}
	if got != base {
		t.Errorf("Base() = %q, want %q", got, base)
	}
	if _, err := os.Lstat(filepath.Join(base, "strikehub")); !os.IsNotExist(err) {
		t.Errorf("Base() created the strikehub subdir (err=%v)", err)
	}
}

// TestBaseHomeFallback covers the unset/empty XDG_CONFIG_HOME case: the
// base is $HOME/.config, also uncreated.
func TestBaseHomeFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", home)

	got, err := Base()
	if err != nil {
		t.Fatalf("Base: %v", err)
	}
	if want := filepath.Join(home, ".config"); got != want {
		t.Errorf("Base() = %q, want %q", got, want)
	}
	if _, err := os.Lstat(filepath.Join(home, ".config")); !os.IsNotExist(err) {
		t.Errorf("Base() created ~/.config (err=%v)", err)
	}
}

// TestBaseNoHomeErrors: with neither XDG_CONFIG_HOME nor HOME set, the
// UserHomeDir failure must propagate rather than yielding a bogus base.
func TestBaseNoHomeErrors(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")

	if _, err := Base(); err == nil {
		t.Error("Base() must fail when neither XDG_CONFIG_HOME nor HOME is set")
	}
}

// TestDirUsesBaseAndCreates: Dir() places strikehub under Base() and
// creates it.
func TestDirUsesBaseAndCreates(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)

	dir, err := Dir()
	if err != nil {
		t.Fatalf("Dir: %v", err)
	}
	if want := filepath.Join(base, "strikehub"); dir != want {
		t.Errorf("Dir() = %q, want %q", dir, want)
	}
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
		t.Errorf("Dir() did not create %q (err=%v)", dir, err)
	}
}

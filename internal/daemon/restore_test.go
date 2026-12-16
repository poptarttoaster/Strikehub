package daemon

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"strikehub/internal/hidpp"
	"strikehub/internal/store"
)

// ---------------------------------------------------------------------------
// Fake sector device (review H2 acceptance: hermetic, no hardware)
// ---------------------------------------------------------------------------

// fakeSectorDev records every device call so tests can assert ordering and
// counts, and injects errors at chosen points. It satisfies sectorDevice.
type fakeSectorDev struct {
	info     hidpp.ProfileInfo
	infoErr  error
	profiles []hidpp.Profile // pre-restore state, returned by the first Profiles() call
	post     []hidpp.Profile // later Profiles() calls (cache refresh); nil = same as profiles
	writeErr map[int]error   // sector -> injected write error
	enableEr map[int]error   // slot -> injected enable error

	calls     []string // ordered call log: "info", "profiles", "write:N", "enable:N"
	writes    []int    // sectors passed to WriteSectorRaw, in order (attempts included)
	enabled   []int    // slots passed to SetProfileEnabled, in order
	profCalls int
}

func (f *fakeSectorDev) ProfileInfo() (hidpp.ProfileInfo, error) {
	f.calls = append(f.calls, "info")
	return f.info, f.infoErr
}

func (f *fakeSectorDev) Profiles() ([]hidpp.Profile, error) {
	f.calls = append(f.calls, "profiles")
	f.profCalls++
	if f.profCalls == 1 {
		return f.profiles, nil
	}
	if f.post != nil {
		return f.post, nil
	}
	return f.profiles, nil
}

func (f *fakeSectorDev) WriteSectorRaw(sector int, data []byte) error {
	f.calls = append(f.calls, fmt.Sprintf("write:%d", sector))
	f.writes = append(f.writes, sector)
	if err, ok := f.writeErr[sector]; ok {
		return err
	}
	return nil
}

func (f *fakeSectorDev) SetProfileEnabled(index int, enabled bool) error {
	f.calls = append(f.calls, fmt.Sprintf("enable:%d", index))
	f.enabled = append(f.enabled, index)
	if err, ok := f.enableEr[index]; ok {
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// Fixtures: sectors with valid trailing CRCs, exactly like real device reads
// ---------------------------------------------------------------------------

// crc16Fixture is CRC-16/CCITT-FALSE (init 0xFFFF, poly 0x1021), mirroring
// the device checksum so test sectors carry valid CRCs. hidpp keeps crc16
// unexported; if this copy ever diverges, the valid fixtures below are
// rejected by hidpp.VerifySectorCRC and the tests fail loudly.
func crc16Fixture(data []byte) uint16 {
	crc := uint16(0xFFFF)
	for _, b := range data {
		crc ^= uint16(b) << 8
		for i := 0; i < 8; i++ {
			if crc&0x8000 != 0 {
				crc = (crc << 1) ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// fixtureSector builds a valid sector payload of the given size:
// deterministic bytes plus a correct trailing CRC-16.
func fixtureSector(size int, seed byte) []byte {
	raw := make([]byte, size)
	for i := range raw {
		raw[i] = seed + byte(i*7)
	}
	crc := crc16Fixture(raw[:size-2])
	raw[size-2] = byte(crc >> 8)
	raw[size-1] = byte(crc & 0xFF)
	return raw
}

func fixtureProfileSlot(slot, sector int, enabled bool, size int, seed byte) store.ProfileSector {
	return store.ProfileSector{
		Slot:    slot,
		Sector:  sector,
		Enabled: enabled,
		Name:    fmt.Sprintf("slot%d", slot),
		RawB64:  base64.StdEncoding.EncodeToString(fixtureSector(size, seed)),
	}
}

// useTempConfig points the store directory at a fresh temp dir (same pattern
// as the store tests) so recovery backups land somewhere hermetic.
func useTempConfig(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)
	dir, err := store.Dir()
	if err != nil {
		t.Fatalf("store.Dir: %v", err)
	}
	return dir
}

const h2SectorSize = 255

// ---------------------------------------------------------------------------
// H2 acceptance 1: a later invalid sector means zero writes
// ---------------------------------------------------------------------------

// TestRestorePreflightLateBadSectorZeroWrites: the corrupt sector is third in
// the document; the preflight must catch it before the first flash write —
// zero writes, and no recovery backup file (nothing changed, so nothing needs
// rolling back).
func TestRestorePreflightLateBadSectorZeroWrites(t *testing.T) {
	dir := useTempConfig(t)
	f := &fakeSectorDev{
		info: hidpp.ProfileInfo{SectorSize: h2SectorSize, Count: 5},
		profiles: []hidpp.Profile{
			{Index: 1, Sector: 1, Enabled: true, Raw: fixtureSector(h2SectorSize, 1)},
		},
	}
	bf := &store.BackupFile{
		Kind:    "strikehub-backup",
		Version: 1,
		Config:  *store.DefaultConfig(),
		Profiles: []store.ProfileSector{
			fixtureProfileSlot(1, 1, true, h2SectorSize, 1),
			fixtureProfileSlot(2, 2, true, h2SectorSize, 2),
		},
	}
	// Corrupt the third sector's payload after its CRC was computed.
	bad := fixtureSector(h2SectorSize, 3)
	bad[100] ^= 0xFF
	bf.Profiles = append(bf.Profiles, store.ProfileSector{
		Slot: 3, Sector: 3, Enabled: true, Name: "slot3",
		RawB64: base64.StdEncoding.EncodeToString(bad),
	})

	d := silentDaemon(t)
	recPath, err := d.restoreSectors(f, bf)
	if err == nil {
		t.Fatal("preflight accepted a document with a corrupt sector")
	}
	if len(f.writes) != 0 {
		t.Errorf("preflight failure must mean zero writes, got %d write attempts %v", len(f.writes), f.writes)
	}
	if recPath != "" {
		t.Errorf("a refused restore must not create a recovery backup, got %s", recPath)
	}
	for _, want := range []string{"restore refused", "CRC mismatch", "zero writes"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q, got: %v", want, err)
		}
	}
	entries, rerr := os.ReadDir(dir)
	if rerr != nil {
		t.Fatalf("read config dir: %v", rerr)
	}
	if len(entries) != 0 {
		t.Errorf("refused restore must touch nothing on disk, dir has %v", entries)
	}
}

// TestRestorePreflightWrongSizeRejected: a payload whose length differs from
// the device's SectorSize is rejected before any write (the old code only
// checked a plausible range).
func TestRestorePreflightWrongSizeRejected(t *testing.T) {
	useTempConfig(t)
	f := &fakeSectorDev{
		info:     hidpp.ProfileInfo{SectorSize: h2SectorSize, Count: 5},
		profiles: []hidpp.Profile{{Index: 1, Sector: 1, Enabled: true, Raw: fixtureSector(h2SectorSize, 1)}},
	}
	// Valid CRC for 200 bytes, but the device sector is 255.
	bf := &store.BackupFile{
		Kind:    "strikehub-backup",
		Version: 1,
		Config:  *store.DefaultConfig(),
		Profiles: []store.ProfileSector{
			fixtureProfileSlot(1, 1, true, 200, 4),
		},
	}
	d := silentDaemon(t)
	if _, err := d.restoreSectors(f, bf); err == nil {
		t.Fatal("preflight accepted a payload of the wrong size")
	} else if !strings.Contains(err.Error(), "200 bytes") || !strings.Contains(err.Error(), "255") {
		t.Errorf("error should name both sizes, got: %v", err)
	}
	if len(f.writes) != 0 {
		t.Errorf("wrong-size rejection must mean zero writes, got %v", f.writes)
	}
}

// TestRestorePreflightDuplicateMappingRejected: two entries claiming the same
// slot are inconsistent and refused before any write.
func TestRestorePreflightDuplicateMappingRejected(t *testing.T) {
	useTempConfig(t)
	f := &fakeSectorDev{
		info:     hidpp.ProfileInfo{SectorSize: h2SectorSize, Count: 5},
		profiles: []hidpp.Profile{{Index: 1, Sector: 1, Enabled: true, Raw: fixtureSector(h2SectorSize, 1)}},
	}
	bf := &store.BackupFile{
		Kind:    "strikehub-backup",
		Version: 1,
		Config:  *store.DefaultConfig(),
		Profiles: []store.ProfileSector{
			fixtureProfileSlot(1, 1, true, h2SectorSize, 1),
			fixtureProfileSlot(2, 2, true, h2SectorSize, 2),
			fixtureProfileSlot(1, 3, true, h2SectorSize, 3), // duplicate slot 1
		},
	}
	d := silentDaemon(t)
	if _, err := d.restoreSectors(f, bf); err == nil {
		t.Fatal("preflight accepted a duplicate slot mapping")
	} else if !strings.Contains(err.Error(), "duplicate slot 1") {
		t.Errorf("error should name the duplicate slot, got: %v", err)
	}
	if len(f.writes) != 0 {
		t.Errorf("duplicate-mapping rejection must mean zero writes, got %v", f.writes)
	}
}

// TestRestorePreflightInfoUnreadableRejected: the layout metadata is required,
// never optional — an unreadable ProfileInfo refuses the restore with zero
// writes (the old code made the range check conditional on it succeeding,
// silently skipping validation when the read failed).
func TestRestorePreflightInfoUnreadableRejected(t *testing.T) {
	useTempConfig(t)
	f := &fakeSectorDev{
		infoErr: errors.New("device error 0x08 (busy)"),
	}
	bf := &store.BackupFile{
		Kind:    "strikehub-backup",
		Version: 1,
		Config:  *store.DefaultConfig(),
		Profiles: []store.ProfileSector{
			fixtureProfileSlot(1, 1, true, h2SectorSize, 1),
		},
	}
	d := silentDaemon(t)
	if _, err := d.restoreSectors(f, bf); err == nil {
		t.Fatal("restore proceeded with unreadable layout metadata")
	} else if !strings.Contains(err.Error(), "unreadable onboard layout metadata") {
		t.Errorf("error should name the unreadable metadata, got: %v", err)
	}
	if len(f.writes) != 0 {
		t.Errorf("unreadable metadata must mean zero writes, got %v", f.writes)
	}
}

// ---------------------------------------------------------------------------
// H-restore-coverage: the recovery snapshot must cover every target sector
// ---------------------------------------------------------------------------

// TestRestoreRefusesWhenSnapshotMissesTargetSector pins review
// H-restore-coverage with the reproduced case: a 5-slot layout where
// Profiles() returns only sector 1 (the other slots were skipped, e.g. by a
// transiently-bad read) while the backup carries a CRC-valid sector 2. The
// restore must be refused before any hardware write: the error names the
// missing slot and sector, zero sectors are written, and no recovery file is
// created — a refused restore touches nothing.
func TestRestoreRefusesWhenSnapshotMissesTargetSector(t *testing.T) {
	dir := useTempConfig(t)
	f := &fakeSectorDev{
		info: hidpp.ProfileInfo{SectorSize: h2SectorSize, Count: 5},
		profiles: []hidpp.Profile{
			{Index: 1, Sector: 1, Enabled: true, Raw: fixtureSector(h2SectorSize, 1)},
			// Sectors 2..5: Profiles() skipped them — no recoverable copy.
		},
	}
	d := silentDaemon(t)
	bf := &store.BackupFile{
		Kind:    "strikehub-backup",
		Version: 1,
		Config:  *store.DefaultConfig(),
		Profiles: []store.ProfileSector{
			fixtureProfileSlot(1, 1, true, h2SectorSize, 1),
			fixtureProfileSlot(2, 2, true, h2SectorSize, 2), // valid CRC, no snapshot copy
		},
	}

	recPath, err := d.restoreSectors(f, bf)
	if err == nil {
		t.Fatal("restore proceeded although the snapshot misses target sector 2")
	}
	for _, want := range []string{"restore refused", "sector 2", "slot 2", "zero writes"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should name the missing sector/slot (%q), got: %v", want, err)
		}
	}
	if len(f.writes) != 0 {
		t.Errorf("coverage refusal must mean zero writes, got %v", f.writes)
	}
	if len(f.enabled) != 0 {
		t.Errorf("coverage refusal must mean zero control-sector writes, got %v", f.enabled)
	}
	if recPath != "" {
		t.Errorf("a refused restore must not create a recovery backup, got %s", recPath)
	}
	entries, rerr := os.ReadDir(dir)
	if rerr != nil {
		t.Fatalf("read config dir: %v", rerr)
	}
	if len(entries) != 0 {
		t.Errorf("refused restore must touch nothing on disk, dir has %v", entries)
	}
}

// TestRestoreRefusesOnBadSnapshotSector: the snapshot covers the target
// sector but not with usable content — a corrupted payload (CRC mismatch) or
// a disagreeing slot/sector mapping must refuse the restore too, naming the
// slot and sector, with zero writes and no recovery file.
func TestRestoreRefusesOnBadSnapshotSector(t *testing.T) {
	newDoc := func(slot, sector int) *store.BackupFile {
		return &store.BackupFile{
			Kind:    "strikehub-backup",
			Version: 1,
			Config:  *store.DefaultConfig(),
			Profiles: []store.ProfileSector{
				fixtureProfileSlot(slot, sector, true, h2SectorSize, 2),
			},
		}
	}

	t.Run("corrupt snapshot payload", func(t *testing.T) {
		useTempConfig(t)
		bad := fixtureSector(h2SectorSize, 4)
		bad[100] ^= 0xFF // corrupt the payload after its CRC was computed
		f := &fakeSectorDev{
			info: hidpp.ProfileInfo{SectorSize: h2SectorSize, Count: 5},
			profiles: []hidpp.Profile{
				{Index: 2, Sector: 2, Enabled: true, Raw: bad},
			},
		}
		d := silentDaemon(t)
		recPath, err := d.restoreSectors(f, newDoc(2, 2))
		if err == nil {
			t.Fatal("restore proceeded on a corrupt recovery snapshot")
		}
		for _, want := range []string{"restore refused", "sector 2", "slot 2", "CRC", "zero writes"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error should name the corrupt snapshot sector (%q), got: %v", want, err)
			}
		}
		if len(f.writes) != 0 || recPath != "" {
			t.Errorf("corrupt-snapshot refusal must mean zero writes and no recovery file (writes %v, rec %q)", f.writes, recPath)
		}
	})

	t.Run("slot/sector mapping mismatch", func(t *testing.T) {
		useTempConfig(t)
		f := &fakeSectorDev{
			info: hidpp.ProfileInfo{SectorSize: h2SectorSize, Count: 5},
			profiles: []hidpp.Profile{
				// The device maps sector 3 to slot 3; the document claims slot 2.
				{Index: 3, Sector: 3, Enabled: true, Raw: fixtureSector(h2SectorSize, 3)},
			},
		}
		d := silentDaemon(t)
		recPath, err := d.restoreSectors(f, newDoc(2, 3))
		if err == nil {
			t.Fatal("restore proceeded on a slot/sector mapping mismatch")
		}
		for _, want := range []string{"restore refused", "mapping mismatch", "slot 2", "sector 3", "zero writes"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error should name the mapping mismatch (%q), got: %v", want, err)
			}
		}
		if len(f.writes) != 0 || recPath != "" {
			t.Errorf("mapping refusal must mean zero writes and no recovery file (writes %v, rec %q)", f.writes, recPath)
		}
	})
}

// ---------------------------------------------------------------------------
// H2 acceptance 2: mid-write failure produces a precise recovery message
// ---------------------------------------------------------------------------

// TestRestoreMidWriteFailureReportsRecovery: the third sector write fails;
// the error states exactly what was written, what failed and where the
// recovery backup of the pre-restore state lives — and that backup really
// exists and holds the pre-restore snapshot. The snapshot covers every
// target sector (the coverage gate of review H-restore-coverage lets the
// restore through), so the mid-write failure reporting is exercised, not a
// pre-write refusal.
func TestRestoreMidWriteFailureReportsRecovery(t *testing.T) {
	useTempConfig(t)
	injected := errors.New("device error 0x08 (busy)")
	f := &fakeSectorDev{
		info: hidpp.ProfileInfo{SectorSize: h2SectorSize, Count: 5},
		profiles: []hidpp.Profile{
			{Index: 1, Sector: 1, Enabled: true, Raw: fixtureSector(h2SectorSize, 9)},
			{Index: 2, Sector: 2, Enabled: true, Raw: fixtureSector(h2SectorSize, 8)},
			{Index: 3, Sector: 3, Enabled: true, Raw: fixtureSector(h2SectorSize, 7)},
		},
		writeErr: map[int]error{3: injected},
	}
	d := silentDaemon(t)
	bf := &store.BackupFile{
		Kind:    "strikehub-backup",
		Version: 1,
		Config:  *store.DefaultConfig(),
		Profiles: []store.ProfileSector{
			fixtureProfileSlot(1, 1, true, h2SectorSize, 1),
			fixtureProfileSlot(2, 2, true, h2SectorSize, 2),
			fixtureProfileSlot(3, 3, true, h2SectorSize, 3),
		},
	}

	recPath, err := d.restoreSectors(f, bf)
	if err == nil {
		t.Fatal("injected write failure did not surface")
	}
	if len(f.writes) != 3 || f.writes[0] != 1 || f.writes[1] != 2 || f.writes[2] != 3 {
		t.Errorf("expected sectors 1, 2 written then 3 attempted, got %v", f.writes)
	}
	for _, want := range []string{
		"sector 3",
		"after 2 earlier sector(s) were written",
		injected.Error(),
		"recovery backup of the pre-restore state",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("recovery message missing %q: %v", want, err)
		}
	}
	if recPath == "" {
		t.Fatal("mid-write failure must return the recovery backup path")
	}
	if !strings.Contains(err.Error(), recPath) {
		t.Errorf("recovery message should name the backup path %s, got: %v", recPath, err)
	}
	if _, serr := os.Stat(recPath); serr != nil {
		t.Errorf("recovery backup file missing: %v", serr)
	}
	// Coverage assertion (review H-restore-coverage): the recovery backup
	// holds the pre-restore snapshot of every target sector — including the
	// two sectors the restore already overwrote — with the device's original
	// contents, so the mid-write state is fully recoverable.
	got, lerr := store.LoadBackup(filepath.Base(recPath))
	if lerr != nil {
		t.Fatalf("recovery backup unreadable: %v", lerr)
	}
	if len(got.Profiles) != 3 {
		t.Fatalf("recovery backup should cover all 3 target sectors, got %+v", got.Profiles)
	}
	for i, want := range []struct {
		slot, sector int
		seed         byte
	}{
		{1, 1, 9}, {2, 2, 8}, {3, 3, 7},
	} {
		ps := got.Profiles[i]
		if ps.Slot != want.slot || ps.Sector != want.sector {
			t.Errorf("recovery snapshot entry %d: got slot %d sector %d, want slot %d sector %d",
				i, ps.Slot, ps.Sector, want.slot, want.sector)
			continue
		}
		raw, derr := base64.StdEncoding.DecodeString(ps.RawB64)
		if derr != nil {
			t.Errorf("recovery snapshot sector %d: bad base64: %v", want.sector, derr)
			continue
		}
		if !bytes.Equal(raw, fixtureSector(h2SectorSize, want.seed)) {
			t.Errorf("recovery snapshot sector %d does not hold the pre-restore contents", want.sector)
		}
	}
}

// TestRestoreEnableFlagFailureReportsRecovery: the control-sector write for a
// differing enabled flag fails after all data sectors were written; the error
// says so and names the recovery backup.
func TestRestoreEnableFlagFailureReportsRecovery(t *testing.T) {
	useTempConfig(t)
	injected := errors.New("device error 0x07 (control sector)")
	f := &fakeSectorDev{
		info: hidpp.ProfileInfo{SectorSize: h2SectorSize, Count: 5},
		profiles: []hidpp.Profile{
			{Index: 1, Sector: 1, Enabled: true, Raw: fixtureSector(h2SectorSize, 1)},
			{Index: 2, Sector: 2, Enabled: false, Raw: fixtureSector(h2SectorSize, 2)},
			{Index: 3, Sector: 3, Enabled: true, Raw: fixtureSector(h2SectorSize, 3)},
		},
		enableEr: map[int]error{2: injected},
	}
	d := silentDaemon(t)
	bf := &store.BackupFile{
		Kind:    "strikehub-backup",
		Version: 1,
		Config:  *store.DefaultConfig(),
		Profiles: []store.ProfileSector{
			fixtureProfileSlot(1, 1, true, h2SectorSize, 1),  // unchanged flag
			fixtureProfileSlot(2, 2, true, h2SectorSize, 2),  // differs → enable fails
			fixtureProfileSlot(3, 3, false, h2SectorSize, 3), // differs
		},
	}

	recPath, err := d.restoreSectors(f, bf)
	if err == nil {
		t.Fatal("injected enable failure did not surface")
	}
	if len(f.writes) != 3 {
		t.Errorf("all data sectors should have been written before the enable failure, got %v", f.writes)
	}
	if len(f.enabled) != 1 || f.enabled[0] != 2 {
		t.Errorf("only the differing slot 2 should be enabled, got %v", f.enabled)
	}
	for _, want := range []string{"slot 2", "after all data sectors were written", injected.Error(), "recovery backup"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q: %v", want, err)
		}
	}
	if recPath == "" {
		t.Fatal("enable failure must return the recovery backup path")
	}
}

// ---------------------------------------------------------------------------
// Valid v1 documents keep working; ordering and same-device tie
// ---------------------------------------------------------------------------

// TestRestoreValidV1AcceptedAndOrdered: a fully valid v1 backup restores with
// zero errors. The call log pins the pipeline order — layout metadata,
// snapshot, all data writes, then only the differing enabled flags (control
// sector), then the cache refresh — all against the one fake device instance,
// which is the same-device tie the review asks for.
func TestRestoreValidV1AcceptedAndOrdered(t *testing.T) {
	useTempConfig(t)
	f := &fakeSectorDev{
		info: hidpp.ProfileInfo{SectorSize: h2SectorSize, Count: 5},
		profiles: []hidpp.Profile{
			{Index: 1, Sector: 1, Enabled: true, Raw: fixtureSector(h2SectorSize, 1)},
			{Index: 2, Sector: 2, Enabled: false, Raw: fixtureSector(h2SectorSize, 2)},
			{Index: 3, Sector: 3, Enabled: true, Raw: fixtureSector(h2SectorSize, 3)},
		},
	}
	d := silentDaemon(t)
	bf := &store.BackupFile{
		Kind:    "strikehub-backup",
		Version: 1,
		Config:  *store.DefaultConfig(),
		Profiles: []store.ProfileSector{
			fixtureProfileSlot(1, 1, true, h2SectorSize, 1),  // flag unchanged
			fixtureProfileSlot(2, 2, true, h2SectorSize, 2),  // flag differs
			fixtureProfileSlot(3, 3, false, h2SectorSize, 3), // flag differs
		},
	}

	recPath, err := d.restoreSectors(f, bf)
	if err != nil {
		t.Fatalf("valid v1 restore failed: %v", err)
	}
	if recPath == "" {
		t.Fatal("successful restore should return the recovery backup path")
	}
	want := []string{
		"info", "profiles",
		"write:1", "write:2", "write:3",
		"enable:2", "enable:3", // slot 1 unchanged → no control-sector write
		"profiles", // cache refresh, same session
	}
	if strings.Join(f.calls, ",") != strings.Join(want, ",") {
		t.Errorf("call order mismatch:\n got %v\nwant %v", f.calls, want)
	}
	if len(f.enabled) != 2 || f.enabled[0] != 2 || f.enabled[1] != 3 {
		t.Errorf("enabled flags should be set only where they differ, got %v", f.enabled)
	}
}

// TestRestoreConfigOnlyOffline: a backup with no onboard sectors restores
// offline — recovery snapshot (config-only), config saved, no device needed.
// Exercises the outer restore() path end to end, hermetically.
func TestRestoreConfigOnlyOffline(t *testing.T) {
	useTempConfig(t)

	// Pre-restore config differs from the backup's config so the swap is
	// observable.
	pre := store.DefaultConfig()
	pre.LastActiveSlot = 1
	var logs []string
	d := New(pre, func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})

	backup := store.DefaultConfig()
	backup.LastActiveSlot = 3
	backup.Mode = store.ModeOnboard
	path, err := store.SaveBackup(backup, nil) // zero profiles → config-only
	if err != nil {
		t.Fatalf("SaveBackup: %v", err)
	}

	if err := d.restore(filepath.Base(path)); err != nil {
		t.Fatalf("config-only restore failed: %v", err)
	}

	d.mu.Lock()
	got := *d.cfg
	d.mu.Unlock()
	if got.LastActiveSlot != 3 {
		t.Errorf("config not restored: LastActiveSlot = %d, want 3", got.LastActiveSlot)
	}

	// The recovery backup holds the pre-restore config, and the new config
	// was saved to disk.
	var recPath string
	for _, line := range logs {
		if strings.HasPrefix(line, "recovery backup before restore: ") {
			recPath = strings.TrimPrefix(line, "recovery backup before restore: ")
		}
	}
	if recPath == "" {
		t.Fatalf("no recovery backup logged; logs: %v", logs)
	}
	if _, serr := os.Stat(recPath); serr != nil {
		t.Errorf("recovery backup file missing: %v", serr)
	}
	rec, lerr := store.LoadBackup(filepath.Base(recPath))
	if lerr != nil {
		t.Fatalf("recovery backup unreadable: %v", lerr)
	}
	if rec.Config.LastActiveSlot != 1 {
		t.Errorf("recovery backup should hold the pre-restore config (slot 1), got %+v", rec.Config)
	}
	if len(rec.Profiles) != 0 {
		t.Errorf("offline snapshot should be config-only, got %d sectors", len(rec.Profiles))
	}
	dir, derr := store.Dir()
	if derr != nil {
		t.Fatalf("store.Dir: %v", derr)
	}
	if _, cerr := os.Stat(filepath.Join(dir, "config.json")); cerr != nil {
		t.Errorf("config.json not saved: %v", cerr)
	}
}

// ---------------------------------------------------------------------------
// Import: version gate (H2 — "apply equivalent checks to import")
// ---------------------------------------------------------------------------

// TestImportVersionGate: the export version is now checked. Unknown and
// missing versions are refused before any device use; a valid v1 document
// passes the gate and reaches the device stage (offline: ErrNotConnected).
func TestImportVersionGate(t *testing.T) {
	d := silentDaemon(t)
	d.mu.Lock()
	d.cfg.Mode = store.ModeOnboard
	d.profiles = []hidpp.Profile{{Index: 1, Sector: 1, Enabled: true}}
	d.mu.Unlock()

	rawB64 := base64.StdEncoding.EncodeToString(fixtureSector(h2SectorSize, 5))

	t.Run("future version", func(t *testing.T) {
		doc := map[string]any{"kind": "strikehub-profile", "version": 2.0, "raw": rawB64}
		err := d.ImportProfile(doc, 1)
		if err == nil || !strings.Contains(err.Error(), "unsupported profile export version") {
			t.Errorf("version 2 must be refused, got: %v", err)
		}
	})
	t.Run("missing version", func(t *testing.T) {
		doc := map[string]any{"kind": "strikehub-profile", "raw": rawB64}
		err := d.ImportProfile(doc, 1)
		if err == nil || !strings.Contains(err.Error(), "no version field") {
			t.Errorf("unversioned document must be refused, got: %v", err)
		}
	})
	t.Run("valid v1 reaches device stage", func(t *testing.T) {
		doc := map[string]any{"kind": "strikehub-profile", "version": 1.0, "raw": rawB64}
		err := d.ImportProfile(doc, 1)
		// Offline: the version gate passed, the slot mapped, and the import
		// stopped at the device requirement — nothing written.
		if !errors.Is(err, ErrNotConnected) {
			t.Errorf("valid v1 import should reach the device stage offline, got: %v", err)
		}
	})
}

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"strikehub/internal/store"
)

// The expected Exec values below are the exact file-level bytes verified
// end-to-end against GLib 2.90 and desktop-file-validate 0.29 (real files,
// real launches, argv recorded): GKeyFile unescapes \\ \n \t \r and drops
// the key for any other backslash sequence, g_shell_parse_argv collapses
// the double-backslash forms inside quotes, and GLib expands %% to % before
// shell-parsing. See docs/reliability-pass.md (finding L1) for the probe
// matrix.

func TestDesktopExecArg(t *testing.T) {
	tests := []struct {
		name string
		arg  string
		want string
	}{
		// No reserved character: no quoting; percent still doubled.
		{"plain", "/usr/local/bin/strikehubd", "/usr/local/bin/strikehubd"},
		{"percent unquoted doubled", "/opt/50%/strikehubd", "/opt/50%%/strikehubd"},
		// Space forces whole-arg quoting (the reviewed bug); the space
		// itself stays raw inside the quotes.
		{"space", "/home/u/My Games/strikehubd", `"/home/u/My Games/strikehubd"`},
		// Reserved characters that need no escape form stay raw.
		{"angle", "/tmp/a>b<c/x", `"/tmp/a>b<c/x"`},
		{"squote", "/tmp/sing'le/x", `"/tmp/sing'le/x"`},
		{"pipe amp", "/tmp/a|b&c/x", `"/tmp/a|b&c/x"`},
		{"tilde hash", "/tmp/a~b#c/x", `"/tmp/a~b#c/x"`},
		{"star question", "/tmp/a*b?c/x", `"/tmp/a*b?c/x"`},
		{"parens", "/tmp/a(b)c/x", `"/tmp/a(b)c/x"`},
		{"semicolon", "/tmp/a;b/x", `"/tmp/a;b/x"`},
		// Escape-form characters: file-level backslash runs the key-file
		// layer reduces, and the shell layer collapses, to the literal.
		{"backslash", "/tmp/back\\slash/x", `"/tmp/back\\\\slash/x"`},
		{"dollar", "/tmp/dol$lar/x", `"/tmp/dol\\$lar/x"`},
		{"backtick", "/tmp/bac`tick/x", `"/tmp/bac\\` + "`" + `tick/x"`},
		{"dquote", `/tmp/qu"ote/x`, `"/tmp/qu\\"ote/x"`},
		// Composites.
		{"backslash dollar", `/tmp/a\$b/x`, `"/tmp/a\\\\\\$b/x"`},
		{"trailing backslash", `/tmp/foo\`, `"/tmp/foo\\\\"`},
		// Control characters as two-byte key-file escapes, not raw bytes
		// (desktop-file-validate rejects control characters in values).
		{"newline", "/tmp/new\nline/x", `"/tmp/new\nline/x"`},
		{"tab", "/tmp/tab\tchar/x", `"/tmp/tab\tchar/x"`},
		{"carriage return", "/tmp/car\rriage/x", `"/tmp/car\rriage/x"`},
		// Everything at once: space quotes, then each escape form.
		{
			name: "kitchen sink",
			arg:  `/tmp/a b$c\d"e` + "`" + `f%g/x`,
			want: `"/tmp/a b\\$c\\\\d\\"e\\` + "`" + `f%%g/x"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := desktopExecArg(tt.arg); got != tt.want {
				t.Errorf("desktopExecArg(%q)\n got %q\nwant %q", tt.arg, got, tt.want)
			}
		})
	}
}

// keyFileEscapesValid reports whether every backslash in s begins an escape
// GKeyFile's file parser accepts (\\ \n \t \r). Any other backslash
// sequence — \$ \" \` or even \s — makes GKeyFile drop the whole Exec key
// (or mangle \s into a space), so the entry silently fails to load.
func keyFileEscapesValid(s string) bool {
	for i := 0; i < len(s); {
		if s[i] != '\\' {
			i++
			continue
		}
		if i+1 >= len(s) {
			return false
		}
		switch s[i+1] {
		case '\\', 'n', 't', 'r':
			i += 2
		default:
			return false
		}
	}
	return true
}

// TestDesktopExecArgKeyFileSafe sweeps every printable ASCII character:
// the encoding must never contain a key-file-invalid escape, and quoting
// must trigger exactly on the spec's reserved characters plus control
// characters (percent is a field-code introducer, not reserved, so it
// doubles without forcing quotes).
func TestDesktopExecArgKeyFileSafe(t *testing.T) {
	const reserved = " \t\n'\\><~|&;$*?#()\"`"
	for c := 1; c < 127; c++ {
		arg := "/tmp/x" + string(rune(c)) + "/y"
		got := desktopExecArg(arg)
		if !keyFileEscapesValid(got) {
			t.Errorf("char %#x (%q): encoded %q contains a key-file-invalid escape", c, arg, got)
		}
		needQuote := c < 0x20 || c == 0x7f || strings.IndexByte(reserved, byte(c)) >= 0
		quoted := strings.HasPrefix(got, `"`) && strings.HasSuffix(got, `"`) && len(got) >= 2
		if quoted != needQuote {
			t.Errorf("char %#x (%q): encoded %q quoted=%v, want %v", c, arg, got, quoted, needQuote)
		}
	}
}

func TestAutostartContent(t *testing.T) {
	want := "[Desktop Entry]\n" +
		"Type=Application\n" +
		"Name=StrikeHub\n" +
		"Comment=StrikeHub daemon for the Logitech PRO X2 SUPERSTRIKE\n" +
		"Exec=/usr/local/bin/strikehubd\n" +
		"Terminal=false\n" +
		"X-GNOME-Autostart-enabled=true\n"
	if got := autostartContent("/usr/local/bin/strikehubd"); got != want {
		t.Errorf("autostartContent plain:\n got %q\nwant %q", got, want)
	}
	// A path with a reserved character keeps the entry loadable.
	got := autostartContent("/home/u/My Games/strikehubd")
	if !strings.Contains(got, "Exec=\"/home/u/My Games/strikehubd\"\n") {
		t.Errorf("autostartContent space path: Exec line not quoted:\n%s", got)
	}
}

// TestSetAutostartXDGConfigHome pins the review-L1 placement rule: the
// entry follows XDG_CONFIG_HOME like the rest of the config, never a
// hardcoded ~/.config, and the on/off transitions persist to the config
// file and the filesystem consistently.
func TestSetAutostartXDGConfigHome(t *testing.T) {
	xdg := t.TempDir()
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("HOME", home)
	d := silentDaemon(t)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	wantExec := "Exec=" + desktopExecArg(exe)

	if err := d.setAutostart(true); err != nil {
		t.Fatalf("setAutostart(true): %v", err)
	}
	path := filepath.Join(xdg, "autostart", "strikehub.desktop")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("entry not written under XDG_CONFIG_HOME: %v", err)
	}
	if !strings.Contains(string(data), wantExec) {
		t.Errorf("entry Exec mismatch:\n got %q\nwant substring %q", data, wantExec)
	}
	leaked := filepath.Join(home, ".config", "autostart", "strikehub.desktop")
	if _, err := os.Lstat(leaked); !os.IsNotExist(err) {
		t.Errorf("entry leaked into $HOME/.config/autostart (err=%v)", err)
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.Autostart {
		t.Error("config not persisted as autostart=true")
	}

	if err := d.setAutostart(false); err != nil {
		t.Fatalf("setAutostart(false): %v", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("entry not removed (err=%v)", err)
	}
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Autostart {
		t.Error("config not persisted as autostart=false")
	}
	// Removing again is a no-op, not an error.
	if err := d.setAutostart(false); err != nil {
		t.Errorf("setAutostart(false) on missing entry: %v", err)
	}
}

// TestSetAutostartHomeFallback covers the no-XDG case: the entry lands in
// $HOME/.config/autostart, the same base the config directory uses.
func TestSetAutostartHomeFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", home)
	d := silentDaemon(t)

	if err := d.setAutostart(true); err != nil {
		t.Fatalf("setAutostart(true): %v", err)
	}
	path := filepath.Join(home, ".config", "autostart", "strikehub.desktop")
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("entry not written under $HOME/.config/autostart: %v", err)
	}
}

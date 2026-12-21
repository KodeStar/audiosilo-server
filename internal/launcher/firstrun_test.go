package launcher

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/backup"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/config"
	"github.com/kodestar/audiosilo-server/internal/store"
	"github.com/kodestar/audiosilo-server/internal/store/storetest"
)

// hintFor runs a later start's hint check and returns what it printed.
func hintFor(t *testing.T, authSvc *auth.Service) string {
	t.Helper()
	var out bytes.Buffer
	signInHint(context.Background(), config.Default(t.TempDir()), authSvc, &out, discardLog())
	return out.String()
}

// The hint (server#369): a start after the banner prints it while no admin has
// signed in with a password, and stops once one has. The admin is named as the
// account is now.
func TestSignInHintUntilAnAdminSignsIn(t *testing.T) {
	ctx := context.Background()
	authSvc := auth.New(storetest.Open(t), time.Now)
	var banner bytes.Buffer
	created, err := ensureAdmin(ctx, config.Default(t.TempDir()), authSvc, &banner, discardLog())
	if err != nil || !created || !strings.Contains(banner.String(), "Admin password") {
		t.Fatalf("ensureAdmin = %v, %v; banner:\n%s", created, err, banner.String())
	}
	// The next start made nothing, and says the admin hasn't signed in.
	if again, err := ensureAdmin(ctx, config.Default(t.TempDir()), authSvc, &banner, discardLog()); err != nil || again {
		t.Fatalf("second ensureAdmin = %v, %v; want no new admin", again, err)
	}
	got := hintFor(t, authSvc)
	for _, want := range []string{"hasn't signed in yet", `as "admin"`, "reset-admin"} {
		if !strings.Contains(got, want) {
			t.Errorf("hint lacks %q:\n%s", want, got)
		}
	}
	// A sign-in by another admin counts as well: someone holds a password.
	if err := authSvc.NoteAdminSignIn(ctx); err != nil {
		t.Fatal(err)
	}
	if got := hintFor(t, authSvc); got != "" {
		t.Errorf("hint after a sign-in = %q, want none", got)
	}
}

// A first start that made the admin but failed before its banner (the auth
// code's write) printed the password nowhere: the admin is recorded all the
// same, so the next start's hint points at reset-admin.
func TestSignInHintAfterAStartThatFailedBeforeTheBanner(t *testing.T) {
	ctx := context.Background()
	db := storetest.Open(t)
	if _, err := db.ExecContext(ctx,
		`CREATE TRIGGER no_auth_codes BEFORE INSERT ON auth_codes BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	authSvc := auth.New(db, time.Now)
	var banner bytes.Buffer
	created, err := ensureAdmin(ctx, config.Default(t.TempDir()), authSvc, &banner, discardLog())
	if err == nil || created || banner.Len() > 0 {
		t.Fatalf("ensureAdmin = %v, %v; want a failure and no banner, got:\n%s", created, err, banner.String())
	}
	if got := hintFor(t, authSvc); !strings.Contains(got, `as "admin"`) || !strings.Contains(got, "reset-admin") {
		t.Errorf("hint after the failed start lacks the admin or reset-admin:\n%s", got)
	}
}

// No hint where no printed password was ever lost: an admin made by the --setup
// wizard (CreateUser, no MarkFirstAdmin), and an install from before the hint
// existed, whose admin has no row (the upgrade needs no backfill).
func TestNoSignInHintWithoutAPrintedPassword(t *testing.T) {
	ctx := context.Background()
	authSvc := auth.New(storetest.Open(t), time.Now)
	if _, err := authSvc.CreateUser(ctx, "alex", "a-chosen-password", auth.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if got := hintFor(t, authSvc); got != "" {
		t.Errorf("hint = %q, want none", got)
	}
}

// The hint's own words: the docker exec form inside a container, the plain
// command outside one.
func TestWriteSignInHint(t *testing.T) {
	var out bytes.Buffer
	writeSignInHint(&out, "http://nas:8080", "admin", "audiosilo --data /data reset-admin", "", "docker exec -u 99:100 <container> ")
	for _, want := range []string{
		`Sign in at http://nas:8080/admin as "admin"`,
		"the container's log",
		"docker exec -u 99:100 <container> audiosilo --data /data reset-admin",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("container hint lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	writeSignInHint(&out, "https://books.example.com", "admin", "/opt/as/audiosilo --data /srv/as reset-admin", "", "")
	if s := out.String(); strings.Contains(s, "docker") ||
		!strings.Contains(s, " Lost it? Set a new one:\n   /opt/as/audiosilo --data /srv/as reset-admin\n") {
		t.Errorf("hint outside a container:\n%s", s)
	}
	// A command written for one shell names it: cmd.exe takes neither
	// PowerShell's & nor its single quotes.
	out.Reset()
	command := `& 'C:\Program Files\AudioSilo\audiosilo.exe' --data C:\AudioSilo reset-admin`
	writeSignInHint(&out, "http://localhost:8080", "admin", command, "PowerShell", "")
	if s := out.String(); !strings.Contains(s, " Lost it? Set a new one (in PowerShell):\n   "+command+"\n") {
		t.Errorf("hint for a quoted Windows binary:\n%s", s)
	}
}

// docker exec runs the command as the server runs: as its user, or as root
// (no -u) when the server is root or its ids are unknown.
func TestExecUser(t *testing.T) {
	for _, tc := range []struct {
		uid, gid int
		want     string
	}{
		{99, 100, "-u 99:100 "},
		{1000, 0, "-u 1000:0 "},
		{0, 0, ""},
		{-1, -1, ""},
	} {
		if got := execUser(tc.uid, tc.gid); got != tc.want {
			t.Errorf("execUser(%d, %d) = %q, want %q", tc.uid, tc.gid, got, tc.want)
		}
	}
}

// The command names the binary as the shell finds it: by name when PATH finds
// this very binary (our image's /usr/local/bin), else by its path (the
// linuxserver image's /app/audiosilo/audiosilo), and quotes a folder with a space.
func TestResetAdminCommand(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "audiosilo")
	if err := os.WriteFile(exe, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	onPath := func(string) (string, error) { return exe, nil }
	notOnPath := func(string) (string, error) { return "", errors.New("not found") }
	elsewhere := func(string) (string, error) { return filepath.Join(t.TempDir(), "x"), nil }
	for _, tc := range []struct {
		name, data, exe string
		look            func(string) (string, error)
		want            string
	}{
		{"on PATH", "/data", exe, onPath, "audiosilo --data /data reset-admin"},
		{"not on PATH", "/config", exe, notOnPath, exe + " --data /config reset-admin"},
		{"another on PATH", "/config", exe, elsewhere, exe + " --data /config reset-admin"},
		{"unknown binary", "/data", "", onPath, "audiosilo --data /data reset-admin"},
		{"a space", "/srv/audio silo", exe, onPath, "audiosilo --data '/srv/audio silo' reset-admin"},
	} {
		got, shell := resetAdminCommand("linux", tc.data, tc.exe, tc.look)
		if got != tc.want || shell != "" {
			t.Errorf("%s: resetAdminCommand = %q for %q, want %q for any shell", tc.name, got, shell, tc.want)
		}
	}
}

// On Windows a word that needs quoting is written for PowerShell, and the
// command says so: single quotes, which keep a $ as it is, and the call
// operator & before a quoted binary path (a quoted first word is a string
// there, not a command). A line of plain words names no shell: cmd.exe reads
// it the same.
func TestResetAdminCommandOnWindows(t *testing.T) {
	notOnPath := func(string) (string, error) { return "", errors.New("not found") }
	for _, tc := range []struct{ exe, data, want, shell string }{
		{`C:\Program Files\AudioSilo\audiosilo.exe`, `C:\Program Files\AudioSilo\data`,
			`& 'C:\Program Files\AudioSilo\audiosilo.exe' --data 'C:\Program Files\AudioSilo\data' reset-admin`, "PowerShell"},
		{`C:\AudioSilo\audiosilo.exe`, `D:\$Books\data`,
			`C:\AudioSilo\audiosilo.exe --data 'D:\$Books\data' reset-admin`, "PowerShell"},
		{`C:\Users\O'Neil\audiosilo.exe`, `C:\AudioSilo\data`,
			`& 'C:\Users\O''Neil\audiosilo.exe' --data C:\AudioSilo\data reset-admin`, "PowerShell"},
		{`C:\AudioSilo\audiosilo.exe`, `C:\AudioSilo\data`, `C:\AudioSilo\audiosilo.exe --data C:\AudioSilo\data reset-admin`, ""},
	} {
		got, shell := resetAdminCommand("windows", tc.data, tc.exe, notOnPath)
		if got != tc.want || shell != tc.shell {
			t.Errorf("resetAdminCommand(windows, %q, %q) = %q for %q, want %q for %q", tc.exe, tc.data, got, shell, tc.want, tc.shell)
		}
	}
}

// On Windows a path's backslashes are plain, and a word that isn't plain takes
// PowerShell's single quotes, where nothing expands: a $ or a % stays as it is
// (double quotes would expand the first in PowerShell, and cmd.exe the second),
// and a single quote inside is doubled, the typographic ones PowerShell reads
// as one included.
func TestQuoteWord(t *testing.T) {
	for _, tc := range []struct{ goos, in, want string }{
		{"linux", "/data", "/data"},
		{"linux", "/srv/audio silo", "'/srv/audio silo'"},
		{"linux", "/srv/it's", `'/srv/it'\''s'`},
		{"windows", `C:\AudioSilo\audiosilo.exe`, `C:\AudioSilo\audiosilo.exe`},
		{"windows", `C:\Program Files\AudioSilo\data`, `'C:\Program Files\AudioSilo\data'`},
		{"windows", `D:\$Recycle\data`, `'D:\$Recycle\data'`},
		{"windows", `D:\100%\data`, `'D:\100%\data'`},
		{"windows", "D:\\a`b", "'D:\\a`b'"},
		{"windows", `D:\Tom & Co (old);x\data`, `'D:\Tom & Co (old);x\data'`},
		{"windows", `D:\Kate's books`, `'D:\Kate''s books'`},
		{"windows", "D:\\Kate\u2019s books", "'D:\\Kate\u2019\u2019s books'"},
		{"windows", "D:\\\u2018a\u201ab\u201bc", "'D:\\\u2018\u2018a\u201a\u201ab\u201b\u201bc'"},
		// PowerShell splits a bare word at a comma and reads a leading @ as a splat.
		{"windows", `D:\Books,Audio\data`, `'D:\Books,Audio\data'`},
		{"windows", `@data`, `'@data'`},
	} {
		if got := quoteWord(tc.goos, tc.in); got != tc.want {
			t.Errorf("quoteWord(%s, %q) = %q, want %q", tc.goos, tc.in, got, tc.want)
		}
	}
}

// passwordIn reads the password ResetAdmin printed.
var passwordLine = regexp.MustCompile(`(?m)^  (\S+)$`)

func passwordIn(t *testing.T, out string) string {
	t.Helper()
	m := passwordLine.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no password in:\n%s", out)
	}
	return m[1]
}

// writeRestoreMarker leaves a restore waiting in dir as the console's Restore
// does (backup.RequestRestore's marker file).
func writeRestoreMarker(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(backup.MarkerPath(dir), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// codeLine is the banner's auth code line.
var codeLine = regexp.MustCompile(`Auth code\s+:\s+(\S+)`)

// reset-admin revokes the auth code the first start printed beside the
// password (same log, same exposure), and says so; the admin's other invites
// stay. Another admin's reset leaves the first admin's code alone.
func TestResetAdminRevokesTheFirstRunCode(t *testing.T) {
	ctx := context.Background()
	path := storetest.Path(t)
	db, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	running := auth.New(db, time.Now)
	var banner bytes.Buffer
	if _, err := ensureAdmin(ctx, config.Default(t.TempDir()), running, &banner, discardLog()); err != nil {
		t.Fatal(err)
	}
	m := codeLine.FindStringSubmatch(banner.String())
	if m == nil {
		t.Fatalf("no auth code in the banner:\n%s", banner.String())
	}
	printed := m[1]
	admin, err := running.ResolveAuthCode(ctx, printed)
	if err != nil {
		t.Fatal(err)
	}
	// Another unlimited, never-expiring code of the admin's under another
	// label, and a second admin.
	other, err := running.CreateAuthCode(ctx, admin.User.ID, "my phone", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := running.CreateUser(ctx, "alex", "alex-password", auth.RoleAdmin); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := ResetAdmin(ctx, filepath.Dir(path), "alex", &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "auth code") {
		t.Errorf("alex's reset speaks of a code:\n%s", out.String())
	}
	if _, err := running.ResolveAuthCode(ctx, printed); err != nil {
		t.Fatalf("alex's reset revoked admin's first-run code: %v", err)
	}

	out.Reset()
	if err := ResetAdmin(ctx, filepath.Dir(path), "admin", &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "auth code printed at first start no longer works") {
		t.Errorf("output doesn't say the code was revoked:\n%s", out.String())
	}
	if _, err := running.ResolveAuthCode(ctx, printed); err == nil {
		t.Error("the printed code still pairs after reset-admin")
	}
	if _, err := running.ResolveAuthCode(ctx, other); err != nil {
		t.Errorf("the admin's other code went too: %v", err)
	}
	// Nothing left to revoke: a second reset says nothing of it.
	out.Reset()
	if err := ResetAdmin(ctx, filepath.Dir(path), "admin", &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "auth code") {
		t.Errorf("a second reset speaks of a code:\n%s", out.String())
	}
}

// The first-run code goes before the password is set, so a revocation that
// fails refuses the reset with nothing printed and the old password working.
func TestResetAdminWhenTheRevokeFails(t *testing.T) {
	ctx := context.Background()
	dir, running := resetDir(t, "admin")
	admin, err := running.Authenticate(ctx, "admin", "old-password-admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := running.CreateAuthCode(ctx, admin.ID, auth.InitialAdminCodeLabel, 0, 0); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, filepath.Join(dir, "audiosilo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx,
		`CREATE TRIGGER no_code_delete BEFORE DELETE ON auth_codes BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = ResetAdmin(ctx, dir, "", &out)
	if err == nil || !strings.Contains(err.Error(), "revoking the first-run auth code") {
		t.Fatalf("err = %v, want the revoke's failure", err)
	}
	if out.Len() > 0 {
		t.Errorf("printed %q on a refusal", out.String())
	}
	if _, err := running.Authenticate(ctx, "admin", "old-password-admin"); err != nil {
		t.Errorf("the password changed on a refused reset: %v", err)
	}
	if events := auditEvents(t, db); len(events) != 0 {
		t.Errorf("a refused reset wrote audit rows: %+v", events)
	}
}

// The first-run code ended but the password write then failing still leaves a
// trace (server#681): one audit row saying the printed code was ended, the old
// password still working, and the answer naming a failed audit write too.
func TestResetAdminWhenThePasswordWriteFails(t *testing.T) {
	for _, auditFails := range []bool{false, true} {
		ctx := context.Background()
		dir, running := resetDir(t, "admin")
		admin, err := running.Authenticate(ctx, "admin", "old-password-admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := running.CreateAuthCode(ctx, admin.ID, auth.InitialAdminCodeLabel, 0, 0); err != nil {
			t.Fatal(err)
		}
		db, err := store.Open(ctx, filepath.Join(dir, "audiosilo.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		triggers := []string{`CREATE TRIGGER no_password BEFORE UPDATE OF password_hash ON users BEGIN SELECT RAISE(ABORT, 'refused'); END`}
		if auditFails {
			triggers = append(triggers, `CREATE TRIGGER no_audit BEFORE INSERT ON audit_events BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		}
		for _, q := range triggers {
			if _, err := db.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		err = ResetAdmin(ctx, dir, "", &out)
		if err == nil || !strings.Contains(err.Error(), "revoked, but setting the new password failed") ||
			strings.Contains(err.Error(), "Audit log failed too") != auditFails {
			t.Fatalf("audit write fails %t: err = %v", auditFails, err)
		}
		if _, err := running.Authenticate(ctx, "admin", "old-password-admin"); err != nil {
			t.Errorf("the old password stopped working: %v", err)
		}
		events := auditEvents(t, db)
		if auditFails {
			if len(events) != 0 {
				t.Errorf("audit rows past a refused write: %+v", events)
			}
			continue
		}
		if len(events) != 1 || events[0].Action != "user.auth_code_revoked_cli" || events[0].Via != catalog.ViaSystem ||
			events[0].ActorID != nil || events[0].Target != "admin" {
			t.Errorf("audit rows = %+v, want one user.auth_code_revoked_cli by the system on admin", events)
		}
	}
}

// A first-run code the admin rotated in the console was never printed (D4,
// server#391): reset-admin finds the printed one by the id and stamp the first
// start recorded, so the rotated code keeps pairing and the answer says
// nothing of a code. An install whose row names no code (from before it did)
// still loses its printed code by its label and shape.
func TestResetAdminKeepsARotatedFirstRunCode(t *testing.T) {
	ctx := context.Background()
	path := storetest.Path(t)
	db, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	clock := time.Now()
	running := auth.New(db, func() time.Time { return clock })
	var banner bytes.Buffer
	if _, err := ensureAdmin(ctx, config.Default(t.TempDir()), running, &banner, discardLog()); err != nil {
		t.Fatal(err)
	}
	m := codeLine.FindStringSubmatch(banner.String())
	if m == nil {
		t.Fatalf("no auth code in the banner:\n%s", banner.String())
	}
	admin, err := running.ResolveAuthCode(ctx, m[1])
	if err != nil {
		t.Fatal(err)
	}
	codes, err := running.ListAuthCodes(ctx, admin.User.ID)
	if err != nil || len(codes) != 1 {
		t.Fatalf("codes = %+v, %v", codes, err)
	}
	clock = clock.Add(time.Hour)
	rotated, err := running.RotateAuthCode(ctx, codes[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := ResetAdmin(ctx, filepath.Dir(path), "", &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "auth code") {
		t.Errorf("a reset that kept the rotated code speaks of one:\n%s", out.String())
	}
	if _, err := running.ResolveAuthCode(ctx, rotated.Code); err != nil {
		t.Errorf("reset-admin revoked a code the admin rotated: %v", err)
	}
}

// A first start whose first_admin row can't be written still prints its
// banner and starts: the row only feeds the later hint (a warning says so).
func TestEnsureAdminWhenTheFirstAdminRowFails(t *testing.T) {
	ctx := context.Background()
	db := storetest.Open(t)
	if _, err := db.ExecContext(ctx,
		`CREATE TRIGGER no_first_admin BEFORE INSERT ON server_state WHEN NEW.key = 'first_admin'
		 BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	authSvc := auth.New(db, time.Now)
	var banner, logs bytes.Buffer
	created, err := ensureAdmin(ctx, config.Default(t.TempDir()), authSvc, &banner, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil || !created {
		t.Fatalf("ensureAdmin = %v, %v; want the admin made despite the row", created, err)
	}
	if !strings.Contains(banner.String(), "Admin password") || !strings.Contains(banner.String(), "Auth code") {
		t.Errorf("no banner:\n%s", banner.String())
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "recording the first-run admin failed") {
		t.Errorf("no warning logged:\n%s", logs.String())
	}
	if got := hintFor(t, authSvc); got != "" {
		t.Errorf("a hint without the row:\n%s", got)
	}
}

// resetDir is a data folder with a migrated database and the accounts named
// (role admin unless the name starts with "user"), returned with a handle on it
// as a running server would hold one.
func resetDir(t *testing.T, names ...string) (string, *auth.Service) {
	t.Helper()
	path := storetest.Path(t)
	db, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	authSvc := auth.New(db, time.Now)
	for _, n := range names {
		role := auth.RoleAdmin
		if strings.HasPrefix(n, "user") {
			role = auth.RoleUser
		}
		if _, err := authSvc.CreateUser(context.Background(), n, "old-password-"+n, role); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Dir(path), authSvc
}

// reset-admin, run as a second process would beside a running server (its own
// database handle): the only admin, or the one named, gets a new password that
// the running server's sign-in takes at once, and the old one stops working.
func TestResetAdmin(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		accounts []string
		username string
		reset    string
	}{
		{"the only admin", []string{"admin", "user-sam"}, "", "admin"},
		{"the admin named", []string{"admin", "alex"}, "alex", "alex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, running := resetDir(t, tc.accounts...)
			var out bytes.Buffer
			if err := ResetAdmin(ctx, dir, tc.username, &out); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), `"`+tc.reset+`"`) {
				t.Errorf("output names no %q:\n%s", tc.reset, out.String())
			}
			pw := passwordIn(t, out.String())
			if _, err := running.Authenticate(ctx, tc.reset, pw); err != nil {
				t.Errorf("the running server refuses the new password: %v", err)
			}
			if _, err := running.Authenticate(ctx, tc.reset, "old-password-"+tc.reset); !errors.Is(err, auth.ErrInvalidCreds) {
				t.Errorf("old password: err = %v, want ErrInvalidCreds", err)
			}
			// Every other account keeps its password.
			for _, other := range tc.accounts {
				if other == tc.reset {
					continue
				}
				if _, err := running.Authenticate(ctx, other, "old-password-"+other); err != nil {
					t.Errorf("%s's password changed: %v", other, err)
				}
			}
		})
	}
}

// A reset ends the start's hint: it names the first start's password, which
// the reset replaced, and whoever ran the reset holds a working one.
func TestResetAdminEndsTheSignInHint(t *testing.T) {
	ctx := context.Background()
	path := storetest.Path(t)
	db, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	authSvc := auth.New(db, time.Now)
	if _, err := ensureAdmin(ctx, config.Default(t.TempDir()), authSvc, io.Discard, discardLog()); err != nil {
		t.Fatal(err)
	}
	if hintFor(t, authSvc) == "" {
		t.Fatal("no hint before the reset")
	}
	if err := ResetAdmin(ctx, filepath.Dir(path), "", io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := hintFor(t, authSvc); got != "" {
		t.Errorf("the hint after a reset still names the first start's password:\n%s", got)
	}
}

// A reset of the first-run admin replaces the password in the log (the new one
// went to the terminal), so the console's account step stops saying it came
// from there (GET /admin/setup printed_password). Another admin's reset leaves
// the first-run admin's as it was.
func TestResetAdminEndsThePrintedPassword(t *testing.T) {
	ctx := context.Background()
	dir, authSvc := resetDir(t)
	if _, err := ensureAdmin(ctx, config.Default(t.TempDir()), authSvc, io.Discard, discardLog()); err != nil {
		t.Fatal(err)
	}
	if _, err := authSvc.CreateUser(ctx, "alex", "alex-password", auth.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	first, err := authSvc.FirstAdminWaiting(ctx)
	if err != nil || first == nil {
		t.Fatalf("no first-run admin: %v, %v", first, err)
	}
	printed := func() bool {
		t.Helper()
		p, err := authSvc.PrintedPassword(ctx, first.ID)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if !printed() {
		t.Fatal("no printed password before the reset")
	}
	if err := ResetAdmin(ctx, dir, "alex", io.Discard); err != nil {
		t.Fatal(err)
	}
	if !printed() {
		t.Error("alex's reset ended the first-run admin's printed password")
	}
	if err := ResetAdmin(ctx, dir, first.Username, io.Discard); err != nil {
		t.Fatal(err)
	}
	if printed() {
		t.Error("printed_password still true after the first-run admin's reset")
	}
}

// A session the running server already checked. reset-admin's write is another
// process's, which the server's token cache can't see, so the session ends
// when its row is next read: at the server's next content write, or a minute
// after the server last read it (auth's maxCachedTokenAge), used or not.
func TestResetAdminEndsARunningServersSessions(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// then is what the running server does after the reset.
		then func(t *testing.T, running *auth.Service, clock *time.Time)
	}{
		{"its next write", func(t *testing.T, running *auth.Service, _ *time.Time) {
			if _, err := running.CreateUser(ctx, "user-sam", "", auth.RoleUser); err != nil {
				t.Fatal(err)
			}
		}},
		{"a minute", func(_ *testing.T, _ *auth.Service, clock *time.Time) {
			*clock = clock.Add(time.Minute)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := storetest.Path(t)
			db, err := store.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			clock := time.Now()
			running := auth.New(db, func() time.Time { return clock })
			if _, err := running.CreateUser(ctx, "admin", "old-password", auth.RoleAdmin); err != nil {
				t.Fatal(err)
			}
			u, err := running.Authenticate(ctx, "admin", "old-password")
			if err != nil {
				t.Fatal(err)
			}
			secret, _, err := running.IssueSession(ctx, u, "browser", "")
			if err != nil {
				t.Fatal(err)
			}
			// Twice: the first use touches the row, the second leaves it cached.
			for range 2 {
				if _, err := running.ResolveToken(ctx, secret, auth.KindSession); err != nil {
					t.Fatal(err)
				}
			}
			if err := ResetAdmin(ctx, filepath.Dir(path), "", io.Discard); err != nil {
				t.Fatal(err)
			}
			tc.then(t, running, &clock)
			if _, err := running.ResolveToken(ctx, secret, auth.KindSession); !errors.Is(err, auth.ErrInvalidToken) {
				t.Errorf("the old session after %s: err = %v, want ErrInvalidToken", tc.name, err)
			}
		})
	}
}

// The refusals: several admins and none named, a name that is no account or no
// admin (each a UsageError listing the admins), no admin at all, no database,
// and a disabled admin (errors).
func TestResetAdminRefusals(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		accounts []string
		username string
		usage    bool
		want     string
	}{
		{"several admins, none named", []string{"admin", "alex"}, "", true, "several admins: name one (audiosilo --data <folder> reset-admin <username>): admin, alex"},
		{"an unknown name", []string{"admin"}, "nobody", true, `no account named "nobody" (the admins: admin)`},
		{"not an admin", []string{"admin", "user-sam"}, "user-sam", true, `"user-sam" is not an admin`},
		{"no admin", []string{"user-sam"}, "", false, "no admin account yet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, running := resetDir(t, tc.accounts...)
			var out bytes.Buffer
			err := ResetAdmin(ctx, dir, tc.username, &out)
			var usage *UsageError
			if err == nil || errors.As(err, &usage) != tc.usage || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v (usage %v), want %q (usage %v)", err, errors.As(err, &usage), tc.want, tc.usage)
			}
			if out.Len() > 0 {
				t.Errorf("printed %q on a refusal", out.String())
			}
			for _, a := range tc.accounts {
				if _, err := running.Authenticate(ctx, a, "old-password-"+a); err != nil {
					t.Errorf("%s's password changed on a refusal: %v", a, err)
				}
			}
		})
	}

	t.Run("no database", func(t *testing.T) {
		dir := t.TempDir()
		err := ResetAdmin(ctx, dir, "", &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "no database at") {
			t.Fatalf("err = %v", err)
		}
		// Nothing made in a folder that held no server.
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("reset-admin left files in an empty folder: %v", entries)
		}
	})

	// --data naming the database file, not its folder: no database there,
	// never a restore marker that doesn't read (whose advice is to start the
	// server).
	t.Run("the database file as the folder", func(t *testing.T) {
		dir, _ := resetDir(t, "admin")
		err := ResetAdmin(ctx, filepath.Join(dir, "audiosilo.db"), "", &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "no database at") || strings.Contains(err.Error(), "restore") {
			t.Fatalf("err = %v, want no database", err)
		}
	})

	t.Run("a folder that isn't there", func(t *testing.T) {
		err := ResetAdmin(ctx, filepath.Join(t.TempDir(), "missing"), "", &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "no database at") {
			t.Fatalf("err = %v, want no database", err)
		}
	})

	// A folder this user can't reach (one above it closed to them: the
	// service's own) is reported as that, never as the wrong folder, which
	// would send the admin looking for another instead of running it as the
	// server's user.
	t.Run("a folder this user can't reach", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Getuid() == 0 {
			t.Skip("needs a folder mode that closes it to this user")
		}
		closed := filepath.Join(t.TempDir(), "service")
		dir := filepath.Join(closed, "data")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(closed, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(closed, 0o700) }) //nolint:gosec // the test's own folder, reopened for its removal
		err := ResetAdmin(ctx, dir, "", &bytes.Buffer{})
		if !errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "no database at") {
			t.Fatalf("err = %v, want permission denied", err)
		}
	})

	// A file that isn't an AudioSilo database is refused as it is, not
	// migrated into one.
	t.Run("an empty file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "audiosilo.db")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		err := ResetAdmin(ctx, dir, "", &bytes.Buffer{})
		if !errors.Is(err, store.ErrNotADatabase) {
			t.Fatalf("err = %v, want ErrNotADatabase", err)
		}
		if fi, err := os.Stat(path); err != nil || fi.Size() != 0 {
			t.Errorf("the file was written to: %v, %v", fi, err)
		}
	})

	// A restore waiting for the next start would replace the database, and
	// the new password with it: refused, nothing changed. So is a marker that
	// doesn't read (the start reports and drops it).
	for _, marker := range []struct{ name, body, want string }{
		{"a restore waiting", `{"name":"audiosilo-2026-11-14.db","requested_by":"admin"}`, "a restore of audiosilo-2026-11-14.db is waiting"},
		{"an unreadable restore marker", `{not json`, "reading the restore waiting in"},
	} {
		t.Run(marker.name, func(t *testing.T) {
			dir, running := resetDir(t, "admin")
			writeRestoreMarker(t, dir, marker.body)
			var out bytes.Buffer
			err := ResetAdmin(ctx, dir, "", &out)
			if err == nil || !strings.Contains(err.Error(), marker.want) || !strings.Contains(err.Error(), "start the server once") {
				t.Fatalf("err = %v, want %q", err, marker.want)
			}
			if out.Len() > 0 {
				t.Errorf("printed %q on a refusal", out.String())
			}
			if _, err := running.Authenticate(ctx, "admin", "old-password-admin"); err != nil {
				t.Errorf("the password changed on a refusal: %v", err)
			}
			if events := auditEventsIn(t, dir); len(events) != 0 {
				t.Errorf("a refused reset wrote audit rows: %+v", events)
			}
		})
	}

	// The restore marker is read before the database: a damaged database a
	// waiting restore would replace says so, not "reading the database".
	t.Run("a restore waiting beside a damaged database", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "audiosilo.db"), []byte("not a database"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeRestoreMarker(t, dir, `{"name":"audiosilo-2026-11-14.db"}`)
		err := ResetAdmin(ctx, dir, "", &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "a restore of audiosilo-2026-11-14.db is waiting") {
			t.Fatalf("err = %v, want the restore waiting", err)
		}
	})

	// A disabled admin can't sign in with a new password: it doesn't count
	// toward "the only admin" (allowed: the enabled one is reset, unnamed),
	// and when every admin is disabled there is none to reset (denied).
	t.Run("a disabled admin beside the only enabled one", func(t *testing.T) {
		dir, running := resetDir(t, "admin", "alex")
		alex := disable(t, running, "alex")
		var out bytes.Buffer
		if err := ResetAdmin(ctx, dir, "", &out); err != nil || !strings.Contains(out.String(), `"admin"`) {
			t.Fatalf("err = %v, out:\n%s; want admin reset", err, out.String())
		}
		if err := running.CheckPassword(ctx, alex.ID, "old-password-alex"); err != nil {
			t.Errorf("the disabled admin's password changed: %v", err)
		}
	})
	t.Run("every admin disabled", func(t *testing.T) {
		dir, running := resetDir(t, "admin", "alex")
		disable(t, running, "alex")
		// The last enabled admin can't be disabled through auth (its guard):
		// as another process's write.
		db, err := store.Open(ctx, filepath.Join(dir, "audiosilo.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if _, err := db.ExecContext(ctx, `UPDATE users SET disabled = 1 WHERE username = 'admin'`); err != nil {
			t.Fatal(err)
		}
		err = ResetAdmin(ctx, dir, "", &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "every admin account is disabled") {
			t.Fatalf("err = %v, want the every-admin-disabled refusal", err)
		}
	})

	t.Run("a disabled admin", func(t *testing.T) {
		dir, running := resetDir(t, "admin", "alex")
		disable(t, running, "alex")
		if err := ResetAdmin(ctx, dir, "alex", &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "is disabled") {
			t.Fatalf("err = %v, want the disabled refusal", err)
		}
	})
}

// disable disables the account named (its password is resetDir's) and
// returns it.
func disable(t *testing.T, authSvc *auth.Service, name string) *auth.User {
	t.Helper()
	u, err := authSvc.Authenticate(context.Background(), name, "old-password-"+name)
	if err != nil {
		t.Fatal(err)
	}
	disabled := true
	if err := authSvc.UpdateUser(context.Background(), u.ID, auth.UserChanges{Disabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	return u
}

// Verification C1's own sequence, on a running server's handle: a console
// session made with the old password is in the server's token cache; the reset
// (another process) ends it in the database; the admin signs in with the new
// password, and from then on the old session is refused. Between the reset and
// the server's next write of its own, the running server still accepts a
// session it had cached (its cache follows its own writes only, store.DB
// ContentGeneration; the command says so); the sign-in is such a write.
func TestResetAdminBesideARunningServer(t *testing.T) {
	ctx := context.Background()
	dir, running := resetDir(t, "admin")
	u, err := running.Authenticate(ctx, "admin", "old-password-admin")
	if err != nil {
		t.Fatal(err)
	}
	old, _, err := running.IssueSession(ctx, u, "console", "")
	if err != nil {
		t.Fatal(err)
	}
	// Twice: the first use touches the token (last_seen), which drops its row
	// from the cache; the second puts it back, as a console in use holds it.
	for range 2 {
		if _, err := running.ResolveToken(ctx, old, auth.KindSession); err != nil {
			t.Fatalf("the old session doesn't work before the reset: %v", err)
		}
	}

	var out bytes.Buffer
	if err := ResetAdmin(ctx, dir, "", &out); err != nil {
		t.Fatal(err)
	}
	signedIn, err := running.Authenticate(ctx, "admin", passwordIn(t, out.String()))
	if err != nil {
		t.Fatalf("sign-in with the new password: %v", err)
	}
	fresh, _, err := running.IssueSession(ctx, signedIn, "console", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := running.ResolveToken(ctx, fresh, auth.KindSession); err != nil {
		t.Errorf("the new session: %v", err)
	}
	if _, err := running.ResolveToken(ctx, old, auth.KindSession); err == nil {
		t.Error("the old session still works after the reset and a new sign-in")
	}
}

// A database an older release left is refused, not migrated behind the running
// server's back: the server upgrades (and backs up) at its next start.
func TestResetAdminRefusesAnOlderDatabase(t *testing.T) {
	ctx := context.Background()
	dir, _ := resetDir(t, "admin")
	db, err := store.Open(ctx, filepath.Join(dir, "audiosilo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(ctx,
		`DELETE FROM schema_migrations WHERE name = (SELECT MAX(name) FROM schema_migrations)`); err != nil {
		t.Fatal(err)
	}
	err = ResetAdmin(ctx, dir, "", &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "from an older release") {
		t.Fatalf("err = %v, want the older-release refusal", err)
	}
	if events := auditEvents(t, db); len(events) != 0 {
		t.Errorf("a refused reset wrote audit rows: %+v", events)
	}
}

// auditEvents is every audit row in db, newest first.
func auditEvents(t *testing.T, db *store.DB) []catalog.AuditEvent {
	t.Helper()
	events, _, err := catalog.New(db, nil).ListAudit(context.Background(), catalog.AuditFilter{})
	if err != nil {
		t.Fatal(err)
	}
	return events
}

// auditEventsIn is auditEvents of the database in the data folder dir.
func auditEventsIn(t *testing.T, dir string) []catalog.AuditEvent {
	t.Helper()
	db, err := store.Open(context.Background(), filepath.Join(dir, "audiosilo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	return auditEvents(t, db)
}

// A reset is in the console's Audit log (server#674): one row, by the system,
// naming the account, how many of its sessions the new password ended and
// whether the first-run auth code went; the output says it is recorded. Each
// admin's reset is its own row.
func TestResetAdminRecordsAnAuditRow(t *testing.T) {
	ctx := context.Background()
	dir, running := resetDir(t, "admin", "alex")
	alex, err := running.Authenticate(ctx, "alex", "old-password-alex")
	if err != nil {
		t.Fatal(err)
	}
	for _, device := range []string{"phone", "browser"} {
		if _, _, err := running.IssueSession(ctx, alex, device, ""); err != nil {
			t.Fatal(err)
		}
	}
	admin, err := running.Authenticate(ctx, "admin", "old-password-admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := running.CreateAuthCode(ctx, admin.ID, auth.InitialAdminCodeLabel, 0, 0); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := ResetAdmin(ctx, dir, "alex", &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "This reset is recorded in the console's Audit log.") {
		t.Errorf("output doesn't say the reset is recorded:\n%s", out.String())
	}
	if err := ResetAdmin(ctx, dir, "admin", io.Discard); err != nil {
		t.Fatal(err)
	}
	events := auditEventsIn(t, dir)
	if len(events) != 2 {
		t.Fatalf("audit rows = %+v, want one per reset", events)
	}
	for i, want := range []struct {
		target  string
		ended   float64
		revoked bool
	}{{"admin", 0, true}, {"alex", 2, false}} { // newest first
		e := events[i]
		if e.Action != "user.password_reset_cli" || e.Via != catalog.ViaSystem || e.ActorID != nil || e.Target != want.target {
			t.Errorf("row %d = %+v, want user.password_reset_cli by the system on %q", i, e, want.target)
		}
		if e.Details["sessions_ended"] != want.ended || e.Details["auth_code_revoked"] != want.revoked {
			t.Errorf("row %d details = %v, want sessions_ended %v auth_code_revoked %v", i, e.Details, want.ended, want.revoked)
		}
	}
}

// The audit row is a record, not a gate: when it can't be written the new
// password is still set and printed, with a warning in place of the line
// saying it is recorded.
func TestResetAdminWhenTheAuditWriteFails(t *testing.T) {
	ctx := context.Background()
	dir, running := resetDir(t, "admin")
	db, err := store.Open(ctx, filepath.Join(dir, "audiosilo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx,
		`CREATE TRIGGER no_audit BEFORE INSERT ON audit_events BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := ResetAdmin(ctx, dir, "", &out); err != nil {
		t.Fatalf("a failed audit write failed the reset: %v", err)
	}
	if !strings.Contains(out.String(), "Warning: recording this reset in the console's Audit log failed") ||
		strings.Contains(out.String(), "This reset is recorded") {
		t.Errorf("output doesn't warn of the audit write:\n%s", out.String())
	}
	if _, err := running.Authenticate(ctx, "admin", passwordIn(t, out.String())); err != nil {
		t.Errorf("the new password doesn't sign in: %v", err)
	}
}

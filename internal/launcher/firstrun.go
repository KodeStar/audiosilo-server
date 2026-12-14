package launcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/backup"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/config"
	"github.com/kodestar/audiosilo-server/internal/fsaccess"
	"github.com/kodestar/audiosilo-server/internal/store"
)

// The first-run admin after its banner (server#369): the hint a later start
// prints while that admin has never signed in, and the reset-admin command it
// names, for a password lost with the log (a recreated container).

// signInHint prints the hint when the admin ensureAdmin made has not signed in
// with a password yet (auth.FirstAdminWaiting). A failed read is logged and
// prints nothing: the hint is a courtesy, never a reason not to start.
func signInHint(ctx context.Context, cfg *config.Config, authSvc *auth.Service, w io.Writer, log *slog.Logger) {
	u, err := authSvc.FirstAdminWaiting(ctx)
	if err != nil {
		log.Warn("reading whether the admin has signed in failed", "err", err)
		return
	}
	if u == nil {
		return
	}
	container := ""
	if fsaccess.InContainer() {
		container = "docker exec " + execUser(os.Getuid(), os.Getgid()) + "<container> "
	}
	command, shell := resetAdminCommand(runtime.GOOS, cfg.DataDir, executable(), exec.LookPath)
	writeSignInHint(w, baseURL(cfg), u.Username, command, shell, container)
}

// execUser is docker exec's -u for a server running as uid:gid, so the
// command runs as the server does (docker exec is root otherwise: a file it
// made in the data folder would be root's); "" when the server is root or the
// ids are unknown (Windows: -1).
func execUser(uid, gid int) string {
	if uid <= 0 || gid < 0 {
		return ""
	}
	return fmt.Sprintf("-u %d:%d ", uid, gid)
}

// writeSignInHint writes the hint: where to sign in and as whom, where the
// password was printed, and the command that sets a new one (command, as run
// where the server runs; shell: "" when any shell takes it as written, else
// the one it is written for; container: "" outside a container, else the
// docker exec prefix that runs it from the host).
func writeSignInHint(w io.Writer, base, username, command, shell, container string) {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	p("\n========================================================\n")
	p(" AudioSilo: the admin account hasn't signed in yet\n")
	p("========================================================\n")
	p(" Sign in at %s/admin as %q with the password printed\n", base, username)
	if container != "" {
		p(" when this server first started (the start of the container's log).\n")
	} else {
		p(" when this server first started (the start of its log).\n")
	}
	if shell != "" {
		p(" Lost it? Set a new one (in %s):\n", shell)
	} else {
		p(" Lost it? Set a new one:\n")
	}
	p("   %s%s\n", container, command)
	p("========================================================\n")
}

// executable is the running binary's path ("" when it can't be read).
func executable() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return exe
}

// resetAdminCommand is the reset-admin command line for this server on goos:
// its own binary (by name when that name on PATH is this binary, else by its
// path: the linuxserver image's /app/audiosilo/audiosilo is not on PATH) and its
// data folder. On Windows a word that needs quoting is written for PowerShell
// (quoteWord), and shell says so ("" otherwise: a line of plain words reads the
// same in cmd.exe): single quotes, and a quoted binary path behind the call
// operator (& 'C:\Program Files\...'), since PowerShell reads a quoted first
// word as a string, not a command.
func resetAdminCommand(goos, dataDir, exe string, lookPath func(string) (string, error)) (command, shell string) {
	bin := "audiosilo"
	if exe != "" {
		bin = exe
		if found, err := lookPath(filepath.Base(exe)); err == nil && sameFile(found, exe) {
			bin = filepath.Base(exe)
		}
	}
	cmd, data := quoteWord(goos, bin), quoteWord(goos, dataDir)
	if goos == "windows" {
		if cmd != bin {
			cmd = "& " + cmd
		}
		if cmd != bin || data != dataDir {
			shell = "PowerShell"
		}
	}
	return cmd + " --data " + data + " reset-admin", shell
}

func sameFile(a, b string) bool {
	sa, err := os.Stat(a)
	if err != nil {
		return false
	}
	sb, err := os.Stat(b)
	return err == nil && os.SameFile(sa, sb)
}

// plainWord is a word a POSIX shell takes as it is; plainWindowsWord one
// PowerShell and cmd.exe both do (a path's backslashes are plain there; a
// comma, an @ and a % are not: PowerShell reads "a,b" as two words and a
// leading @ as a splat, cmd.exe expands %NAME%).
var (
	plainWord        = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)
	plainWindowsWord = regexp.MustCompile(`^[A-Za-z0-9_+=:./\\-]+$`)
)

// powerShellQuotes doubles every character PowerShell ends a single-quoted
// string at: the apostrophe and the four typographic single quotes it reads as
// one (a folder named for someone's books can hold either).
var powerShellQuotes = strings.NewReplacer(
	"'", "''",
	"\u2018", "\u2018\u2018",
	"\u2019", "\u2019\u2019",
	"\u201a", "\u201a\u201a",
	"\u201b", "\u201b\u201b",
)

// quoteWord is s as one shell word on goos: as it is when plain, else in
// single quotes, a POSIX shell's or, on Windows, PowerShell's (a quote inside
// doubled). PowerShell's single quotes keep every character as it is, where
// its double quotes, like cmd.exe's, would expand a $ or a % in a path; the
// word is then PowerShell's alone (cmd.exe reads a single quote as part of the
// word), which resetAdminCommand reports.
func quoteWord(goos, s string) string {
	if goos == "windows" {
		if plainWindowsWord.MatchString(s) {
			return s
		}
		return "'" + powerShellQuotes.Replace(s) + "'"
	}
	if plainWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// UsageError is a reset-admin refusal about how it was asked (no such admin,
// several to choose from): the command exits 2, as for a bad flag.
type UsageError struct{ msg string }

func (e *UsageError) Error() string { return e.msg }

// ResetAdmin is the reset-admin command: it sets a new random password on an
// admin account of the server whose data folder is dataDir and writes it to w.
// username picks the admin; "" picks the only one (a UsageError, listing them,
// when there are several). The password is set as the console sets one
// (auth.ChangePassword, nothing kept): the account's sessions, open pairing codes
// and recovery code end and its browsers are forgotten, and the start's sign-in
// hint ends with them; for the first-run admin the auth code printed beside the
// password ends first (auth.RevokeInitialAdminCode). It runs beside a running server (SQLite in WAL mode
// waits its turn): that server checks the new password at once, since a
// sign-in reads the database, but its token cache can't see this process's
// write, so a session it already checked is refused only once its row is read
// again: at the server's next content write, or a minute after it last read
// the row (auth's maxCachedTokenAge). It records the reset in the audit log
// (auditPasswordResetCLI; auditAuthCodeRevokedCLI when the code went but the
// password could not be set) and touches
// nothing else: no config.yaml written, no folder made, a file that isn't an
// AudioSilo database (an empty one included) refused before it is opened for
// writing, and a database an older release left (migrations pending) refused
// too, for the server to upgrade (and back up) at its next start.
func ResetAdmin(ctx context.Context, dataDir, username string, w io.Writer) error {
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	dbPath := filepath.Join(abs, "audiosilo.db")
	// A --data that names no folder (a missing one, or the database file
	// itself) holds no restore marker either: said as no database, not as a
	// marker that doesn't read. One this user can't reach (a folder above it
	// closed to them) is reported as that, never as the wrong folder.
	if fi, err := os.Stat(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	} else if err != nil || !fi.IsDir() {
		return fmt.Errorf("no database at %s: name the server's data folder with --data before reset-admin", dbPath)
	}
	// A restore waiting for the next start replaces this database, and the
	// password with it: refused, so the password printed is never one that
	// stops working at the next start. Checked first: a damaged database the
	// restore would replace is reported as the restore waiting, not as a read
	// error.
	if restore, err := backup.RestorePending(abs); err != nil {
		return fmt.Errorf("reading the restore waiting in %s: %w (start the server once, which reports and drops it, then run reset-admin again)", abs, err)
	} else if restore != nil {
		return fmt.Errorf("a restore of %s is waiting for the next start, which replaces this database (and a password set now): start the server once to apply it, or cancel it in the console (Settings > Backups), then run reset-admin again", restore.Name)
	}
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no database at %s: name the server's data folder with --data before reset-admin", dbPath)
	} else if err != nil {
		return err
	}
	// A file that isn't this server's database (an empty one a failed start
	// left, another program's) is refused before anything opens it for writing:
	// opening it would migrate it. One a newer release made is the server's to
	// warn about; it is opened as the server opens it.
	if _, err := store.Inspect(ctx, dbPath, false); err != nil && !errors.Is(err, store.ErrNewerDatabase) {
		return fmt.Errorf("reading the database at %s: %w", dbPath, err)
	}
	pending, err := store.PendingMigrations(ctx, dbPath)
	if err != nil {
		return fmt.Errorf("reading the database at %s: %w", dbPath, err)
	}
	if len(pending) > 0 {
		return fmt.Errorf("the database at %s is from an older release: start the server once (it upgrades the database), then run reset-admin again", dbPath)
	}
	db, err := store.Open(ctx, dbPath, store.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	authSvc := auth.New(db, time.Now)
	u, err := pickAdmin(ctx, authSvc, username)
	if err != nil {
		return err
	}
	// The auth code the first start printed sits in the same log as the
	// password this replaces: it goes too, first, so the answer can say so
	// (the new password would end it all the same, saying nothing). A code
	// the admin rotated since was never printed and stays.
	revoked, err := authSvc.RevokeInitialAdminCode(ctx, u.ID)
	if err != nil {
		return fmt.Errorf("revoking the first-run auth code: %w", err)
	}
	// Set as the console sets one: whoever ran this holds a working admin
	// password now, so later starts stop pointing at the first start's, and
	// when this is the first-run admin the console's account step stops saying
	// the password came from the log (auth.UpdateUser, in the same write).
	password := randomSecret(18)
	ended, err := authSvc.ChangePassword(ctx, u.ID, password, 0)
	if err != nil {
		if revoked {
			// The code is gone and the password unchanged: say so, and that
			// running it again is the way back in. The Audit log records the
			// revoke (server#681), so the run leaves a trace even when nobody
			// runs it again; a failed write is added to the answer.
			auditErr := catalog.New(db, time.Now).RecordAudit(ctx, catalog.AuditEvent{
				Via: catalog.ViaSystem, Action: auditAuthCodeRevokedCLI, Target: u.Username,
			})
			err = fmt.Errorf("the auth code printed at first start is revoked, but setting the new password failed (run reset-admin again): %w", err)
			if auditErr != nil {
				return fmt.Errorf("%w (recording the revoke in the console's Audit log failed too: %v)", err, auditErr)
			}
			return err
		}
		return err
	}
	// The password is printed before anything else is written: it is set, and
	// the person holding it needs it even if the audit write below waits out a
	// busy database (5 s) and the run is stopped meanwhile.
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	p("New password for the admin account %q:\n\n  %s\n\n", u.Username, password)
	p("Sign in to the admin console with it. Every session that used the old password\n")
	p("is signed out (a running server may answer one it already checked for up to a\n")
	p("minute; restart the server to end them at once).\n")
	if revoked {
		p("\nThe auth code printed at first start no longer works either: invite a device\n")
		p("from People in the console.\n")
	}
	// The console's Audit log shows the reset (server#674): whoever has the
	// server's terminal can take over an admin account, and the other admins
	// should see that it happened. A failed write is a warning, the reset stands.
	auditErr := catalog.New(db, time.Now).RecordAudit(ctx, catalog.AuditEvent{
		Via: catalog.ViaSystem, Action: auditPasswordResetCLI, Target: u.Username,
		Details: map[string]any{"sessions_ended": ended, "auth_code_revoked": revoked},
	})
	if auditErr != nil {
		p("\nWarning: recording this reset in the console's Audit log failed: %v\n", auditErr)
	} else {
		p("\nThis reset is recorded in the console's Audit log.\n")
	}
	return nil
}

// auditPasswordResetCLI is reset-admin's audit action (server#674).
const auditPasswordResetCLI = "user.password_reset_cli"

// auditAuthCodeRevokedCLI is reset-admin's audit action when it ended the
// printed auth code but setting the password then failed (server#681).
const auditAuthCodeRevokedCLI = "user.auth_code_revoked_cli"

// pickAdmin is the admin reset-admin resets: the one named, else the only one
// enabled (a disabled admin can't sign in with a new password, so it neither
// counts nor is listed).
func pickAdmin(ctx context.Context, authSvc *auth.Service, username string) (*auth.User, error) {
	users, err := authSvc.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	var admins []auth.User
	disabled := 0
	for _, u := range users {
		switch {
		case u.Role != auth.RoleAdmin:
		case u.Disabled:
			disabled++
		default:
			admins = append(admins, u)
		}
	}
	names := make([]string, len(admins))
	for i, u := range admins {
		names[i] = u.Username
	}
	slices.Sort(names)
	list := strings.Join(names, ", ")
	if username != "" {
		i := slices.IndexFunc(users, func(u auth.User) bool { return u.Username == username })
		switch {
		case i < 0:
			return nil, &UsageError{fmt.Sprintf("no account named %q (the admins: %s)", username, list)}
		case users[i].Role != auth.RoleAdmin:
			return nil, &UsageError{fmt.Sprintf("%q is not an admin (the admins: %s)", username, list)}
		}
		return checkEnabled(&users[i])
	}
	switch len(admins) {
	case 0:
		if disabled > 0 {
			return nil, errors.New("every admin account is disabled: a new password wouldn't sign one in")
		}
		return nil, errors.New("there is no admin account yet: start the server, which makes one and prints its password (or opens /setup with --setup)")
	case 1:
		return &admins[0], nil
	default:
		return nil, &UsageError{fmt.Sprintf("there are several admins: name one (audiosilo --data <folder> reset-admin <username>): %s", list)}
	}
}

// checkEnabled refuses a disabled admin: a new password wouldn't sign them in.
func checkEnabled(u *auth.User) (*auth.User, error) {
	if u.Disabled {
		return nil, fmt.Errorf("the admin account %q is disabled: sign in as another admin and enable it", u.Username)
	}
	return u, nil
}

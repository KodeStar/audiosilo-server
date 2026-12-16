package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// mustReader mints userID's reader token from session and returns its secret
// and id, checked to resolve (which also caches it: what an end has to beat).
func mustReader(t *testing.T, s *Service, ctx context.Context, userID, session int64, name string) (string, int64) {
	t.Helper()
	secret, meta, err := s.IssueReaderToken(ctx, userID, session, name)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ResolveReaderKey(ctx, "reader", ReaderKey(secret), Presence{}); err != nil {
		t.Fatalf("a new reader token = %v", err)
	}
	return secret, meta.ID
}

// readerLive resolves secret as KOReader sends it.
func readerLive(s *Service, ctx context.Context, secret string) error {
	_, _, err := s.ResolveReaderKey(ctx, "reader", ReaderKey(secret), Presence{})
	return err
}

// The secret is 20 characters of lowercase Crockford base32, stored as the
// SHA-256 of its md5 (never the md5, which is the replayable wire credential).
func TestReaderSecretFormat(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for range 200 {
		secret, hash, err := generateReaderToken()
		if err != nil {
			t.Fatal(err)
		}
		if len(secret) != 20 || strings.Trim(secret, readerAlphabet) != "" || strings.ContainsAny(secret, "ilou") || !ValidReaderSecret(secret) {
			t.Fatalf("secret %q is not 20 lowercase Crockford characters", secret)
		}
		if hash != hashSecret(ReaderKey(secret)) || hash == ReaderKey(secret) || hash == hashSecret(secret) {
			t.Fatalf("hash of %q = %q, want sha256(md5hex(secret))", secret, hash)
		}
		if seen[secret] {
			t.Fatalf("secret %q twice", secret)
		}
		seen[secret] = true
	}
	// Denied: anything but 20 characters of the alphabet.
	for _, bad := range []string{"", "0123456789abcdefghj", "0123456789abcdefghjkm", "0123456789ABCDEFGHJK",
		"0123456789abcdefghji", "0123456789abcdefghj\x00", "0123456789abcdefghjé"[:20]} {
		if ValidReaderSecret(bad) {
			t.Errorf("ValidReaderSecret(%q) = true", bad)
		}
	}
	if got := ReaderKey("spiketoken"); got != "84f094a10be17367b7720a7a0a3536fa" {
		t.Fatalf("ReaderKey(spiketoken) = %q, the spike's key", got)
	}
}

// Security-critical: a reader token resolves only as KOReader sends it
// (ResolveReaderKey: 32 lower-case hex, a username of 1 to 200 bytes), and
// nowhere a route lists another kind; no other credential resolves as one.
func TestReaderTokenOnlyAsReader(t *testing.T) {
	t.Parallel()
	s, ctx := newTestService(t)
	sam := mustUser(t, s, ctx, "sam", "sam-password", RoleUser)
	phone, phoneID := mustSession(t, s, ctx, sam.ID, "phone")
	secret, _, err := s.IssueReaderToken(ctx, sam.ID, phoneID, "Kobo Clara")
	if err != nil {
		t.Fatal(err)
	}
	key := ReaderKey(secret)
	u, cred, err := s.ResolveReaderKey(ctx, "anything typed", key, Presence{})
	if err != nil || u.ID != sam.ID || cred.Kind != KindReader || cred.DeviceName != "Kobo Clara" {
		t.Fatalf("allowed: = %v, %+v, %v", u, cred, err)
	}
	// Denied: the key in another form, or no username.
	for name, c := range map[string]struct{ user, key string }{
		"the raw secret":      {"sam", secret},
		"the key upper-case":  {"sam", strings.ToUpper(key)},
		"the key cut short":   {"sam", key[:31]},
		"the key with extra":  {"sam", key + "0"},
		"no username":         {"", key},
		"a 201-byte username": {strings.Repeat("u", 201), key},
		"another md5":         {"sam", ReaderKey(secret + "x")},
	} {
		if _, _, err := s.ResolveReaderKey(ctx, c.user, c.key, Presence{}); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("%s = %v, want ErrInvalidToken", name, err)
		}
	}
	if _, _, err := s.ResolveReaderKey(ctx, strings.Repeat("u", 200), key, Presence{}); err != nil {
		t.Errorf("a 200-byte username = %v, want accepted", err)
	}
	// Denied: the reader token, raw or as its key, where every other route
	// looks (session or API key, a book's media, the feed, the Bridge, an
	// exchange).
	for _, kinds := range [][]string{{KindSession, KindAPI}, {KindSession, KindAPI, KindCast}, {KindFeed}, {KindBridge}, {KindPairing}} {
		for form, presented := range map[string]string{"raw": secret, "md5": key} {
			if _, _, err := s.ResolveRequest(ctx, presented, Presence{}, kinds...); !errors.Is(err, ErrInvalidToken) {
				t.Errorf("ResolveRequest(%s, %v) = %v, want ErrInvalidToken", form, kinds, err)
			}
		}
	}
	if _, err := consumePairing(s, ctx, key); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("ConsumePairing(key) = %v, want ErrInvalidToken", err)
	}
	// Denied: another credential of the person's in x-auth-key, as itself or
	// as its md5.
	apiKey, _, err := s.IssueAPIToken(ctx, sam.ID, phoneID, "cron")
	if err != nil {
		t.Fatal(err)
	}
	feed := mustFeed(t, s, ctx, sam.ID, phoneID)
	for name, other := range map[string]string{"session": phone, "api key": apiKey, "feed": feed} {
		if _, _, err := s.ResolveReaderKey(ctx, "sam", other, Presence{}); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("a %s as the key = %v, want ErrInvalidToken", name, err)
		}
		if _, _, err := s.ResolveReaderKey(ctx, "sam", ReaderKey(other), Presence{}); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("a %s's md5 as the key = %v, want ErrInvalidToken", name, err)
		}
	}
	// The touch: a request records when the token was last used.
	list, err := s.ListReaderTokens(ctx, sam.ID)
	if err != nil || len(list) != 1 || list[0].LastSeen == nil {
		t.Fatalf("list after use = %+v %v, want last_seen set", list, err)
	}
}

// Mint, list and revoke are the owner's: the cap, another person's id, an ended
// session, and a disabled account.
func TestReaderTokenLifecycle(t *testing.T) {
	t.Parallel()
	s, ctx := newTestService(t)
	sam := mustUser(t, s, ctx, "sam", "sam-password", RoleUser)
	bob := mustUser(t, s, ctx, "bob", "bob-password", RoleUser)
	_, phoneID := mustSession(t, s, ctx, sam.ID, "phone")
	_, bobPhone := mustSession(t, s, ctx, bob.ID, "phone")
	first, firstID := mustReader(t, s, ctx, sam.ID, phoneID, "Kobo")
	bobSecret, bobID := mustReader(t, s, ctx, bob.ID, bobPhone, "Boox")
	for i := 1; i < MaxReaderTokens; i++ {
		mustReader(t, s, ctx, sam.ID, phoneID, "more")
	}
	// Denied: the 11th live one.
	if _, _, err := s.IssueReaderToken(ctx, sam.ID, phoneID, "one too many"); !errors.Is(err, ErrReaderLimit) {
		t.Fatalf("11th = %v, want ErrReaderLimit", err)
	}
	list, err := s.ListReaderTokens(ctx, sam.ID)
	if err != nil || len(list) != MaxReaderTokens || list[len(list)-1].ID != firstID || list[len(list)-1].Name != "Kobo" {
		t.Fatalf("list = %+v %v, want 10, the first last", list, err)
	}
	// Denied: another person's id, a session's id, an unknown id.
	for name, id := range map[string]int64{"bob's": bobID, "a session's": phoneID, "unknown": 99999} {
		if err := s.RevokeReaderToken(ctx, sam.ID, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("revoke %s = %v, want ErrNotFound", name, err)
		}
	}
	if err := readerLive(s, ctx, bobSecret); err != nil {
		t.Fatalf("bob's token after sam's refused revoke = %v", err)
	}
	// Allowed: sam's own; it is dead on the very next request, and the cap has
	// room again.
	if err := s.RevokeReaderToken(ctx, sam.ID, firstID); err != nil {
		t.Fatal(err)
	}
	wantLive(t, "a revoked reader token", false, readerLive(s, ctx, first))
	if err := s.RevokeReaderToken(ctx, sam.ID, firstID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke twice = %v, want ErrNotFound", err)
	}
	if _, _, err := s.IssueReaderToken(ctx, sam.ID, phoneID, "room again"); err != nil {
		t.Fatalf("after a revoke = %v", err)
	}
	// Denied: a mint from a session signed out since the request's check.
	if err := s.RevokeOwnDevice(ctx, sam.ID, phoneID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.IssueReaderToken(ctx, sam.ID, phoneID, "late"); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("mint from an ended session = %v, want ErrInvalidToken", err)
	}
	// Denied: a disabled account's token; allowed again once enabled.
	if err := s.UpdateUser(ctx, bob.ID, UserChanges{Disabled: new(true)}); err != nil {
		t.Fatal(err)
	}
	wantLive(t, "a disabled account's reader token", false, readerLive(s, ctx, bobSecret))
	if err := s.UpdateUser(ctx, bob.ID, UserChanges{Disabled: new(false)}); err != nil {
		t.Fatal(err)
	}
	wantLive(t, "an enabled again account's reader token", true, readerLive(s, ctx, bobSecret))
}

// Owner answer Q1: a kid may mint one, and the switch to a kid keeps the
// tokens a grown-up made (while it ends their API keys).
func TestReaderTokenKids(t *testing.T) {
	t.Parallel()
	s, ctx := newTestService(t)
	adam := mustUser(t, s, ctx, "adam", "adam-password", RoleUser)
	_, adamPhone := mustSession(t, s, ctx, adam.ID, "phone")
	evie := mustMember(t, s, ctx, adam.ID, NewMember{Name: "Evie", Kind: MemberKid, Access: MemberAll})
	evieTok, _, err := s.MemberSession(ctx, adam.ID, evie.ID, "tablet", adamPhone)
	if err != nil {
		t.Fatal(err)
	}
	_, evieCred, err := s.ResolveRequest(ctx, evieTok, Presence{}, KindSession)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.IssueReaderToken(ctx, evie.ID, evieCred.ID, "Evie's Kobo"); err != nil {
		t.Fatalf("a kid's mint = %v, want allowed", err)
	}

	bob := mustUser(t, s, ctx, "bob", "bob-password", RoleUser)
	_, bobPhone := mustSession(t, s, ctx, bob.ID, "phone")
	reader, _ := mustReader(t, s, ctx, bob.ID, bobPhone, "Kobo")
	key, _, err := s.IssueAPIToken(ctx, bob.ID, bobPhone, "cron")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateUser(ctx, bob.ID, UserChanges{Household: &HouseholdChange{Owner: adam.ID, Kind: MemberKid, Access: MemberAll}}); err != nil {
		t.Fatal(err)
	}
	u, _, err := s.ResolveReaderKey(ctx, "bob", ReaderKey(reader), Presence{})
	if err != nil || !u.IsKid() {
		t.Fatalf("a reader token after the switch to a kid = %v %v, want it kept, read as a kid", u, err)
	}
	_, _, err = s.ResolveRequest(ctx, key, Presence{}, KindSession, KindAPI)
	wantLive(t, "an API key after the switch to a kid", false, err)
}

// Security-critical (decision 4): every pass that ends API keys ends reader
// tokens beside them. End keys counts them apart; a password change keeps the
// person's own and ends a member's made on another of the person's devices,
// as do Sign out everywhere, a move into another household (leaveOwners) and a
// device revoke with its members; a device revoke by id never reaches one (not
// a device).
func TestReaderTokenEndedWithAPIKeys(t *testing.T) {
	t.Parallel()
	t.Run("end keys", func(t *testing.T) {
		t.Parallel()
		s, ctx := newTestService(t)
		sam := mustUser(t, s, ctx, "sam", "sam-password", RoleUser)
		bob := mustUser(t, s, ctx, "bob", "bob-password", RoleUser)
		_, phone := mustSession(t, s, ctx, sam.ID, "phone")
		_, bobPhone := mustSession(t, s, ctx, bob.ID, "phone")
		a, _ := mustReader(t, s, ctx, sam.ID, phone, "Kobo")
		b, _ := mustReader(t, s, ctx, sam.ID, phone, "Boox")
		other, _ := mustReader(t, s, ctx, bob.ID, bobPhone, "Kobo")
		ended, err := s.EndKeys(ctx, sam.ID)
		if err != nil || ended.ReaderTokens != 2 || ended.APIKeys != 0 || ended.CalendarLink {
			t.Fatalf("end keys = %+v %v, want 2 reader tokens", ended, err)
		}
		wantLive(t, "a reader token after End keys", false, readerLive(s, ctx, a))
		wantLive(t, "the other reader token after End keys", false, readerLive(s, ctx, b))
		wantLive(t, "another person's reader token", true, readerLive(s, ctx, other))
	})
	// The owner's passes over a grown-up member's tokens made on the owner's
	// laptop, on the kept phone and on the member's own device.
	type made struct {
		owner                *User
		phone, laptop        int64
		onLaptop, onPhone    string
		own, ownersOwnReader string
	}
	mint := func(t *testing.T, s *Service, ctx context.Context) made {
		t.Helper()
		owner := mustUser(t, s, ctx, "adam", "adam-password", RoleUser)
		_, phone := mustSession(t, s, ctx, owner.ID, "phone")
		_, laptop := mustSession(t, s, ctx, owner.ID, "laptop")
		gus := mustMember(t, s, ctx, owner.ID, NewMember{Name: "Gus", Kind: MemberGrownup, Access: MemberAll})
		on := func(device int64) int64 {
			t.Helper()
			if device == 0 {
				_, id := mustSession(t, s, ctx, gus.ID, "own phone")
				return id
			}
			tok, _, err := s.MemberSession(ctx, owner.ID, gus.ID, "here", device)
			if err != nil {
				t.Fatal(err)
			}
			_, cred, err := s.ResolveRequest(ctx, tok, Presence{}, KindSession)
			if err != nil {
				t.Fatal(err)
			}
			return cred.ID
		}
		m := made{owner: owner, phone: phone, laptop: laptop}
		m.onLaptop, _ = mustReader(t, s, ctx, gus.ID, on(laptop), "Kobo")
		m.onPhone, _ = mustReader(t, s, ctx, gus.ID, on(phone), "Kobo")
		m.own, _ = mustReader(t, s, ctx, gus.ID, on(0), "Kobo")
		m.ownersOwnReader, _ = mustReader(t, s, ctx, owner.ID, laptop, "Adam's Kobo")
		return m
	}
	check := func(t *testing.T, s *Service, ctx context.Context, m made, laptopEnded, phoneEnded bool) {
		t.Helper()
		wantLive(t, "the member's token made on the laptop", !laptopEnded, readerLive(s, ctx, m.onLaptop))
		wantLive(t, "the member's token made on the phone", !phoneEnded, readerLive(s, ctx, m.onPhone))
		wantLive(t, "the member's token made on their own device", true, readerLive(s, ctx, m.own))
		wantLive(t, "the owner's own token", true, readerLive(s, ctx, m.ownersOwnReader))
	}
	t.Run("password change", func(t *testing.T) {
		t.Parallel()
		s, ctx := newTestService(t)
		m := mint(t, s, ctx)
		if err := s.SetPassword(ctx, m.owner.ID, "a-new-password", m.phone); err != nil {
			t.Fatal(err)
		}
		check(t, s, ctx, m, true, false)
	})
	t.Run("sign out everywhere", func(t *testing.T) {
		t.Parallel()
		s, ctx := newTestService(t)
		m := mint(t, s, ctx)
		if _, err := s.SignOutEverywhere(ctx, m.owner.ID, 0); err != nil {
			t.Fatal(err)
		}
		check(t, s, ctx, m, true, true)
	})
	t.Run("device revoke", func(t *testing.T) {
		t.Parallel()
		s, ctx := newTestService(t)
		m := mint(t, s, ctx)
		if _, err := s.RevokeOwnDeviceAndMembers(ctx, m.owner.ID, m.laptop, false); err != nil {
			t.Fatal(err)
		}
		check(t, s, ctx, m, false, false) // without its members: theirs stay
		if _, err := s.RevokeOwnDeviceAndMembers(ctx, m.owner.ID, m.phone, true); err != nil {
			t.Fatal(err)
		}
		check(t, s, ctx, m, false, true)
	})
	t.Run("a reader token is no device", func(t *testing.T) {
		t.Parallel()
		s, ctx := newTestService(t)
		sam := mustUser(t, s, ctx, "sam", "sam-password", RoleUser)
		_, phone := mustSession(t, s, ctx, sam.ID, "phone")
		secret, id := mustReader(t, s, ctx, sam.ID, phone, "Kobo")
		if err := s.RevokeOwnDevice(ctx, sam.ID, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a device revoke of a reader token = %v, want ErrNotFound", err)
		}
		devices, err := s.ListDevices(ctx, sam.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range devices {
			if d.ID == id {
				t.Fatalf("a reader token listed as a device: %+v", d)
			}
		}
		wantLive(t, "the reader token", true, readerLive(s, ctx, secret))
	})
	t.Run("a move to another household", func(t *testing.T) {
		t.Parallel()
		s, ctx := newTestService(t)
		m := mint(t, s, ctx)
		nina := mustUser(t, s, ctx, "nina", "nina-password", RoleUser)
		var gus int64
		if err := s.db.QueryRowContext(ctx, `SELECT id FROM users WHERE managed_by = ?`, m.owner.ID).Scan(&gus); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateUser(ctx, gus, UserChanges{Household: &HouseholdChange{Owner: nina.ID, Kind: MemberGrownup, Access: MemberAll}}); err != nil {
			t.Fatal(err)
		}
		// Every token made on the old owner's devices ends; their own stays.
		check(t, s, ctx, m, true, true)
	})
}

// A reader token's lookup is cached like an API key's, and never past its
// revoke (the write moves the content generation).
func TestReaderTokenRevokeBeatsCache(t *testing.T) {
	t.Parallel()
	s, ctx := newTestService(t)
	sam := mustUser(t, s, ctx, "sam", "sam-password", RoleUser)
	_, phone := mustSession(t, s, ctx, sam.ID, "phone")
	secret, id := mustReader(t, s, ctx, sam.ID, phone, "Kobo")
	for range 3 {
		if err := readerLive(s, ctx, secret); err != nil {
			t.Fatal(err)
		}
	}
	if !cached(s, ReaderKey(secret)) {
		t.Fatal("a reader token's lookup was not cached")
	}
	if err := s.RevokeReaderToken(ctx, sam.ID, id); err != nil {
		t.Fatal(err)
	}
	wantLive(t, "a cached reader token after its revoke", false, readerLive(s, ctx, secret))
}

// Security-critical (server#702): an owner lists and ends their members' reader
// tokens, a kid's and a grown-up's alike, and nothing else: never a session,
// an API key, an ended token or another person's, and never another owner's
// member's or an independent person's.
func TestMemberReaderTokens(t *testing.T) {
	t.Parallel()
	s, ctx := newTestService(t)
	adam := mustUser(t, s, ctx, "adam", "adam-password", RoleUser)
	bob := mustUser(t, s, ctx, "bob", "bob-password", RoleUser)
	carl := mustUser(t, s, ctx, "carl", "carl-password", RoleUser)
	evie := mustMember(t, s, ctx, adam.ID, NewMember{Name: "Evie", Kind: MemberKid, Access: MemberAll})
	gwen := mustMember(t, s, ctx, adam.ID, NewMember{Name: "Gwen", Kind: MemberGrownup, Access: MemberAll})
	bea := mustMember(t, s, ctx, bob.ID, NewMember{Name: "Bea", Kind: MemberGrownup, Access: MemberAll})

	_, evieTablet := mustSession(t, s, ctx, evie.ID, "tablet")
	evieSecret, evieKobo := mustReader(t, s, ctx, evie.ID, evieTablet, "Evie's Kobo")
	_, gwenPhone := mustSession(t, s, ctx, gwen.ID, "phone")
	gwenSecret, gwenBoox := mustReader(t, s, ctx, gwen.ID, gwenPhone, "Gwen's Boox")
	_, gwenEnded := mustReader(t, s, ctx, gwen.ID, gwenPhone, "Old Kobo")
	if err := s.RevokeReaderToken(ctx, gwen.ID, gwenEnded); err != nil {
		t.Fatal(err)
	}
	gwenKeySecret, gwenKey, err := s.IssueAPIToken(ctx, gwen.ID, gwenPhone, "cron")
	if err != nil {
		t.Fatal(err)
	}
	_, beaPhone := mustSession(t, s, ctx, bea.ID, "phone")
	beaSecret, beaKobo := mustReader(t, s, ctx, bea.ID, beaPhone, "Bea's Kobo")
	_, carlPhone := mustSession(t, s, ctx, carl.ID, "phone")
	carlSecret, carlKobo := mustReader(t, s, ctx, carl.ID, carlPhone, "Carl's Kobo")
	_, adamPhone := mustSession(t, s, ctx, adam.ID, "phone")
	adamSecret, adamKobo := mustReader(t, s, ctx, adam.ID, adamPhone, "Adam's Kobo")

	// Allowed: the kid's and the grown-up's live reader tokens, nothing else.
	for _, c := range []struct {
		who  Member
		want int64
	}{{evie, evieKobo}, {gwen, gwenBoox}} {
		list, err := s.MemberReaderTokens(ctx, adam.ID, c.who.ID)
		if err != nil || len(list) != 1 || list[0].ID != c.want {
			t.Fatalf("%s's reader tokens = %+v %v, want only %d", c.who.Name, list, err, c.want)
		}
	}

	// Denied: not that member's live reader token is ErrNotFound and untouched.
	for name, id := range map[string]int64{
		"the member's API key":     gwenKey.ID,
		"the member's session":     gwenPhone,
		"another member's token":   evieKobo,
		"an ended token":           gwenEnded,
		"another owner's member's": beaKobo,
		"unknown":                  99999,
	} {
		if _, err := s.RevokeMemberReaderToken(ctx, adam.ID, gwen.ID, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("end %s = %v, want ErrNotFound", name, err)
		}
	}
	wantLive(t, "evie's token after the refused ends", true, readerLive(s, ctx, evieSecret))
	wantLive(t, "bea's token after the refused ends", true, readerLive(s, ctx, beaSecret))
	if _, _, err := s.ResolveRequest(ctx, gwenKeySecret, Presence{}, KindAPI); err != nil {
		t.Fatalf("a member's API key after the refused ends = %v", err)
	}

	// Denied: another owner's member, an independent person, an owner or a
	// member asking for themselves, a member for their owner, an unknown id:
	// ErrNotMember both ways, each with that person's live token.
	for name, c := range map[string]struct{ owner, id, token int64 }{
		"another owner's member": {adam.ID, bea.ID, beaKobo},
		"not their member":       {bob.ID, evie.ID, evieKobo},
		"an independent person":  {adam.ID, carl.ID, carlKobo},
		"an owner for themself":  {adam.ID, adam.ID, adamKobo},
		"a member for themself":  {evie.ID, evie.ID, evieKobo},
		"a member for the owner": {gwen.ID, adam.ID, adamKobo},
		"unknown":                {adam.ID, 99999, 0},
	} {
		if _, err := s.MemberReaderTokens(ctx, c.owner, c.id); !errors.Is(err, ErrNotMember) {
			t.Errorf("list %s = %v, want ErrNotMember", name, err)
		}
		if _, err := s.RevokeMemberReaderToken(ctx, c.owner, c.id, c.token); !errors.Is(err, ErrNotMember) {
			t.Errorf("end %s = %v, want ErrNotMember", name, err)
		}
	}
	wantLive(t, "evie's token after the refused owners", true, readerLive(s, ctx, evieSecret))
	wantLive(t, "bea's token after the refused owners", true, readerLive(s, ctx, beaSecret))
	wantLive(t, "carl's token after the refused owners", true, readerLive(s, ctx, carlSecret))
	wantLive(t, "adam's own token after the refused owners", true, readerLive(s, ctx, adamSecret))

	// Allowed: the owner ends the kid's token: dead on the very next request,
	// its sync places gone (0103's trigger), the list empty (not null), and
	// the grown-up's untouched.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO libraries(name, root, created_at) VALUES('Books', '/books', 't')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO kosync_places(token_id, library_id, rel_path, document, device,
	    device_id, progress, percentage, updated_at) VALUES(?, (SELECT id FROM libraries), 'a/b', 'doc', 'Kobo', 'k1', '/body', 0.5, 't')`,
		evieKobo); err != nil {
		t.Fatal(err)
	}
	m, err := s.RevokeMemberReaderToken(ctx, adam.ID, evie.ID, evieKobo)
	if err != nil || m.ID != evie.ID {
		t.Fatalf("end evie's token = %+v %v", m, err)
	}
	wantLive(t, "a kid's token the owner ended", false, readerLive(s, ctx, evieSecret))
	var places int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kosync_places WHERE token_id = ?`, evieKobo).Scan(&places); err != nil || places != 0 {
		t.Fatalf("the ended token's places = %d %v, want 0", places, err)
	}
	if list, err := s.MemberReaderTokens(ctx, adam.ID, evie.ID); err != nil || list == nil || len(list) != 0 {
		t.Fatalf("evie's list after the end = %#v %v, want []", list, err)
	}
	if _, err := s.RevokeMemberReaderToken(ctx, adam.ID, evie.ID, evieKobo); !errors.Is(err, ErrNotFound) {
		t.Fatalf("end twice = %v, want ErrNotFound", err)
	}
	wantLive(t, "the grown-up's token beside it", true, readerLive(s, ctx, gwenSecret))
	// Allowed: the grown-up's too.
	if _, err := s.RevokeMemberReaderToken(ctx, adam.ID, gwen.ID, gwenBoox); err != nil {
		t.Fatal(err)
	}
	wantLive(t, "a grown-up's token the owner ended", false, readerLive(s, ctx, gwenSecret))
}

package api

import (
	"context"
	"crypto/md5" //nolint:gosec // KOReader's key is the MD5 of the secret: the tests send what it sends
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/epubpos"
	"github.com/kodestar/audiosilo-server/internal/kosync"
)

// KOReader sync (v2.8.0 B1, server#234), security-critical: an e-reader token
// works on the /kosync routes and nowhere else, and nothing but an e-reader
// token works there. Its owner mints, lists and ends their own (a kid too, a
// demo account or an API key never); an admin's End keys ends them. A push or
// pull reaches only the token owner's books, by the owner's scope.

// kosyncDoc is a KOReader document id (pg84's partial MD5): the fake service
// maps it to the env's book with an ebook.
const kosyncDoc = "ae2666c78baed5346c8084413e9ce345"

// The fake converter's table: one place KOReader sends and the CFI it means.
const (
	kosyncX   = "/body/DocFragment[21]/body/div/p[12]/text().650"
	kosyncCFI = "epubcfi(/6/42!/4/2/26/1:650)"
)

// kosyncDo sends KOReader's request: its auth headers (empty for none), never
// an Authorization header.
func kosyncDo(t *testing.T, e *testEnv, method, path, user, key, body string) (*http.Response, string) {
	t.Helper()
	h := map[string]string{"Accept": "application/vnd.koreader.v1+json"}
	if user != "" {
		h["X-Auth-User"] = user
	}
	if key != "" {
		h["X-Auth-Key"] = key
	}
	if body != "" {
		h["Content-Type"] = "application/json"
	}
	return e.doHeaders(t, method, path, "", body, h)
}

// kosyncCall is kosyncDo's status and body.
func kosyncCall(t *testing.T, e *testEnv, method, path, user, key, body string) (int, string) {
	t.Helper()
	resp, out := kosyncDo(t, e, method, path, user, key, body)
	return resp.StatusCode, out
}

// md5Hex is KOReader's key for a secret.
func md5Hex(s string) string {
	sum := md5.Sum([]byte(s)) //nolint:gosec // see the import
	return hex.EncodeToString(sum[:])
}

// mintReader makes an e-reader token as tok through the API, wanting 201, and
// returns its id and secret.
func mintReader(t *testing.T, e *testEnv, tok, name string) (int64, string) {
	t.Helper()
	resp, body := e.do(t, "POST", "/api/v1/me/reader-tokens", tok, fmt.Sprintf(`{"name":%q}`, name))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("mint %q = %d %s", name, resp.StatusCode, body)
	}
	var out readerTokenMinted
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	return out.Reader.ID, out.Secret
}

// kosyncAuthed is GET /kosync/users/auth's status for user and secret.
func kosyncAuthed(t *testing.T, e *testEnv, secret string) int {
	t.Helper()
	code, _ := kosyncCall(t, e, "GET", "/kosync/users/auth", "reader", auth.ReaderKey(secret), "")
	return code
}

// fakeKosync is a kosync service over the catalog whose one document id
// (kosyncDoc) names lib's book at path, converting with kosyncPositions.
func fakeKosync(e *testEnv, lib int64, path string) *kosync.Service {
	return kosync.New(kosync.Config{Catalog: e.cat,
		Books: func(_ context.Context, md5 string) ([]catalog.EbookHashMatch, error) {
			if md5 != kosyncDoc {
				return nil, nil
			}
			return []catalog.EbookHashMatch{{LibraryID: lib, BookPath: path, Current: true}}, nil
		},
		Open: func(context.Context, catalog.Library, *catalog.Book) (kosync.Positions, func(), error) {
			return kosyncPositions{}, func() {}, nil
		},
	})
}

// kosyncPositions converts kosyncX and kosyncCFI into each other, nothing else.
type kosyncPositions struct{}

func (kosyncPositions) ToCFI(x string) (string, error) {
	if x == kosyncX {
		return kosyncCFI, nil
	}
	return "", epubpos.ErrUnresolved
}

func (kosyncPositions) SpineStartCFI(string) (string, error) { return "", epubpos.ErrUnresolved }

func (kosyncPositions) ToXPointer(cfi string) (string, error) {
	if cfi == kosyncCFI {
		return kosyncX, nil
	}
	return "", epubpos.ErrUnresolved
}

func (kosyncPositions) SpineStartXPointer(string) (string, error) { return "", epubpos.ErrUnresolved }

func (kosyncPositions) XPointerAt(float64) (string, error) { return "", epubpos.ErrUnresolved }

// kosyncPush is a valid push body at progress and pct from device id devID.
func kosyncPush(document, progress string, pct float64, devID string) string {
	return fmt.Sprintf(`{"document":%q,"progress":%q,"percentage":%v,"device":"Kobo Libra","device_id":%q}`,
		document, progress, pct, devID)
}

// wantKosync401 fails unless resp is KOReader's 401: {"message":"Unauthorized"},
// marked as the server's own, no-store.
func wantKosync401(t *testing.T, name string, resp *http.Response, body string) {
	t.Helper()
	if resp.StatusCode != http.StatusUnauthorized || body != `{"message":"Unauthorized"}`+"\n" {
		t.Errorf("%s = %d %q, want 401 {\"message\":\"Unauthorized\"}", name, resp.StatusCode, body)
		return
	}
	if resp.Header.Get(headerUnauthorized) == "" {
		t.Errorf("%s: 401 without %s", name, headerUnauthorized)
	}
	if !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		t.Errorf("%s: Cache-Control %q, want no-store", name, resp.Header.Get("Cache-Control"))
	}
}

// TestKosyncAuth: an e-reader token's key (the MD5 of its secret, any
// non-empty username) is the only credential the kosync routes take. Missing,
// wrong, upper-case and raw keys, every other kind of token (as a key, a
// Bearer header or ?token=), a revoked token and a disabled account's are
// KOReader's 401; registration is a 403 with the code KOReader reads.
func TestKosyncAuth(t *testing.T) {
	t.Parallel()
	b := newBridgeEnv(t)
	ctx := context.Background()
	ann, annTok := newUserWithSession(t, b.testEnv, "ann", false)
	_, secret := mintReader(t, b.testEnv, annTok, "Kobo")
	key := auth.ReaderKey(secret)
	_, apiKey := b.mintAPIKey(t, annTok, "dash")
	cast, _ := b.auth.IssueToken(ctx, ann, auth.KindCast, "cast", 0)
	feed, _, err := b.auth.IssueFeedToken(ctx, ann, b.credentialID(t, annTok))
	if err != nil {
		t.Fatal(err)
	}

	// Allowed: the key under any username, on every authenticated route.
	for _, user := range []string{"ann", "someone else", "x"} {
		resp, body := kosyncDo(t, b.testEnv, "GET", "/kosync/users/auth", user, key, "")
		if resp.StatusCode != http.StatusOK || body != `{"authorized":"OK"}`+"\n" {
			t.Fatalf("auth as %q = %d %s", user, resp.StatusCode, body)
		}
		if !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
			t.Fatalf("auth: Cache-Control %q", resp.Header.Get("Cache-Control"))
		}
	}
	if code, body := kosyncCall(t, b.testEnv, "GET", "/kosync/syncs/progress/"+kosyncDoc, "ann", key, ""); code != http.StatusOK {
		t.Fatalf("pull = %d %s", code, body)
	}
	if code, body := kosyncCall(t, b.testEnv, "PUT", "/kosync/syncs/progress", "ann", key, kosyncPush(kosyncDoc, kosyncX, 0.4, "KOBO1")); code != http.StatusOK {
		t.Fatalf("push = %d %s", code, body)
	}

	// Denied: anything else, on each route.
	routes := []struct{ method, path, body string }{
		{"GET", "/kosync/users/auth", ""},
		{"GET", "/kosync/syncs/progress/" + kosyncDoc, ""},
		{"PUT", "/kosync/syncs/progress", kosyncPush(kosyncDoc, kosyncX, 0.4, "KOBO1")},
	}
	for _, d := range []struct{ name, user, key string }{
		{"no headers", "", ""},
		{"no username", "", key},
		{"no key", "ann", ""},
		{"a username over 200 bytes", strings.Repeat("a", 201), key},
		{"the key in upper case", "ann", strings.ToUpper(key)},
		{"the raw secret", "ann", secret},
		{"a wrong key", "ann", md5Hex("not the secret")},
		{"a session's MD5", "ann", md5Hex(annTok)},
		{"an API key's MD5", "ann", md5Hex(apiKey)},
		{"a cast token's MD5", "ann", md5Hex(cast)},
		{"a feed token's MD5", "ann", md5Hex(feed)},
		{"a Bridge token's MD5", "ann", md5Hex(b.bridgeTok)},
		{"a session", "ann", annTok},
		{"a Bridge token", "ann", b.bridgeTok},
	} {
		for _, r := range routes {
			resp, body := kosyncDo(t, b.testEnv, r.method, r.path, d.user, d.key, r.body)
			wantKosync401(t, d.name+" on "+r.method+" "+r.path, resp, body)
		}
	}
	// Authorization and ?token= are never read there.
	for name, tok := range map[string]string{"session": annTok, "API key": apiKey, "cast": cast, "feed": feed,
		"bridge": b.bridgeTok, "reader secret": secret, "reader key": key} {
		resp, body := b.do(t, "GET", "/kosync/users/auth", tok, "")
		wantKosync401(t, name+" as a Bearer token", resp, body)
		resp, body = b.do(t, "GET", "/kosync/users/auth?token="+url.QueryEscape(tok), "", "")
		wantKosync401(t, name+" as ?token=", resp, body)
	}

	// Registration: no account is made here.
	resp, body := kosyncDo(t, b.testEnv, "POST", "/kosync/users/create", "", "", `{"username":"ann","password":"x"}`)
	var reg map[string]any
	if resp.StatusCode != http.StatusForbidden || json.Unmarshal([]byte(body), &reg) != nil || len(reg) != 2 ||
		reg["code"] != float64(2002) || reg["message"] != kosyncRegistration {
		t.Fatalf("register = %d %s, want 403 {code 2002, message}", resp.StatusCode, body)
	}

	// A disabled account's token is refused; enabled again, it works.
	disabled, enabled := true, false
	if err := b.auth.UpdateUser(ctx, ann, auth.UserChanges{Disabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	resp, body = kosyncDo(t, b.testEnv, "GET", "/kosync/users/auth", "ann", key, "")
	wantKosync401(t, "a disabled account", resp, body)
	if err := b.auth.UpdateUser(ctx, ann, auth.UserChanges{Disabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	if kosyncAuthed(t, b.testEnv, secret) != http.StatusOK {
		t.Fatal("enabled again: the token is refused")
	}
}

// TestReaderTokenElsewhere: an e-reader token, as its secret or its key, is a
// 401 on every route but kosync's: the API (the reader-token routes too), the
// ebook, a stream and a cover by ?token=, the calendar feed and the Bridge's.
func TestReaderTokenElsewhere(t *testing.T) {
	t.Parallel()
	e := newEbookEnv(t)
	_, secret := mintReader(t, e.testEnv, e.annTok, "Kobo")
	key := auth.ReaderKey(secret)
	lib := strconv.FormatInt(e.lib.ID, 10)
	for _, tok := range []string{secret, key} {
		for _, r := range []struct{ method, path, body string }{
			{"GET", "/api/v1/me", ""},
			{"GET", "/api/v1/me/reader-tokens", ""},
			{"POST", "/api/v1/me/reader-tokens", `{"name":"more"}`},
			{"GET", e.at("ebook", ebookBook), ""},
			{"GET", e.at("reading-progress", ebookBook), ""},
			{"GET", "/api/v1/libraries/" + lib + "/books", ""},
			{"PUT", "/api/v1/bridge/status", `{"version":"0.7.0"}`},
		} {
			if got := e.status(t, r.method, r.path, tok, r.body); got != http.StatusUnauthorized {
				t.Errorf("%s %s as a reader token = %d, want 401", r.method, r.path, got)
			}
		}
		for _, p := range []string{
			e.at("stream", ebookTrack) + "&token=" + url.QueryEscape(tok),
			e.at("cover", ebookBook) + "&token=" + url.QueryEscape(tok),
			feedURL(tok),
		} {
			if got := e.status(t, "GET", p, "", ""); got != http.StatusUnauthorized {
				t.Errorf("GET %s = %d, want 401", p, got)
			}
		}
	}
	// The same routes take ann's session: the 401s are the token's.
	if got := e.status(t, "GET", e.at("ebook", ebookBook), e.annTok, ""); got != http.StatusOK {
		t.Fatalf("ebook as ann's session = %d", got)
	}
}

// readerTokenList is GET /me/reader-tokens as tok, wanting 200.
func readerTokenList(t *testing.T, e *testEnv, tok string) (readerTokens, string) {
	t.Helper()
	resp, body := e.do(t, "GET", "/api/v1/me/reader-tokens", tok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list = %d %s", resp.StatusCode, body)
	}
	var out readerTokens
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	return out, body
}

// TestReaderTokenRoutes: a person mints, lists and ends their own e-reader
// tokens with a session (a kid too, owner answers 2026-12-15); the secret is
// shown once and never listed. Another person's token is a 404 and stays; an
// API key, a demo account and a signed-out session are refused; a name is
// required and short; past the cap is 409 reader_limit.
func TestReaderTokenRoutes(t *testing.T) {
	t.Parallel()
	m := newMemberEnv(t)

	// Allowed: mint, as shown once.
	resp, body := m.do(t, "POST", "/api/v1/me/reader-tokens", m.adamTok, `{"name":"  Kobo Libra  "}`)
	var minted readerTokenMinted
	if resp.StatusCode != http.StatusCreated || json.Unmarshal([]byte(body), &minted) != nil {
		t.Fatalf("mint = %d %s", resp.StatusCode, body)
	}
	if !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		t.Fatalf("mint: Cache-Control %q, want no-store", resp.Header.Get("Cache-Control"))
	}
	if len(minted.Secret) != 20 || minted.Username != "adam" || minted.KosyncPath != "/kosync" ||
		minted.Reader.Name != "Kobo Libra" || minted.Reader.ID == 0 || minted.Reader.LastSeen != nil {
		t.Fatalf("minted = %+v", minted)
	}
	if kosyncAuthed(t, m.testEnv, minted.Secret) != http.StatusOK {
		t.Fatal("the minted token is refused")
	}
	list, raw := readerTokenList(t, m.testEnv, m.adamTok)
	if list.Username != "adam" || list.KosyncPath != "/kosync" || len(list.Readers) != 1 ||
		list.Readers[0].ID != minted.Reader.ID || list.Readers[0].LastSeen == nil {
		t.Fatalf("list = %s", raw)
	}
	if strings.Contains(raw, minted.Secret) || strings.Contains(raw, auth.ReaderKey(minted.Secret)) {
		t.Fatal("the list shows the secret or its key")
	}

	// Denied: another person's token, by list and by revoke.
	if l, _ := readerTokenList(t, m.testEnv, m.bobTok); len(l.Readers) != 0 {
		t.Fatalf("bob lists %d of adam's tokens", len(l.Readers))
	}
	if got := m.status(t, "DELETE", fmt.Sprintf("/api/v1/me/reader-tokens/%d", minted.Reader.ID), m.bobTok, ""); got != http.StatusNotFound {
		t.Fatalf("bob revokes adam's token = %d, want 404", got)
	}
	if kosyncAuthed(t, m.testEnv, minted.Secret) != http.StatusOK {
		t.Fatal("bob's refused revoke ended adam's token")
	}

	// Denied: an API key, a demo account, no session, a bad name.
	_, adamKey := m.mintAPIKey(t, m.adamTok, "dash")
	_, demoTok := newUserWithSession(t, m.testEnv, "demo", true)
	revokePath := fmt.Sprintf("/api/v1/me/reader-tokens/%d", minted.Reader.ID)
	for _, d := range []struct {
		name, method, path, tok, body string
		want                          int
	}{
		{"an API key lists", "GET", "/api/v1/me/reader-tokens", adamKey, "", http.StatusForbidden},
		{"an API key mints", "POST", "/api/v1/me/reader-tokens", adamKey, `{"name":"x"}`, http.StatusForbidden},
		{"an API key revokes", "DELETE", revokePath, adamKey, "", http.StatusForbidden},
		{"a demo account lists", "GET", "/api/v1/me/reader-tokens", demoTok, "", http.StatusForbidden},
		{"a demo account mints", "POST", "/api/v1/me/reader-tokens", demoTok, `{"name":"x"}`, http.StatusForbidden},
		{"no credential", "POST", "/api/v1/me/reader-tokens", "", `{"name":"x"}`, http.StatusUnauthorized},
		{"no name", "POST", "/api/v1/me/reader-tokens", m.adamTok, `{}`, http.StatusBadRequest},
		{"a blank name", "POST", "/api/v1/me/reader-tokens", m.adamTok, `{"name":"   "}`, http.StatusBadRequest},
		{"a long name", "POST", "/api/v1/me/reader-tokens", m.adamTok, fmt.Sprintf(`{"name":%q}`, strings.Repeat("é", 101)), http.StatusBadRequest},
		{"not JSON", "POST", "/api/v1/me/reader-tokens", m.adamTok, `name=x`, http.StatusBadRequest},
		{"a bad id", "DELETE", "/api/v1/me/reader-tokens/x", m.adamTok, "", http.StatusBadRequest},
		{"an unknown id", "DELETE", "/api/v1/me/reader-tokens/99999", m.adamTok, "", http.StatusNotFound},
	} {
		if got := m.status(t, d.method, d.path, d.tok, d.body); got != d.want {
			t.Errorf("%s = %d, want %d", d.name, got, d.want)
		}
	}
	if l, _ := readerTokenList(t, m.testEnv, m.adamTok); len(l.Readers) != 1 {
		t.Fatalf("refused calls left %d tokens, want 1", len(l.Readers))
	}

	// The cap: ten live tokens, the eleventh refused until one ends.
	for i := 2; i <= auth.MaxReaderTokens; i++ {
		mintReader(t, m.testEnv, m.adamTok, fmt.Sprintf("Reader %d", i))
	}
	resp, body = m.do(t, "POST", "/api/v1/me/reader-tokens", m.adamTok, `{"name":"one too many"}`)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(body, `"code":"reader_limit"`) {
		t.Fatalf("eleventh = %d %s, want 409 reader_limit", resp.StatusCode, body)
	}

	// Allowed: revoke own; the token is refused on the next request.
	if got := m.status(t, "DELETE", revokePath, m.adamTok, ""); got != http.StatusNoContent {
		t.Fatalf("revoke = %d, want 204", got)
	}
	if kosyncAuthed(t, m.testEnv, minted.Secret) != http.StatusUnauthorized {
		t.Fatal("a revoked token still works")
	}
	if got := m.status(t, "DELETE", revokePath, m.adamTok, ""); got != http.StatusNotFound {
		t.Fatalf("revoke again = %d, want 404", got)
	}
	mintReader(t, m.testEnv, m.adamTok, "room again")

	// Allowed: a kid mints, lists and ends their own.
	_, kidTok := m.kid(t, m.adamTok, "Evie")
	kidReader, kidSecret := mintReader(t, m.testEnv, kidTok, "Evie's Kobo")
	if l, _ := readerTokenList(t, m.testEnv, kidTok); len(l.Readers) != 1 || l.Readers[0].ID != kidReader {
		t.Fatalf("kid's list = %+v", l)
	}
	if kosyncAuthed(t, m.testEnv, kidSecret) != http.StatusOK {
		t.Fatal("the kid's token is refused")
	}
	if got := m.status(t, "DELETE", fmt.Sprintf("/api/v1/me/reader-tokens/%d", kidReader), kidTok, ""); got != http.StatusNoContent {
		t.Fatalf("kid revokes = %d, want 204", got)
	}

	// A signed-out session mints nothing.
	if got := m.status(t, "POST", "/api/v1/auth/logout", m.bobTok, ""); got != http.StatusNoContent && got != http.StatusOK {
		t.Fatalf("logout = %d", got)
	}
	if got := m.status(t, "POST", "/api/v1/me/reader-tokens", m.bobTok, `{"name":"x"}`); got != http.StatusUnauthorized {
		t.Fatalf("a signed-out session mints = %d, want 401", got)
	}
}

// TestKosyncEndKeys: the admin's End keys ends a person's e-reader tokens with
// their API keys (reader_tokens in the answer and in the person's detail), and
// their synced places go with them; the person's session and another person's
// token stay.
func TestKosyncEndKeys(t *testing.T) {
	t.Parallel()
	m := newMemberEnv(t)
	ctx := context.Background()
	_, adamSecret := mintReader(t, m.testEnv, m.adamTok, "Kobo")
	_, bobSecret := mintReader(t, m.testEnv, m.bobTok, "Boox")
	m.api.kosync = fakeKosync(m.testEnv, m.lib, cradleBook)
	addEbook(t, m.testEnv, m.lib, cradleBook)
	if code, body := kosyncCall(t, m.testEnv, "PUT", "/kosync/syncs/progress", "adam", auth.ReaderKey(adamSecret),
		kosyncPush(kosyncDoc, kosyncX, 0.4, "KOBO1")); code != http.StatusOK {
		t.Fatalf("push = %d %s", code, body)
	}
	places := func() int {
		t.Helper()
		var n int
		if err := m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kosync_places p JOIN tokens t ON t.id = p.token_id
			WHERE t.user_id = ?`, m.adam).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if places() != 1 {
		t.Fatal("setup: the push stored no synced place")
	}
	detail := func() int {
		t.Helper()
		resp, body := m.do(t, "GET", "/api/v1/admin/users/"+strconv.FormatInt(m.adam, 10), m.adminTok, "")
		var out struct {
			ReaderTokens *int `json:"reader_tokens"`
		}
		if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil || out.ReaderTokens == nil {
			t.Fatalf("detail = %d %s", resp.StatusCode, body)
		}
		return *out.ReaderTokens
	}
	if detail() != 1 {
		t.Fatal("detail: reader_tokens before != 1")
	}

	resp, body := m.do(t, "POST", "/api/v1/admin/users/"+strconv.FormatInt(m.adam, 10)+"/end-keys", m.adminTok, "")
	var out struct {
		ReaderTokens *int `json:"reader_tokens"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil || out.ReaderTokens == nil || *out.ReaderTokens != 1 {
		t.Fatalf("end keys = %d %s, want reader_tokens 1", resp.StatusCode, body)
	}
	if kosyncAuthed(t, m.testEnv, adamSecret) != http.StatusUnauthorized {
		t.Fatal("adam's e-reader token survived End keys")
	}
	if places() != 0 {
		t.Fatal("adam's synced places survived End keys")
	}
	if detail() != 0 {
		t.Fatal("detail: reader_tokens after != 0")
	}
	if m.status(t, "GET", "/api/v1/me", m.adamTok, "") != http.StatusOK {
		t.Fatal("adam's session ended with his keys")
	}
	if kosyncAuthed(t, m.testEnv, bobSecret) != http.StatusOK {
		t.Fatal("bob's token ended with adam's keys")
	}
}

// addEbook puts an EPUB in the book at path of lib and scans the library again,
// so the book has an ebook kosync can sync.
func addEbook(t *testing.T, e *testEnv, libID int64, path string) {
	t.Helper()
	lib, err := e.cat.GetLibrary(context.Background(), libID)
	if err != nil {
		t.Fatal(err)
	}
	writeMap(t, lib.Root, path+"/book.epub", testEpub(t, false))
	scanFixture(t, e, lib)
}

// TestKosyncShapes: the answers exactly as KOReader reads them. A valid push is
// 200 with the document as sent and a numeric timestamp, stored or not (an
// unknown document, unknown body fields); a pull with nothing is 200 {}; an
// invalid body or document is 400 {"message"}.
func TestKosyncShapes(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	_, tok := newUserWithSession(t, e, "ann", false)
	_, secret := mintReader(t, e, tok, "Kobo")
	key := auth.ReaderKey(secret)
	push := func(body string) (int, string) {
		t.Helper()
		return kosyncCall(t, e, "PUT", "/kosync/syncs/progress", "ann", key, body)
	}

	upper := strings.ToUpper(kosyncDoc)
	code, body := push(`{"document":"` + upper + `","progress":"` + kosyncX + `","percentage":0.4,"device":"Kobo","device_id":"KOBO1",
		"metadata":{"title":"x"},"timestamp":1}`)
	var ack map[string]any
	if code != http.StatusOK || json.Unmarshal([]byte(body), &ack) != nil || len(ack) != 2 || ack["document"] != upper {
		t.Fatalf("push = %d %s, want 200 {document, timestamp}", code, body)
	}
	if ts, ok := ack["timestamp"].(float64); !ok || ts < 1.7e9 {
		t.Fatalf("timestamp = %v, want a Unix time", ack["timestamp"])
	}
	if code, body := kosyncCall(t, e, "GET", "/kosync/syncs/progress/"+kosyncDoc, "ann", key, ""); code != http.StatusOK || body != "{}\n" {
		t.Fatalf("pull with nothing = %d %q, want 200 {}", code, body)
	}

	for _, d := range []struct{ name, body string }{
		{"not JSON", `nope`},
		{"a short document", kosyncPush(kosyncDoc[1:], kosyncX, 0.4, "K")},
		{"a document not hex", kosyncPush(strings.Repeat("g", 32), kosyncX, 0.4, "K")},
		{"no percentage", `{"document":"` + kosyncDoc + `","progress":"x","device_id":"K"}`},
		{"a percentage over 1", kosyncPush(kosyncDoc, kosyncX, 1.5, "K")},
		{"a negative percentage", kosyncPush(kosyncDoc, kosyncX, -0.1, "K")},
		{"no device id", kosyncPush(kosyncDoc, kosyncX, 0.4, "")},
		{"a long device id", kosyncPush(kosyncDoc, kosyncX, 0.4, strings.Repeat("k", 191))},
		{"a long progress", kosyncPush(kosyncDoc, strings.Repeat("p", 2049), 0.4, "K")},
		{"a long device", `{"document":"` + kosyncDoc + `","progress":"x","percentage":0.4,"device":"` + strings.Repeat("d", 201) + `","device_id":"K"}`},
	} {
		code, body := push(d.body)
		var msg map[string]string
		if code != http.StatusBadRequest || json.Unmarshal([]byte(body), &msg) != nil || msg["message"] == "" {
			t.Errorf("%s = %d %s, want 400 {message}", d.name, code, body)
		}
	}
	if code, _ := push(kosyncPush(kosyncDoc, strings.Repeat("p", 2048), 1, strings.Repeat("k", 190))); code != http.StatusOK {
		t.Fatalf("push at the limits = %d, want 200", code)
	}
	for _, doc := range []string{"short", strings.Repeat("z", 32)} {
		if code, _ := kosyncCall(t, e, "GET", "/kosync/syncs/progress/"+doc, "ann", key, ""); code != http.StatusBadRequest {
			t.Errorf("pull %s = %d, want 400", doc, code)
		}
	}
}

// kosyncPlace is a pull's answer, or nil for {}.
func kosyncPull(t *testing.T, e *testEnv, secret, document string) *kosync.Place {
	t.Helper()
	code, body := kosyncCall(t, e, "GET", "/kosync/syncs/progress/"+document, "reader", auth.ReaderKey(secret), "")
	if code != http.StatusOK {
		t.Fatalf("pull = %d %s", code, body)
	}
	if body == "{}\n" {
		return nil
	}
	var p kosync.Place
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

// readingPlace is GET /reading-progress's place as tok (nil for a 404).
func readingPlace(t *testing.T, e *testEnv, tok, client string, lib int64, path string) *catalog.ReadingProgress {
	t.Helper()
	h := map[string]string{}
	if client != "" {
		h[auth.ClientHeader] = client
	}
	resp, body := e.doHeaders(t, "GET", bookURL(lib, "reading-progress", path), tok, "", h)
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	var out struct {
		Place *catalog.ReadingProgress `json:"reading_progress"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil {
		t.Fatalf("reading place = %d %s", resp.StatusCode, body)
	}
	return out.Place
}

// TestKosyncSync: a push is the owner's reading place, in the reader's CFI,
// marked as KOReader's; a pull gives KOReader its own words back, and a place
// the reader saved since in KOReader's. Listening progress never moves. A
// person with no access to the book (another person's place, a kid outside
// their collections) reads and writes nothing; a kid inside them does both.
// The reader's own device ids can't name KOReader.
func TestKosyncSync(t *testing.T) {
	t.Parallel()
	m := newMemberEnv(t)
	addEbook(t, m.testEnv, m.lib, cradleBook)
	m.api.kosync = fakeKosync(m.testEnv, m.lib, cradleBook)
	_, bobSecret := mintReader(t, m.testEnv, m.bobTok, "Kobo")
	listening := func() string {
		t.Helper()
		_, body := m.do(t, "GET", bookURL(m.lib, "progress", cradleBook), m.bobTok, "")
		return body
	}
	before := listening()

	// Push: bob's reading place, KOReader's.
	upper := strings.ToUpper(kosyncDoc)
	if code, body := kosyncCall(t, m.testEnv, "PUT", "/kosync/syncs/progress", "bob", auth.ReaderKey(bobSecret),
		kosyncPush(upper, kosyncX, 0.4, "KOBO1")); code != http.StatusOK {
		t.Fatalf("push = %d %s", code, body)
	}
	p := readingPlace(t, m.testEnv, m.bobTok, "", m.lib, cradleBook)
	if p == nil || p.CFI != kosyncCFI || p.Progression != 0.4 || p.Source != "koreader" || p.DeviceID != "koreader:KOBO1" {
		t.Fatalf("reading place after the push = %+v", p)
	}

	// Pull: its own words back, as KOReader's device.
	got := kosyncPull(t, m.testEnv, bobSecret, upper)
	if got == nil || got.Document != upper || got.Progress != kosyncX || got.Percentage != 0.4 ||
		got.DeviceID != "KOBO1" || got.Timestamp == 0 {
		t.Fatalf("pull = %+v", got)
	}

	// A place the reader saved since comes back in KOReader's words.
	if resp, body := m.do(t, "PUT", bookURL(m.lib, "reading-progress", cradleBook), m.bobTok,
		fmt.Sprintf(`{"cfi":%q,"progression":0.5,"device_id":"web-1","updated_at":%q,"base_version":%d}`,
			kosyncCFI, time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano), p.Version)); resp.StatusCode != http.StatusOK {
		t.Fatalf("web save = %d %s", resp.StatusCode, body)
	}
	got = kosyncPull(t, m.testEnv, bobSecret, kosyncDoc)
	if got == nil || got.Progress != kosyncX || got.Percentage != 0.5 || got.DeviceID != "web-1" {
		t.Fatalf("pull after a web save = %+v", got)
	}
	if after := listening(); after != before {
		t.Fatalf("listening progress moved: %s -> %s", before, after)
	}

	// A reader's own save can't name KOReader.
	if code := m.status(t, "PUT", bookURL(m.lib, "reading-progress", cradleBook), m.bobTok,
		`{"cfi":"`+kosyncCFI+`","progression":0.6,"device_id":"koreader:KOBO1","updated_at":"`+time.Now().UTC().Format(time.RFC3339)+`"}`); code != http.StatusBadRequest {
		t.Fatalf("a koreader: device id = %d, want 400", code)
	}

	// Another person (adam, granted the library) sees nothing of bob's.
	_, adamSecret := mintReader(t, m.testEnv, m.adamTok, "Kobo")
	if got := kosyncPull(t, m.testEnv, adamSecret, kosyncDoc); got != nil {
		t.Fatalf("adam pulls bob's place: %+v", got)
	}

	// A kid outside their collections reads and writes nothing.
	outside := m.collection(t, m.adamTok, "Mistborn", mistbornBook)
	kid, kidTok := m.kid(t, m.adamTok, "Evie", outside)
	_, kidSecret := mintReader(t, m.testEnv, kidTok, "Evie's Kobo")
	if code, body := kosyncCall(t, m.testEnv, "PUT", "/kosync/syncs/progress", "evie", auth.ReaderKey(kidSecret),
		kosyncPush(kosyncDoc, kosyncX, 0.7, "KIDKOBO")); code != http.StatusOK {
		t.Fatalf("kid push = %d %s", code, body)
	}
	var rows int
	if err := m.db.QueryRowContext(context.Background(), `SELECT (SELECT COUNT(*) FROM reading_progress WHERE user_id = ?)
		+ (SELECT COUNT(*) FROM kosync_places p JOIN tokens t ON t.id = p.token_id WHERE t.user_id = ?)`, kid.ID, kid.ID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("a kid outside the book stored %d rows", rows)
	}
	if got := kosyncPull(t, m.testEnv, kidSecret, kosyncDoc); got != nil {
		t.Fatalf("a kid outside the book pulls %+v", got)
	}

	// A kid inside them does both.
	inside := m.collection(t, m.adamTok, "Cradle", cradleBook)
	_, kid2Tok := m.kid(t, m.adamTok, "Finn", inside)
	_, kid2Secret := mintReader(t, m.testEnv, kid2Tok, "Finn's Kobo")
	if code, body := kosyncCall(t, m.testEnv, "PUT", "/kosync/syncs/progress", "finn", auth.ReaderKey(kid2Secret),
		kosyncPush(kosyncDoc, kosyncX, 0.7, "FINNKOBO")); code != http.StatusOK {
		t.Fatalf("kid push = %d %s", code, body)
	}
	if got := kosyncPull(t, m.testEnv, kid2Secret, kosyncDoc); got == nil || got.Percentage != 0.7 || got.DeviceID != "FINNKOBO" {
		t.Fatalf("a kid inside the book pulls %+v", got)
	}
	if p := readingPlace(t, m.testEnv, kid2Tok, "", m.lib, cradleBook); p == nil || p.CFI != kosyncCFI {
		t.Fatalf("the kid's reading place = %+v", p)
	}
}

// TestKosyncNarrationEbook: KOReader syncs a book whose only ebook is the one a
// Bridge made from its narration (an e-reader token is a new client), and a
// 2.7.1 player still sees no ebook, nor its place, for the book.
func TestKosyncNarrationEbook(t *testing.T) {
	t.Parallel()
	n := newNarrationEnv(t)
	n.api.kosync = fakeKosync(n.testEnv, n.lib.ID, cradleBook)
	_, secret := mintReader(t, n.testEnv, n.samTok, "Kobo")
	if code, body := kosyncCall(t, n.testEnv, "PUT", "/kosync/syncs/progress", "sam", auth.ReaderKey(secret),
		kosyncPush(kosyncDoc, kosyncX, 0.3, "KOBO1")); code != http.StatusOK {
		t.Fatalf("push = %d %s", code, body)
	}
	if p := readingPlace(t, n.testEnv, n.samTok, clientNew, n.lib.ID, cradleBook); p == nil || p.Source != "koreader" || p.CFI != kosyncCFI {
		t.Fatalf("a 2.8.0 player's place = %+v", p)
	}
	if p := readingPlace(t, n.testEnv, n.samTok, clientOld, n.lib.ID, cradleBook); p != nil {
		t.Fatalf("a 2.7.1 player sees the place: %+v", p)
	}
	if got := kosyncPull(t, n.testEnv, secret, kosyncDoc); got == nil || got.Progress != kosyncX {
		t.Fatalf("pull = %+v", got)
	}
}

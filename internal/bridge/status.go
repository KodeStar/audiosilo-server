package bridge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/textclean"
)

// OnlineWindow is how recent the last heartbeat must be for the Bridge to count
// as online: the bridge capability, and the console's status. The Bridge beats
// every 30 s.
const OnlineWindow = 2 * time.Minute

// Status is what the Bridge last reported (PUT /bridge/status), as stored.
type Status struct {
	// Version is the Bridge's version.
	Version string `json:"version"`
	// Kinds are the job kinds it implements (KindVerify, ...). The server queues
	// only kinds that are both here and known to it (Kinds).
	Kinds kindList `json:"kinds"`
	// Libraries is the Bridge's mapping of each server library to its own mount,
	// checked on every heartbeat.
	Libraries libraryList `json:"libraries"`
	// Workers are the ASR workers connected to it (Phase 1b).
	Workers workerList `json:"workers"`
	// UIURL is the Bridge's own LAN page, linked from the console.
	UIURL string `json:"ui_url"`
	// Estimates are the Bridge's figures for costing a job before it is queued
	// (GET /admin/bridge/estimate); nil when it sent none.
	Estimates *Estimates `json:"estimates,omitempty"`
	// Setup is the Bridge's onboarding checklist (Phase 2b, setup.go); nil when
	// it sent none (an older Bridge, or one this server's heartbeat reply hasn't
	// told it may: HeartbeatAccepts).
	Setup *Setup `json:"setup,omitempty"`
	// InternetReachable is the Bridge's own outbound connectivity, when known.
	InternetReachable *bool `json:"internet_reachable,omitempty"`
	// ReadalongNarration: its readalong.align jobs can make a read-along from
	// the narration of a book with no ebook (Phase 3d; sent only once this
	// server's heartbeat reply accepts it, AcceptReadalongNarration).
	ReadalongNarration bool `json:"readalong_narration,omitempty"`
	// Flags are the Bridge's optional abilities that need no block of their
	// own (sent only once this server's heartbeat reply accepts them,
	// AcceptFlags): read leniently (flagList), and only the ones this server
	// knows are kept (knownFlags), so a newer Bridge's never refuse a heartbeat.
	Flags flagList `json:"flags,omitempty"`
}

// Estimates are the Bridge's costing figures, one block per job family. A key the
// server doesn't know is ignored (see UnmarshalJSON), so a newer Bridge can send
// more without its heartbeat being refused.
type Estimates struct {
	Sidecars *SidecarsEstimates `json:"sidecars,omitempty"`
}

// SidecarsEstimates are the Bridge's figures for sidecars.generate.
type SidecarsEstimates struct {
	// ASRSecondsPerAudioHour is the ASR wall time per hour of audio (its running
	// average, or a seed before the first book).
	ASRSecondsPerAudioHour float64 `json:"asr_seconds_per_audio_hour"`
	// AgentUSDPerAudioHour and AgentUSDPerEbook are the agent's spend per hour of
	// audio and per ebook book, from history; nil before any.
	AgentUSDPerAudioHour *float64 `json:"agent_usd_per_audio_hour"`
	AgentUSDPerEbook     *float64 `json:"agent_usd_per_ebook"`
	// Samples is how many finished books the figures come from.
	Samples int `json:"samples"`
	// AgentBackend is the agent CLI in use ("" when none); AgentReady that the
	// agent container answers and holds a credential; Subscription that the
	// credential is a subscription login (so the cost is notional).
	AgentBackend string `json:"agent_backend"`
	AgentReady   bool   `json:"agent_ready"`
	Subscription bool   `json:"subscription"`
	// CanContribute: the Bridge can offer a run's results to the community (it
	// holds what contributing needs). Phase 2a's answer: a setup block's
	// can_contribute wins when one was sent (Status.CanContribute).
	CanContribute bool `json:"can_contribute"`
	// MonthlyBudgetUSD is the monthly agent cap (0 = none); MonthSpentUSD what
	// this month has spent.
	MonthlyBudgetUSD float64 `json:"monthly_budget_usd"`
	MonthSpentUSD    float64 `json:"month_spent_usd"`
}

// UnmarshalJSON reads estimates leniently: the heartbeat's decoder refuses
// unknown fields, but the figures are the Bridge's to extend, so a key the server
// doesn't know is ignored here instead, and a block that doesn't decode (a figure
// of the wrong type) is dropped rather than refusing the heartbeat: estimates only
// cost a dialog, while a refused heartbeat takes the Bridge offline. Validate
// still bounds what it keeps.
func (e *Estimates) UnmarshalJSON(b []byte) error {
	type lenient Estimates
	var v lenient
	if err := json.Unmarshal(b, &v); err != nil {
		*e = Estimates{}
		return nil
	}
	*e = Estimates(v)
	return nil
}

// Bounds on the estimates: far above anything real, so a figure past one is a
// Bridge bug, and its block is dropped.
const (
	maxEstimateSeconds = 30 * 24 * 3600 // per audio hour
	maxEstimateUSD     = 1_000_000
	maxEstimateSamples = 1_000_000_000
)

// validate bounds the estimates: a block with a number below 0 or over its bound
// is dropped (the dialog then says there is no estimate), never refused, and the
// backend's name is cleaned to printable bounded text.
func (e *Estimates) validate() {
	if e == nil || e.Sidecars == nil {
		return
	}
	sc := e.Sidecars
	ok := inRange(sc.ASRSecondsPerAudioHour, maxEstimateSeconds) && sc.Samples >= 0 && sc.Samples <= maxEstimateSamples
	for _, v := range []*float64{sc.AgentUSDPerAudioHour, sc.AgentUSDPerEbook, &sc.MonthlyBudgetUSD, &sc.MonthSpentUSD} {
		ok = ok && (v == nil || inRange(*v, maxEstimateUSD))
	}
	if !ok {
		e.Sidecars = nil
		return
	}
	sc.AgentBackend = textclean.Clean(sc.AgentBackend, maxShortText, false)
}

// inRange reports whether v is a number from 0 to max (JSON carries no NaN or
// infinity, but a figure is checked as one anyway).
func inRange(v, max float64) bool { return v >= 0 && v <= max && !math.IsNaN(v) }

// LibraryStatus is one library's mapping as the Bridge checked it.
type LibraryStatus struct {
	LibraryID int64 `json:"library_id"`
	// MountPath is where the Bridge sees the library's root.
	MountPath string `json:"mount_path"`
	// Mapped reports that a known indexed book was found at MountPath with the
	// size the server recorded; Writable that a probe file could be written and
	// removed there. Writing jobs are refused for a library that isn't both.
	Mapped   bool `json:"mapped"`
	Writable bool `json:"writable"`
	// CheckedPath is the book the check used; Error why it failed ("" when it
	// didn't).
	CheckedPath string `json:"checked_path"`
	Error       string `json:"error"`
}

// Worker is one ASR worker the Bridge reports.
type Worker struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Platform string `json:"platform"`
	LastSeen string `json:"last_seen"`
}

// Heartbeat is the stored status with when it arrived.
type Heartbeat struct {
	Status
	At time.Time
	// OutageLifted is the server's own verdict over the Bridge's: a canary
	// poll (CanaryEvery) reached a feed while the Bridge reported its internet
	// down, so its outage no longer pauses the feeds. It holds through the
	// Bridge's later `false` beats, until it reports `true` or a scheduled
	// poll claimed since the lift fails for a network reason (endLiftSQL).
	OutageLifted bool
}

// PausesFeeds reports an outage that pauses the scheduled feed polls and
// episode downloads: the Bridge reports its internet down
// (Status.InternetOffline) and no canary has since reached a feed.
func (h *Heartbeat) PausesFeeds() bool {
	return h != nil && h.InternetOffline() && !h.OutageLifted
}

// Online reports whether the heartbeat is recent enough (OnlineWindow) at now.
func (h *Heartbeat) Online(now time.Time) bool {
	return h != nil && !h.At.IsZero() && now.Sub(h.At) < OnlineWindow && h.At.Sub(now) < OnlineWindow
}

// FeatureContribute is the feature of a Bridge that can file contributions to
// the community metadata database now (it holds a GitHub sign-in:
// CanContribute). The contributions module needs it.
const FeatureContribute = "contribute"

// FeatureCarryoverCommunity is the feature of a Bridge whose generate run
// builds on an earlier book's community recaps when it has no notes of its
// own of that book (Bridge 21c): it sent the heartbeat flag of the same name
// (Flags) and runs sidecars.generate. Without it the console's Generate warns
// that such a book's successor runs as a series opener.
const FeatureCarryoverCommunity = "carryover_community"

// knownFlags are the heartbeat flags this server keeps (Status.Flags).
var knownFlags = []string{FeatureCarryoverCommunity}

// FeatureReadalongNarration is the feature of a Bridge that makes a read-along
// from the narration of a book with no ebook (Status.ReadalongNarration, while
// it runs readalong.align).
const FeatureReadalongNarration = "readalong_narration"

// InternetOffline reports a confirmed outage. An older Bridge or a Bridge
// with no outbound work yet leaves connectivity unknown.
func (st Status) InternetOffline() bool {
	return st.InternetReachable != nil && !*st.InternetReachable
}

// Features are what the Bridge offers that the server knows: the job families
// (the part of each known kind before its dot, "bridge.verify" is "bridge"),
// plus FeatureContribute while CanContribute, FeatureReadalongNarration
// while NarrationReadalong and FeatureCarryoverCommunity while it sent that
// flag and runs sidecars.generate; sorted, once each, and never nil
// (the wire's features is a list, empty for none). The bridge capability
// carries them, and a module's RequiresBridge names one.
func (st Status) Features() []string {
	out := []string{}
	for _, k := range st.Kinds {
		if _, ok := kinds[k]; !ok {
			continue
		}
		family, _, _ := strings.Cut(k, ".")
		if !slices.Contains(out, family) {
			out = append(out, family)
		}
	}
	if st.CanContribute() && !slices.Contains(out, FeatureContribute) {
		out = append(out, FeatureContribute)
	}
	if st.NarrationReadalong() {
		out = append(out, FeatureReadalongNarration)
	}
	if slices.Contains(st.Flags, FeatureCarryoverCommunity) && st.Offers(KindSidecars) {
		out = append(out, FeatureCarryoverCommunity)
	}
	slices.Sort(out)
	return out
}

// CanContribute reports whether the Bridge last said it can file contributions
// to the community metadata database (it holds a GitHub sign-in): its setup
// block's can_contribute when it sent one (Phase 2b), else its
// estimates.sidecars.can_contribute (Phase 2a; a Bridge sends both, so an
// older server still reads the second); false when it sent neither.
func (st Status) CanContribute() bool {
	if st.Setup != nil {
		return st.Setup.CanContribute
	}
	return st.Estimates != nil && st.Estimates.Sidecars != nil && st.Estimates.Sidecars.CanContribute
}

// NarrationReadalong reports whether the Bridge makes a read-along from the
// narration of a book with no ebook: it said so and runs readalong.align.
func (st Status) NarrationReadalong() bool {
	return st.ReadalongNarration && st.Offers(KindReadalong)
}

// Offers reports whether the Bridge implements kind.
func (st Status) Offers(kind string) bool { return slices.Contains(st.Kinds, kind) }

// Library returns the Bridge's mapping of a library, or nil when it sent none.
func (st Status) Library(id int64) *LibraryStatus {
	for i := range st.Libraries {
		if st.Libraries[i].LibraryID == id {
			return &st.Libraries[i]
		}
	}
	return nil
}

// KeepLibraries leaves st only the mappings of libraries the server has
// (known), in a list of their own, and its setup items only those libraries'
// ids: the rest are never read (the console and the jobs ask by a library of
// the server's), so storing them would let a heartbeat fill the stored row,
// and each read of it, with up to maxLibraries mappings, and as many ids a
// setup item, of libraries that don't exist (server#445).
func (st *Status) KeepLibraries(known func(id int64) bool) {
	kept := make([]LibraryStatus, 0, min(len(st.Libraries), 16))
	for _, l := range st.Libraries {
		if known(l.LibraryID) {
			kept = append(kept, l)
		}
	}
	st.Libraries = kept
	st.Setup.keepLibraries(known)
}

// maxListRead is how many elements of a heartbeat's lists are read:
// one more than the longest any is kept at (maxLibraries), so Validate still
// sees a list over its bound.
const maxListRead = maxLibraries + 1

// readList reads the JSON list b into at most maxListRead elements, leaving the
// rest unread: a heartbeat's body is bounded in bytes (MaxStatusBytes), but a
// list of empty objects takes three bytes an element and some twenty times
// that in memory (an empty string or a one-digit id, a few times), so read whole, a body of 2 MiB would be hundreds of
// megabytes of structs to throw away (server#445). strict refuses a key T
// doesn't have, as the heartbeat's own decoder does. b is one JSON value,
// already checked (the decoder that calls an UnmarshalJSON has scanned it).
func readList[T any](b []byte, strict bool) ([]T, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if strict {
		dec.DisallowUnknownFields()
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, nil // null
	}
	if tok != json.Delim('[') {
		return nil, errors.New("bridge: not a list")
	}
	out := []T{}
	for dec.More() && len(out) < maxListRead {
		var v T
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// kindList, libraryList and workerList are a heartbeat's kinds, mappings and
// workers, read bounded (readList). A strict list of objects is also shadowed
// by readStoredStatus, which reads the stored row leniently.
type (
	kindList    []string
	libraryList []LibraryStatus
	workerList  []Worker
)

// flagList is a heartbeat's flags, read leniently: up to maxListRead entries
// read (readList), the strings among them kept, and anything that isn't a list
// read as none, so a malformed one never refuses the heartbeat. Validate keeps
// the known ones.
type flagList []string

func (l *flagList) UnmarshalJSON(b []byte) error {
	*l = nil
	raw, _ := readList[json.RawMessage](b, false) // lenient: a malformed list is no flags
	for _, r := range raw {
		var f string
		if json.Unmarshal(r, &f) == nil {
			*l = append(*l, f)
		}
	}
	return nil
}

func (l *kindList) UnmarshalJSON(b []byte) (err error) {
	*l, err = readList[string](b, true)
	return err
}

func (l *libraryList) UnmarshalJSON(b []byte) (err error) {
	*l, err = readList[LibraryStatus](b, true)
	return err
}

func (l *workerList) UnmarshalJSON(b []byte) (err error) {
	*l, err = readList[Worker](b, true)
	return err
}

// Limits on a heartbeat: its body is the Bridge's, so the server bounds what it
// stores and later shows in the console. A Bridge reports every library the
// server lists, so the libraries' bounds hold a server with thousands
// (server#445): MaxStatusBytes has room for maxLibraries mappings of a few
// hundred bytes each, and a list longer than maxLibraries is cut to it, never
// refused (a refused heartbeat reads as a Bridge offline, and the Bridge sends
// the same list again until it learns the server's from a reply).
const (
	MaxStatusBytes = 2 << 20
	maxKinds       = 64
	maxLibraries   = 4096
	maxWorkers     = 64
	maxShortText   = 128
	maxLongText    = 1024
)

// kindPattern is a job kind: family.name, lower case.
var kindPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}\.[a-z][a-z0-9_]{0,31}$`)

// ErrInvalid wraps every rejection of what the Bridge or an admin sent (a 400).
var ErrInvalid = errors.New("invalid")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// ErrTooLarge marks a heartbeat refused for its size (a list over its bound),
// which is ErrInvalid too: the API answers it with its own code, so the Bridge
// tells it apart from a block this server can't read.
var ErrTooLarge = errors.New("too large")

func tooLarge(what string) error { return fmt.Errorf("%w: %w: %s", ErrInvalid, ErrTooLarge, what) }

// Validate checks a heartbeat before it is stored: kinds are well formed and
// listed once, libraries listed once by a positive id (past maxLibraries the
// rest are left out, server#445), and ui_url, which the
// console renders as a link, is an absolute http(s) URL or empty (anything else
// is refused; more kinds or workers than their bounds are refused as
// ErrTooLarge). An estimate out of its bounds is dropped, and so is a setup
// block that doesn't decode (a setup item it can't keep is left out). Its free text (the version,
// each mapping's paths and error, the workers, the estimates' backend) is
// cleaned to printable bounded text instead (textclean.Clean): it is partly the
// outside world's (a tool's output, a file's name, an OS error), and a refused
// heartbeat leaves the Bridge offline.
func (st *Status) Validate() error {
	st.Version = textclean.Clean(st.Version, maxShortText, false)
	if len(st.Kinds) > maxKinds {
		return tooLarge("too many kinds")
	}
	for i, k := range st.Kinds {
		if !kindPattern.MatchString(k) || slices.Contains(st.Kinds[:i], k) {
			return invalid("kind %q", k)
		}
	}
	if len(st.Libraries) > maxLibraries {
		// A copy, so the heartbeat kept in memory doesn't hold the rest.
		st.Libraries = slices.Clone(st.Libraries[:maxLibraries])
	}
	seen := make(map[int64]bool, len(st.Libraries))
	for i := range st.Libraries {
		l := &st.Libraries[i]
		if l.LibraryID <= 0 || seen[l.LibraryID] {
			return invalid("library %d", l.LibraryID)
		}
		seen[l.LibraryID] = true
		l.MountPath = textclean.Clean(l.MountPath, maxLongText, false)
		l.CheckedPath = textclean.Clean(l.CheckedPath, maxLongText, false)
		l.Error = textclean.Clean(l.Error, maxLongText, false)
	}
	if len(st.Workers) > maxWorkers {
		return tooLarge("too many workers")
	}
	for i := range st.Workers {
		w := &st.Workers[i]
		w.Name, w.Version = textclean.Clean(w.Name, maxShortText, false), textclean.Clean(w.Version, maxShortText, false)
		w.Platform, w.LastSeen = textclean.Clean(w.Platform, maxShortText, false), textclean.Clean(w.LastSeen, maxShortText, false)
	}
	if st.UIURL != "" {
		if err := checkText("ui_url", st.UIURL, maxLongText); err != nil {
			return err
		}
		u, err := url.Parse(st.UIURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			return invalid("ui_url must be an http(s) URL")
		}
	}
	st.Estimates.validate()
	st.Setup = st.Setup.validate()
	st.Flags = slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(st.Flags))),
		func(f string) bool { return !slices.Contains(knownFlags, f) })
	if len(st.Flags) == 0 {
		st.Flags = nil
	}
	if st.Kinds == nil {
		st.Kinds = []string{}
	}
	if st.Libraries == nil {
		st.Libraries = []LibraryStatus{}
	}
	if st.Workers == nil {
		st.Workers = []Worker{}
	}
	return nil
}

// checkText bounds one text field: valid UTF-8, at most max bytes, no control
// characters.
func checkText(name, v string, max int) error {
	if len(v) > max || !utf8.ValidString(v) || strings.ContainsFunc(v, isControl) {
		return invalid("%s", name)
	}
	return nil
}

// isControl is a control character (C0 or DEL), which a checked field refuses
// (checkText; free text is cleaned instead, textclean).
func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

// ErrNotPaired is a call from a Bridge that is no longer the paired one: its
// token was revoked (an unpair, or another Bridge paired) after the request was
// authenticated (a 401).
var ErrNotPaired = errors.New("no bridge is paired")

// OutageNoticeAfter is how long the Bridge reports its internet down before
// the admin is told: a router restarting mid-poll pauses the polls for a beat
// or two, and is no outage worth a notice (nor one that would hold back the
// next, real outage's for catalog.BridgeOutageQuiet). The first canary
// (FirstCanaryAfter) runs before it, so a wrong verdict it lifts sends none.
const OutageNoticeAfter = 10 * time.Minute

// outageMarkerSQL reads the server's outage marker from the stored status:
// since when the Bridge has reported its internet down, whether that outage
// was announced, whether a canary lifted it (liftOutageSQL) and when, and
// when this outage's last canary ended (canaryEndedSQL).
var outageMarkerSQL = `SELECT ` + ParamSQL("status", "$.outage_since") + `,
	COALESCE(` + ParamSQL("status", "$.outage_announced") + ` = 1, 0),
	COALESCE(` + ParamSQL("status", "$.outage_lifted") + ` = 1, 0),
	` + ParamSQL("status", "$.canary_at") + `,
	` + ParamSQL("status", "$.outage_lifted_at") + `
	FROM bridge_status WHERE id = 1`

// saveHeartbeatSQL stores a heartbeat (?1 its time, ?2 its status) on the
// pairing of token (?8, BridgeTokenLiveSQL's one placeholder), with the
// server's outage marker added while an outage is known (?3 its start, ?4
// announced, ?6 its last canary's end or NULL; json_patch leaves out a NULL)
// or lifted (?5, when ?3 is NULL, at ?7 or NULL).
const saveHeartbeatSQL = `UPDATE bridge_status SET heartbeat_at = ?1,
	status = CASE WHEN ?5 THEN json_patch(?2,json_object('outage_lifted',json('true'),'outage_lifted_at',?7))
		WHEN ?3 IS NULL THEN ?2
		ELSE json_patch(?2,json_object('outage_since',?3,'outage_announced',CASE WHEN ?4 THEN 1 END,'canary_at',?6)) END
	WHERE id = 1 AND paired_at IS NOT NULL AND ` + auth.BridgeTokenLiveSQL

// SaveHeartbeat records st (already validated) as the Bridge's status now. token
// is the request's bridge token, which must still be the paired Bridge's: a
// heartbeat that was authenticated before a pairing or an unpair never lands on
// the pairing that replaced it.
func (s *Service) SaveHeartbeat(ctx context.Context, token int64, st Status) error {
	now := s.now()
	gen := s.heartbeatGen() // a concurrent Forget wins when remember refreshes the cache
	// Encode before taking the writer. A heartbeat can carry thousands of mappings.
	body, err := marshalUnescaped(st)
	if err != nil {
		return err
	}
	var deliver func()
	var announced, lifted bool
	err = s.db.WithUserStateTx(ctx, "SaveHeartbeat", func(tx *sql.Tx) error {
		// The outage and its notice are remembered with the pairing, including
		// across a restart or a beat without evidence. Only explicit recovery
		// or a canary that reached a feed (liftOutageSQL) ends the outage and
		// rearms the notice; a lifted outage stays lifted until the Bridge
		// reports `true`, however often it reports `false` meanwhile, or a
		// scheduled poll claimed since the lift (its time kept with it) fails
		// for a network reason (endLiftSQL). The last
		// canary's end belongs to its outage: a new one starts without it.
		var since, canaryAt, liftedAt sql.NullString
		var err error
		announced, lifted = false, false
		offline := st.InternetOffline()
		if st.InternetReachable == nil || offline {
			err = tx.QueryRowContext(ctx, outageMarkerSQL).Scan(&since, &announced, &lifted, &canaryAt, &liftedAt)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if lifted {
			since, announced = sql.NullString{}, false
		} else if offline {
			began, perr := time.Parse(time.RFC3339, since.String)
			if perr != nil || began.After(now) {
				began = now
				since = sql.NullString{String: at(now), Valid: true}
				canaryAt = sql.NullString{}
			}
			if !announced && now.Sub(began) >= OutageNoticeAfter && s.RecordPodcastOutage != nil &&
				st.Offers(KindPodcastPoll) && !s.moduleOff(ModulePodcasts) {
				if deliver, err = s.RecordPodcastOutage(ctx, tx); err != nil {
					return err
				}
				announced = deliver != nil
			}
		}
		// The marker belongs only to the stored row. A pair or unpair clears it.
		var res sql.Result
		res, err = tx.ExecContext(ctx, saveHeartbeatSQL, at(now), string(body), since, announced, lifted, canaryAt, liftedAt, token)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotPaired
		}
		return nil
	})
	if err != nil {
		return err
	}
	stored, _ := time.Parse(time.RFC3339, at(now)) // the stored precision
	s.remember(gen, &Heartbeat{Status: st, At: stored, OutageLifted: lifted})
	if deliver != nil {
		deliver()
	}
	return nil
}

// heartbeatTTL is how long a read heartbeat is reused: well inside the 2-minute
// online window, and how late an unpair or a demoted admin shows on GET /server
// at most (Forget clears it at once for a pairing or an unpair made here).
const heartbeatTTL = 5 * time.Second

// heartbeatGen is the cache's generation now, taken by a save before its write.
func (s *Service) heartbeatGen() uint64 {
	s.hbMu.Lock()
	defer s.hbMu.Unlock()
	return s.hbGen
}

// remember caches h as the heartbeat now (a heartbeat just saved, its write
// begun while the cache was at generation gen). When the cache moved in
// between (an unpair's Forget, another save) it is dropped instead: a beat
// that landed before an unpair must not show the Bridge online after it, and
// the next read asks the database.
func (s *Service) remember(gen uint64, h *Heartbeat) {
	s.hbMu.Lock()
	defer s.hbMu.Unlock()
	if s.hbGen == gen {
		s.hb, s.hbRead = h, s.now()
	} else {
		s.hb, s.hbRead = nil, time.Time{}
	}
	s.hbGen++
}

// keep caches h, read from the database while the cache was at generation gen,
// unless a heartbeat was saved or the cache dropped since: their answer is newer
// than this read's.
func (s *Service) keep(gen uint64, h *Heartbeat) {
	s.hbMu.Lock()
	defer s.hbMu.Unlock()
	if s.hbGen == gen {
		s.hb, s.hbRead = h, s.now()
	}
}

// Forget drops the cached heartbeat (after a pairing, an unpair, a canary
// that lifted an outage, or a scheduled poll's network failure that ended a
// lift).
func (s *Service) Forget() {
	s.hbMu.Lock()
	defer s.hbMu.Unlock()
	s.hbGen++
	s.hb, s.hbRead = nil, time.Time{}
}

// heartbeatRead is a database read of the heartbeat under way, begun while the
// cache was at generation gen: the callers that miss the cache meanwhile wait
// for it (LastHeartbeat) rather than each reading and parsing the row.
type heartbeatRead struct {
	done chan struct{} // closed once the read ended
	gen  uint64
	// h is what it read, when ok (set before done closes); a read that failed
	// (its request ended, the database) answers no one but its own caller.
	h  *Heartbeat
	ok bool
}

// LastHeartbeat returns the paired Bridge's last heartbeat, or nil when no
// Bridge is paired (auth.BridgeLiveSQL: a live bridge token of an enabled
// admin) or none has beaten since it paired. The result is shared: never
// change it. Callers that miss the cache at once share one read of the row
// (GET /server is every client's, and the row can be large); when that read
// fails, each still waiting reads again, one at a time.
func (s *Service) LastHeartbeat(ctx context.Context) (*Heartbeat, error) {
	for {
		s.hbMu.Lock()
		if !s.hbRead.IsZero() && s.now().Sub(s.hbRead) < heartbeatTTL {
			h := s.hb
			s.hbMu.Unlock()
			return h, nil
		}
		// A read begun before a save or a Forget is not this caller's answer:
		// it may have seen the row as it was before.
		if f := s.hbReading; f != nil && f.gen == s.hbGen {
			s.hbMu.Unlock()
			select {
			case <-f.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if f.ok {
				return f.h, nil
			}
			continue
		}
		f := &heartbeatRead{done: make(chan struct{}), gen: s.hbGen}
		s.hbReading = f
		s.hbMu.Unlock()
		return s.leadHeartbeatRead(ctx, f)
	}
}

// leadHeartbeatRead reads the heartbeat for f, the read this caller began, and
// ends f with the outcome for those waiting on it (also when the read panics:
// a waiter then reads for itself).
func (s *Service) leadHeartbeatRead(ctx context.Context, f *heartbeatRead) (h *Heartbeat, err error) {
	defer func() {
		s.hbMu.Lock()
		if s.hbReading == f {
			s.hbReading = nil
		}
		s.hbMu.Unlock()
		close(f.done)
	}()
	read := s.readHeartbeatHook
	if read == nil {
		read = func(ctx context.Context) (*Heartbeat, error) { return readHeartbeat(ctx, s.db) }
	}
	if h, err = read(ctx); err != nil {
		return nil, err
	}
	s.keep(f.gen, h)
	f.h, f.ok = h, true
	return h, nil
}

// readHeartbeat reads the paired Bridge's stored heartbeat through q (the
// database, or a transaction that must see its own snapshot), uncached.
func readHeartbeat(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (*Heartbeat, error) {
	var (
		stamp sql.NullString
		body  string
	)
	err := q.QueryRowContext(ctx,
		`SELECT heartbeat_at, status FROM bridge_status
		  WHERE id = 1 AND paired_at IS NOT NULL AND `+auth.BridgeLiveSQL).Scan(&stamp, &body)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var h *Heartbeat
	if err == nil && stamp.Valid {
		// An unreadable stamp or body is no heartbeat.
		if t, perr := time.Parse(time.RFC3339, stamp.String); perr == nil {
			h = &Heartbeat{At: t}
			if readStoredStatus([]byte(body), h) != nil {
				h = nil
			}
		}
	}
	return h, nil
}

// readStoredStatus reads a stored heartbeat's status into h leniently, with
// the server's outage_lifted marker (Heartbeat.OutageLifted): a key
// it doesn't know is ignored in the lists too, which the wire's decode refuses
// (readList, strict). The row is ours, already bounded when it was saved, and
// one a newer server wrote (before a rollback) can hold a key this one doesn't
// know: read strictly, it would be no heartbeat, and the Bridge would show as
// offline until its next beat.
func readStoredStatus(body []byte, h *Heartbeat) error {
	var stored struct {
		Status
		// The lists of objects, read as plain slices: they shadow Status's
		// strict ones (a list of strings has no key to refuse).
		Libraries []LibraryStatus `json:"libraries"`
		Workers   []Worker        `json:"workers"`
		Lifted    bool            `json:"outage_lifted"`
	}
	if err := json.Unmarshal(body, &stored); err != nil {
		return err
	}
	h.Status, h.OutageLifted = stored.Status, stored.Lifted
	h.Libraries, h.Workers = stored.Libraries, stored.Workers
	return nil
}

// Online returns the last heartbeat when it is recent enough to count the Bridge
// as online, else nil.
func (s *Service) Online(ctx context.Context) (*Heartbeat, error) {
	h, err := s.LastHeartbeat(ctx)
	if err != nil || !h.Online(s.now()) {
		return nil, err
	}
	return h, nil
}

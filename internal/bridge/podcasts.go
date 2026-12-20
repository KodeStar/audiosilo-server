package bridge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/podcast/feed"
	"github.com/kodestar/audiosilo-server/internal/textclean"
)

const (
	KindPodcastSubscribe = "podcast.subscribe"
	KindPodcastPoll      = "podcast.poll"
	KindPodcastFetch     = "podcast.fetch"
	KindPodcastRetain    = "podcast.retain"
	ModulePodcasts       = "podcasts"
	FeaturePodcast       = "podcast"

	// The libraries.kind values a kindSpec.libraryKind names (catalog.KindBooks,
	// catalog.KindPodcasts; bridge never imports catalog).
	libraryBooks    = "books"
	libraryPodcasts = "podcasts"
)

var ErrTooManyRequests = errors.New("too many open subscribe requests")

// ErrPrivacyConflict is a subscribe for a feed URL the same person already has
// an open request for with the other privacy: the open request is never
// adopted across privacy (a private URL is never attached to a public job, a
// public request never rides a private one).
var ErrPrivacyConflict = errors.New("an open follow request for this feed has the other privacy")

// ErrNoNewRequest is an adopt-only subscribe (SubscribeRequest.AdoptOnly: an
// OPML import past its new-request budget) with no open request to adopt.
var ErrNoNewRequest = errors.New("no new subscribe request may be queued")
var ErrNotPodcastLibrary = errors.New("not a podcast library")
var ErrNotBookLibrary = errors.New("not a book library")

// EndedStatesSQL is the states a job ends in, as an SQL list (OpenStatesSQL's
// complement among the states a job stays in).
const EndedStatesSQL = `('done', 'failed', 'cancelled')`

func IsPodcast(kind string) bool {
	return kind == KindPodcastSubscribe || kind == KindPodcastPoll || kind == KindPodcastFetch || kind == KindPodcastRetain
}
func Internal(kind string) bool { return kinds[kind].internal }

// podcastWork reports whether kind is one of a followed show's bound jobs
// (poll, fetch, retain): params naming the show's identity, which an open job
// for a replaced identity must not absorb.
func podcastWork(kind string) bool {
	return kind == KindPodcastPoll || kind == KindPodcastFetch || kind == KindPodcastRetain
}

// Ended reports whether j is in a state it ends in.
func (j *Job) Ended() bool {
	return j.State == StateDone || j.State == StateFailed || j.State == StateCancelled
}

type EpisodeParams struct {
	ShowID    string `json:"show_id"`
	EpisodeID string `json:"episode_id"`
}
type RetainParams struct {
	ShowID string `json:"show_id"`
}

func fetchParams(raw json.RawMessage) (json.RawMessage, error) {
	var p EpisodeParams
	if decodeStrict(raw, &p) != nil || !feed.ValidHex(p.ShowID, 16) || !feed.ValidHex(p.EpisodeID, 16) {
		return nil, invalid("invalid fetch params")
	}
	return json.Marshal(p)
}
func retainParams(raw json.RawMessage) (json.RawMessage, error) {
	var p RetainParams
	if decodeStrict(raw, &p) != nil || !feed.ValidHex(p.ShowID, 16) {
		return nil, invalid("invalid retention params")
	}
	return json.Marshal(p)
}

type SubscribeParams struct {
	ShowID        string `json:"show_id,omitempty"`
	FeedURL       string `json:"feed_url"`
	FeedURLSHA256 string `json:"feed_url_sha256"`
	FeedHost      string `json:"feed_host"`
	Private       bool   `json:"private"`
	ShowPath      string `json:"show_path"`
	// Title is the show's name as the follower's list or directory gave it
	// (textclean.Line, at most MaxSubscribeTitleBytes, any URL in it redacted
	// as a request's feed label is): the request row's label until the show
	// is added. Never for a private feed. Additive: a Bridge reads the params
	// leniently and ignores it.
	Title string `json:"title,omitempty"`
	// Dismissed marks a failed or cancelled request its listener cleared
	// (DismissSubscribe): gone from their list, kept in the console's job
	// history. Only DismissSubscribe sets it, on an ended job; never queued.
	Dismissed bool `json:"dismissed,omitempty"`
}

// MaxSubscribeTitleBytes bounds a subscribe request's Title: the same bound
// as the directory's titles and an OPML outline's (opml.MaxTitleBytes), so a
// title the player showed comes back whole.
const MaxSubscribeTitleBytes = 1000

type PollParams struct {
	ShowID       string `json:"show_id,omitempty"`
	ETag         string `json:"etag,omitempty"`
	LastModified string `json:"last_modified,omitempty"`
	// Scheduled marks the scheduler's poll (server#403): only its failures
	// count toward the admin's failing-feed notice, never a follower's Check
	// now. Additive: a Bridge reads the params leniently and ignores it.
	Scheduled bool `json:"scheduled,omitempty"`
	// Canary marks the one scheduled poll the scheduler lets through while
	// the Bridge reports its internet down (CanaryDue): one that reaches its
	// feed lifts the outage (liftOutageSQL). Only with Scheduled. Additive, as
	// Scheduled is.
	Canary bool `json:"canary,omitempty"`
	// FailedOffline is set by the server only when the job ends. A later fold
	// uses the connectivity at failure, even if a new heartbeat has arrived.
	FailedOffline bool `json:"failed_offline,omitempty"`
}

// PodcastOutcome is a podcast job's result (plan 2.9), as the fold and a
// listener's request both read it.
type PodcastOutcome struct {
	ShowPath          string `json:"show_path"`
	ShowID            string `json:"show_id"`
	Status            int    `json:"status"`
	ETag              string `json:"etag"`
	LastModified      string `json:"last_modified"`
	NextPollSeconds   int    `json:"next_poll_seconds"`
	Code              string `json:"code"`
	Message           string `json:"message"`
	RetryAfterSeconds *int   `json:"retry_after_seconds"`
	// NewEpisodes is how many episodes a successful poll added to the show's
	// feed.json (Bridge v0.3.0+); nil when the result has none.
	NewEpisodes *int `json:"new_episodes"`
}

// cancelledFailureCodes are the failure codes that are an answer from the feed
// (or the episode's host) itself: what it sent, its address as written or as
// resolved (unsentFailures), what its body held. Only these count for a
// cancelled podcast job (PodcastFailed): a cancel never causes them. Every
// other code (network, timeout, tls, dns, bridge_lost, the Bridge's or the
// library's own) may be the stop itself: a Bridge reads the job's ended
// context as a timeout, and a v0.6.0 Bridge as network (BR-CANCEL-RACE). An
// http_NNN code (HTTPStatus) is one too.
var cancelledFailureCodes = []string{"gone", "redirect_loop", "invalid_feed_url", "blocked_address", "not_a_feed", "not_a_podcast", "too_large", "episode_not_found", "enclosure_missing", "invalid_audio", "unsupported_encoding"}

// countsWhenCancelled reports whether code is one of cancelledFailureCodes or
// an HTTP status. Unlike FeedAnswered it is an allow-list: a code it doesn't
// know (a newer Bridge's) never counts after a cancel.
func countsWhenCancelled(code string) bool {
	_, status := HTTPStatus(code)
	return status || slices.Contains(cancelledFailureCodes, code)
}

// PodcastFailed reports whether j, an ended podcast job, failed: stored
// failed, or stored cancelled with the feed's answer as its result. A failure
// reported once the job was asked to stop is stored cancelled with the
// Bridge's result (UpdateHeld), and still says what the feed or the episode
// answered (gone, a Retry-After): the folds, the fetch cooldown and
// RecentSubscribeFailure count it. A cancel alone names no code, or one that
// isn't the feed's answer (countsWhenCancelled), which is never counted.
func PodcastFailed(j Job) bool {
	switch j.State {
	case StateFailed:
		return true
	case StateCancelled:
		return countsWhenCancelled(failureCode(j, nil))
	}
	return false
}

// PodcastOutcomeOf decodes j's result. A failed job's code defaults to
// bridge_lost (a lease that ran out with no result) and its message to the
// job's error.
func PodcastOutcomeOf(j Job) (PodcastOutcome, error) {
	var o PodcastOutcome
	err := json.Unmarshal(j.Result, &o)
	if j.State == StateFailed {
		if o.Code == "" {
			o.Code = "bridge_lost"
		}
		if o.Message == "" {
			o.Message = j.Error
		}
	}
	return o, err
}

func subscribeParams(raw json.RawMessage) (json.RawMessage, error) {
	var p SubscribeParams
	if decodeStrict(raw, &p) != nil || !feed.ValidHex(p.FeedURLSHA256, 64) || p.FeedHost == "" || len(p.FeedHost) > feed.MaxHostLen || p.ShowPath != "" && !feed.ShowPath(p.ShowPath) ||
		p.Title != textclean.Line(p.Title, MaxSubscribeTitleBytes) || p.Private && p.Title != "" || p.Dismissed {
		return nil, invalid("invalid subscribe params")
	}
	if p.Private {
		if p.FeedURL != "" {
			return nil, invalid("private URL must not be stored")
		}
	} else {
		norm, err := feed.NormalizeFeedURL(p.FeedURL)
		if err != nil || norm != p.FeedURL || feed.IsPrivateFeedURL(norm) || feed.FeedURLHash(norm) != p.FeedURLSHA256 {
			return nil, invalid("invalid public URL")
		}
	}
	return json.Marshal(p)
}

// MaxPollValidator caps each of a podcast.poll's conditional-GET validators.
const MaxPollValidator = 512

func pollParams(raw json.RawMessage) (json.RawMessage, error) {
	var p PollParams
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if decodeStrict(raw, &p) != nil || p.FailedOffline || p.Canary && !p.Scheduled || p.ShowID != "" && !feed.ValidHex(p.ShowID, 16) || len(p.ETag) > MaxPollValidator || len(p.LastModified) > MaxPollValidator {
		return nil, invalid("invalid poll params")
	}
	return json.Marshal(p)
}

// outagePausesSQL holds while the stored heartbeat reports the Bridge's
// internet down and no canary lifted that outage (Heartbeat.PausesFeeds).
var outagePausesSQL = `COALESCE(` + ParamSQL("status", "$.internet_reachable") + ` = 0 AND ` + ParamSQL("status", "$.outage_lifted") + ` IS NOT 1, 0)`

// internetOfflineSQL reads the paired Bridge's heartbeat stamp and whether
// it reports an outage that a poll claimed at ?1 ran in, without its
// mappings: one that pauses the feeds (outagePausesSQL), or a lifted one the
// poll was claimed before the lift of (outage_lifted_at, liftOutageSQL). A
// lift from before the field counts as before the claim.
var internetOfflineSQL = `SELECT heartbeat_at, COALESCE(` + ParamSQL("status", "$.internet_reachable") + ` = 0
	AND (` + ParamSQL("status", "$.outage_lifted") + ` IS NOT 1 OR ` + ParamSQL("status", "$.outage_lifted_at") + ` > ?1), 0)
	FROM bridge_status WHERE id = 1 AND paired_at IS NOT NULL AND ` + auth.BridgeLiveSQL

// FirstCanaryAfter is how long the Bridge reports its internet down before
// the scheduler lets the first canary poll through (CanaryDue). It is shorter
// than OutageNoticeAfter, so a canary that reaches its feed lifts a wrong
// verdict (the Bridge's probe hosts blocked, the feeds not) before the admin
// is told the Bridge cannot reach the internet.
const FirstCanaryAfter = 5 * time.Minute

// CanaryEvery is how often, at most, the scheduler lets one scheduled poll
// through while the Bridge reports its internet down (CanaryDue): each waits
// this long after the outage's last one ended. The Bridge's verdict can be
// wrong (its probe hosts blocked, the feeds not), and only a beat saying
// `true` would otherwise lift it.
const CanaryEvery = 15 * time.Minute

// canaryDueSQL holds while the stored heartbeat reports an outage no canary
// lifted that began by ?1 (FirstCanaryAfter ago), whose last canary ended
// (canary_at, canaryEndedSQL) by ?2 (CanaryEvery ago) if it had one, and no
// canary poll is open. The spacing reads the outage's marker, as a later poll
// of the canary's show prunes its row (prunePolls), and the rows of this
// outage's canaries (queued since it began, never an earlier outage's) for
// the endings that never reach endPodcastPoll: an admin's cancel, a lapsed
// lease, an unsent or unfillable claim, a move (MoveJobs).
var canaryDueSQL = `SELECT EXISTS(SELECT 1 FROM bridge_status WHERE id = 1 AND ` + outagePausesSQL + `
	AND ` + ParamSQL("status", "$.outage_since") + ` <= ?1
	AND COALESCE(` + ParamSQL("status", "$.canary_at") + ` <= ?2, 1)
	AND NOT EXISTS(SELECT 1 FROM bridge_jobs WHERE kind = '` + KindPodcastPoll + `' AND ` + ParamSQL("params", "$.canary") + ` = 1
		AND (state IN ` + OpenStatesSQL + ` OR COALESCE(finished_at, created_at) > ?2
			AND created_at >= ` + ParamSQL("bridge_status.status", "$.outage_since") + `)))`

// CanaryDue reports whether the scheduler may queue a canary poll now: the
// Bridge has reported its internet down for FirstCanaryAfter, no canary is
// open, and none of this outage's ended within CanaryEvery.
func (s *Service) CanaryDue(ctx context.Context) (bool, error) {
	var due bool
	now := s.now()
	err := s.db.QueryRowContext(ctx, canaryDueSQL, at(now.Add(-FirstCanaryAfter)), at(now.Add(-CanaryEvery))).Scan(&due)
	return due, err
}

// offlineRowSQL opens the WHERE of an update of the stored heartbeat while it
// reports the Bridge's internet down; the caller's condition on the status
// follows, then `END, 0)`.
const offlineRowSQL = `WHERE id = 1 AND COALESCE(CASE WHEN json_valid(status) THEN json_extract(status,'$.internet_reachable') = 0
		AND `

// outageBegunBySQL holds while the stored heartbeat reports an outage that
// had begun by ?1 (a canary's claim).
const outageBegunBySQL = offlineRowSQL + `json_extract(status,'$.outage_since') <= ?1 END, 0)`

// canaryEndedSQL records when a canary that didn't reach its feed ended (?2)
// on the outage it was claimed in (?1), for canaryDueSQL's spacing. A canary
// claimed before this outage began leaves the marker be.
const canaryEndedSQL = `UPDATE bridge_status SET status = json_set(status,'$.canary_at',?2) ` + outageBegunBySQL

// liftOutageSQL ends the outage the stored heartbeat reports, as a beat
// saying `true` would (the notice rearmed), and marks it lifted at ?2, so the
// Bridge's next `false` beats neither pause the feeds nor start another. Only
// an outage that had begun when the canary was claimed (?1): one claimed
// before it (in an earlier outage, its feed reached before this one began,
// the job still writing) proves nothing about it.
const liftOutageSQL = `UPDATE bridge_status
	SET status = json_set(json_remove(status,'$.outage_since','$.outage_announced','$.canary_at'),'$.outage_lifted',json('true'),'$.outage_lifted_at',?2) ` + outageBegunBySQL

// endLiftSQL ends a lift (liftOutageSQL) while the Bridge still reports its
// internet down: a new outage begins now (?1), its first canary
// FirstCanaryAfter on and its notice OutageNoticeAfter on, as after a
// `false` beat. A Bridge whose feed dials don't count as reachability (a
// proxy) would otherwise keep a lift through a real later outage, and every
// failure in it would be charged to its feed. Only on a heartbeat still
// recent (after ?2, OnlineWindow ago): an older one's `false` is no outage
// markOfflinePoll keeps the failure with, and the lift stays. Only for a poll
// claimed (?3) since the lift: one claimed before it ran in the outage the
// canary lifted, and markOfflinePoll keeps it with that outage.
const endLiftSQL = `UPDATE bridge_status
	SET status = json_set(json_remove(status,'$.outage_lifted','$.outage_lifted_at'),'$.outage_since',?1)
	` + offlineRowSQL + `json_extract(status,'$.outage_lifted') = 1
		AND COALESCE(json_extract(status,'$.outage_lifted_at') <= ?3, 1) END, 0) AND heartbeat_at > ?2`

// endPodcastPoll applies the server's rules to job, a podcast.poll ending in
// state with result, in tx: a network failure during an outage is marked so
// the fold charges the feed nothing (markOfflinePoll), as is any failure of a
// canary's that didn't come from its feed (an address refused before any
// connection, as a resolver answering every name with the router's own
// address while the line is down makes it, or the Bridge's own fault): a
// canary runs only in an outage, and as a scheduled poll its failure would
// otherwise count toward the failing-feed notice. A canary that reached its
// feed (a success, or a failure the feed answered, FeedAnswered, neither of
// which a dead internet can give) lifts the outage; any other ending of one
// is the outage's last canary (canaryEndedSQL). A scheduled poll's network
// failure while a lifted Bridge still reports `false` ends the lift
// (endLiftSQL); the polls failing after it are marked, as is one claimed
// before the lift. It reports whether it
// changed the outage (lifted one, or ended a lift).
func (s *Service) endPodcastPoll(ctx context.Context, tx *sql.Tx, job Job, state string, result json.RawMessage) (bool, error) {
	if state != StateDone && state != StateFailed && state != StateCancelled {
		return false, nil
	}
	var p PollParams
	canary := json.Unmarshal(job.Params, &p) == nil && p.Canary
	reached := state == StateDone
	if state == StateFailed {
		if result != nil {
			job.Result = result
		}
		job.State = state
		o, _ := PodcastOutcomeOf(job)
		reached = FeedAnswered(o.Code)
		if !reached && !canary && NetworkFailure(o.Code) {
			if p.Scheduled {
				now := s.now()
				// The failure that ends a lift is left to the fold, which
				// judges it by the other feeds (catalog.bridgeReachedFeeds):
				// marked offline, a dead feed would stay due, end every
				// lift the next canary brings and never be charged.
				if ended, err := execChanged(ctx, tx, endLiftSQL, at(now), at(now.Add(-OnlineWindow)), job.ClaimedAt); err != nil || ended {
					return ended, err
				}
			}
			return false, s.markOfflinePoll(ctx, tx, job)
		}
	}
	switch {
	case !canary:
		return false, nil
	case reached:
		return execChanged(ctx, tx, liftOutageSQL, job.ClaimedAt, at(s.now()))
	}
	if _, err := tx.ExecContext(ctx, canaryEndedSQL, job.ClaimedAt, at(s.now())); err != nil || state != StateFailed {
		return false, err
	}
	return false, s.markOfflinePoll(ctx, tx, job)
}

// execChanged runs q in tx and reports whether it changed a row.
func execChanged(ctx context.Context, tx *sql.Tx, q string, args ...any) (bool, error) {
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// markOfflinePoll keeps an outage with the failure it explains (job,
// failing; endPodcastPoll): the stored params belong to the server, and the
// Bridge's original result stays available for diagnosis.
func (s *Service) markOfflinePoll(ctx context.Context, tx *sql.Tx, job Job) error {
	// Only the stamp and the one field: a heartbeat can carry thousands of mappings.
	var stamp sql.NullString
	var offline bool
	err := tx.QueryRowContext(ctx, internetOfflineSQL, job.ClaimedAt).Scan(&stamp, &offline)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !offline {
		return nil
	}
	if err != nil {
		return err
	}
	at, perr := time.Parse(time.RFC3339, stamp.String)
	if perr != nil || !(&Heartbeat{At: at}).Online(s.now()) {
		return nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE bridge_jobs SET params=json_set(params,'$.failed_offline',json('true'))
		WHERE id=? AND json_valid(params)`, job.ID)
	return err
}

// subscribePrivate is a subscribe's params' privacy flag.
func subscribePrivate(raw json.RawMessage) bool {
	var p SubscribeParams
	_ = json.Unmarshal(raw, &p)
	return p.Private
}

func subscribeSuffix(j NewJob) string {
	var p SubscribeParams
	_ = json.Unmarshal(j.Params, &p)
	return subscribeIdentity(p.FeedURLSHA256, j.RequestedBy)
}

// subscribeIdentity is a subscribe's dedupe key suffix: its feed hash and requester.
func subscribeIdentity(feedHash string, user int64) string {
	return "|" + feedHash + "|" + fmt.Sprint(user)
}

// SubscribeRequest is one podcast.subscribe to queue or adopt.
type SubscribeRequest struct {
	LibraryID int64
	User      int64
	FeedURL   string // normalized (feed.NormalizeFeedURL)
	Private   bool
	ShowPath  string // a known show this repairs, "" for a new one
	// Title labels a new request (SubscribeParams.Title): cleaned and its URLs
	// redacted here, and dropped for a private feed. An adopted request keeps
	// its own.
	Title string
	// AdoptOnly answers the open request for this feed and user (created
	// false), or ErrNoNewRequest: nothing new is queued.
	AdoptOnly bool
}

// EnqueueSubscribe is Subscribe for a request that may queue a new job.
func (s *Service) EnqueueSubscribe(ctx context.Context, lib, user int64, norm string, private bool, show string) (*Job, bool, error) {
	return s.Subscribe(ctx, SubscribeRequest{LibraryID: lib, User: user, FeedURL: norm, Private: private, ShowPath: show})
}

// Subscribe transfers a private URL only into volatile per-job memory. The
// same lock covers its claim, so a freshly queued job cannot expire between the
// commit and the memory write. It remains available for lease retries. The
// open request for the same feed and user is adopted only with the same
// privacy (ErrPrivacyConflict otherwise), checked in the dedupe transaction.
func (s *Service) Subscribe(ctx context.Context, r SubscribeRequest) (*Job, bool, error) {
	lib, user, norm, private, show := r.LibraryID, r.User, r.FeedURL, r.Private, r.ShowPath
	u, err := url.Parse(norm)
	if err != nil {
		return nil, false, feed.ErrInvalidFeedURL
	}
	p := SubscribeParams{FeedURL: norm, FeedURLSHA256: feed.FeedURLHash(norm), FeedHost: u.Hostname(), Private: private, ShowPath: show}
	if !private {
		// A list that names a show by its address (an outline whose text is
		// the feed URL) labels it as the request's feed is: redacted.
		p.Title = textclean.Line(redactPodcastText(r.Title), MaxSubscribeTitleBytes)
	}
	if show != "" {
		// A show pruned since the caller found it has no identity left to bind:
		// the repair proceeds like a new subscription instead of failing.
		err := s.db.QueryRowContext(ctx, `SELECT show_id FROM podcast_shows WHERE library_id=? AND show_path=?`, lib, show).Scan(&p.ShowID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, false, err
		}
	}
	if private {
		p.FeedURL = ""
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, false, err
	}
	nj := NewJob{Kind: KindPodcastSubscribe, LibraryID: &lib, Params: raw, RequestedBy: user, Priority: PriorityListener, feedRedacted: feed.RedactURL(norm), adoptOnly: r.AdoptOnly}
	// Enqueue's own checks, made once here (enqueueChecked below), before an
	// adopt-only request looks for its open one: a row that could never be
	// queued says why (ErrInvalid, ErrNotPodcastLibrary) rather than
	// ErrNoNewRequest (server#219).
	if err := s.checkNewJob(ctx, &nj); err != nil {
		return nil, false, err
	}
	if r.AdoptOnly {
		// An OPML row past the upload's new requests only adopts an open one:
		// with none open it is refused at once, without the lock or Enqueue's
		// writer transaction (server#219). One opened since this read is
		// adopted by the next upload.
		open, err := openJob(ctx, s.db, jobKey(nj))
		if err != nil {
			return nil, false, err
		}
		if open == nil {
			return nil, false, ErrNoNewRequest
		}
	}
	var j *Job
	var created bool
	err = s.withSecretFlow(ctx, func(ended *expiry) error {
		var err error
		j, created, *ended, err = s.enqueueChecked(ctx, nj)
		if err == nil && private {
			if s.beforeSecretHeld != nil {
				s.beforeSecretHeld(j)
			}
			s.secretMu.Lock()
			s.privateURLs[j.ID] = norm
			s.secretMu.Unlock()
			s.dropIfEnded(ctx, j.ID)
		}
		return err
	})
	return j, created, err
}

// withSecretFlow runs fn holding secretFlowMu, then, with it let go, settles what
// fn's committed transactions ended (which it adds to ended), whatever fn itself
// came to: they have committed, and a job's end is reported once. Each end's fold
// has a budget of its own (foldContext), which a claim or a follow must not wait
// behind. Reporting late loses nothing: the jobs have ended, so none can be
// adopted or claimed meanwhile, and reportEnded drops a private URL whenever it
// runs (Subscribe's dropIfEnded covers one stored in between).
func (s *Service) withSecretFlow(ctx context.Context, fn func(ended *expiry) error) error {
	var ended expiry
	defer func() { s.settle(ctx, ended) }() // deferred first, so run after the unlock
	s.secretFlowMu.Lock()
	defer s.secretFlowMu.Unlock()
	return fn(&ended)
}

// endRequests is one transaction of withSecretFlow that ends follow requests:
// end's, reported once it has committed.
func (s *Service) endRequests(ctx context.Context, label string, end func(*sql.Tx) ([]transition, error)) error {
	return s.withSecretFlow(ctx, func(ended *expiry) error {
		var failed []transition
		err := s.db.WithTx(ctx, label, func(tx *sql.Tx) error {
			var err error
			failed, err = end(tx)
			return err
		})
		if err == nil {
			ended.failed = failed
		}
		return err
	})
}

// dropIfEnded lets go of the private URL just stored for job id when the job has
// already ended. reportEnded drops a job's URL once its end has committed, but
// an end that committed after Enqueue and before the URL was stored found
// nothing to drop (server#200): this read, after the store, sees that end, and
// any end it doesn't see is still to be reported, after the store. Without the
// read the URL waits for PruneSecrets.
func (s *Service) dropIfEnded(ctx context.Context, id int64) {
	var open bool
	err := s.db.QueryRowContext(context.WithoutCancel(ctx),
		`SELECT EXISTS(SELECT 1 FROM bridge_jobs WHERE id=? AND state IN `+OpenStatesSQL+`)`, id).Scan(&open)
	if err == nil && !open {
		s.secretMu.Lock()
		delete(s.privateURLs, id)
		s.secretMu.Unlock()
	}
}

// notFeedFailures are the podcast job failure codes (a subscribe's or a
// poll's) that say nothing about the feed: the Bridge or the library failed
// (bridge_lost: the lease ran out on every attempt) or a private request lost
// its URL. Every other code (the
// feed's answer, its address, the network) is the feed's failure.
var notFeedFailures = []string{"request_expired", "bridge_lost", "library_not_writable", "not_podcast_library", "write_failed", "feed_secret_missing", "identity_changed"}

// FeedFailure reports whether a failed podcast job's code is the feed's own
// failure (its answer, its address, the network), not one of notFeedFailures
// (the Bridge, the library or a lost private URL): the admin's failing-feed
// notification counts only these (catalog.FoldPodcastJob).
func FeedFailure(code string) bool {
	return code != "" && !slices.Contains(notFeedFailures, code)
}

// networkFailures are the feed failure codes the Bridge raises when it could not
// reach the feed at all (its netguard: the host unresolved, no connection, no
// answer in time, a secure connection it could not verify), what every show
// fails with at once while the Bridge's own internet is down.
var networkFailures = []string{"dns", "network", "timeout", "tls"}

// NetworkFailuresSQL is networkFailures as an SQL list.
const NetworkFailuresSQL = `('dns', 'network', 'timeout', 'tls')`

// NetworkFailure reports whether a feed failure's code is network-class (one of
// networkFailures), which the admin's failing-feed notification needs twice as
// many of in a row (catalog.feedRun), so an outage at the Bridge doesn't
// announce every followed show.
func NetworkFailure(code string) bool {
	return slices.Contains(networkFailures, code)
}

// unsentFailures are the feed failure codes the Bridge raises before it
// connects to anything: the address refused as written, or as resolved.
var unsentFailures = []string{"invalid_feed_url", "blocked_address"}

// FeedAnswered reports whether a failed podcast job's code says the Bridge
// reached the feed: the feed's own failure (FeedFailure), not network-class
// and not refused before any connection (unsentFailures). An HTTP error, a
// redirect loop or a body that is no feed all came from the feed's host, so
// the Bridge's internet was up (catalog.FoldPodcastJob's outage check).
func FeedAnswered(code string) bool {
	return FeedFailure(code) && !NetworkFailure(code) && !slices.Contains(unsentFailures, code)
}

// RecentSubscribeFailure is user's last podcast.subscribe for norm in lib when
// it failed (PodcastFailed) within the last `within` (the Service's clock), else nil: an OPML
// import passes such a feed over instead of queueing it again. A failure that
// isn't the feed's (notFeedFailures) never counts.
func (s *Service) RecentSubscribeFailure(ctx context.Context, lib, user int64, norm string, within time.Duration) (*Job, error) {
	if err := s.expireDue(ctx); err != nil {
		return nil, err
	}
	key := DedupeKey(KindPodcastSubscribe, &lib, nil) + subscribeIdentity(feed.FeedURLHash(norm), user)
	// The newest request for the feed that ended inside the window (the window
	// bounds the read, the person's whole history doesn't), of those the
	// listener has not cleared (DismissSubscribe)...
	j, err := scanJob(s.db.QueryRowContext(ctx, `SELECT `+jobColumns+jobFrom+` WHERE j.kind='`+KindPodcastSubscribe+`' AND j.finished_at>=? AND j.dedupe_key=? AND NOT `+subscribeDismissedSQL+` ORDER BY j.id DESC LIMIT 1`, at(s.now().Add(-within)), key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !PodcastFailed(*j) {
		return nil, nil
	}
	if o, _ := PodcastOutcomeOf(*j); !FeedFailure(o.Code) {
		return nil, nil
	}
	// ...counts only while it is still the last request for it.
	var newer bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bridge_jobs j WHERE j.kind='`+KindPodcastSubscribe+`' AND j.requested_by=? AND j.id>? AND j.dedupe_key=? AND NOT `+subscribeDismissedSQL+`)`, user, j.ID, key).Scan(&newer); err != nil || newer {
		return nil, err
	}
	r := RedactedJob(*j)
	return &r, nil
}

// PruneSecrets keeps a private feed URL only while its podcast.subscribe is
// open, so a credential never outlives its request in memory: a deleted
// library's jobs go with it (cascaded), and a request that ended while
// Subscribe was adopting it lets go too. Once called it runs to the end (the
// delete it follows has committed). The same lock as Subscribe's, so a request
// being queued is never mistaken for a gone one.
func (s *Service) PruneSecrets(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx)
	s.secretFlowMu.Lock()
	defer s.secretFlowMu.Unlock()
	s.secretMu.Lock()
	held := len(s.privateURLs)
	s.secretMu.Unlock()
	if held == 0 {
		return nil
	}
	open, err := queryIDs(ctx, s.db, `SELECT id FROM bridge_jobs WHERE kind=? AND state IN `+OpenStatesSQL, KindPodcastSubscribe)
	if err != nil {
		return err
	}
	s.secretMu.Lock()
	maps.DeleteFunc(s.privateURLs, func(id int64, _ string) bool { return !slices.Contains(open, id) })
	s.secretMu.Unlock()
	return nil
}

// ExpirePrivateRequests also runs before claims. It never hands out a private
// subscription whose credential was lost during a server restart.
func (s *Service) ExpirePrivateRequests(ctx context.Context) error {
	return s.endRequests(ctx, "bridge.expirePrivate", func(tx *sql.Tx) ([]transition, error) {
		return s.expirePrivateTx(ctx, tx, s.ts())
	})
}

// expirePrivateTx follows lease expiry in the claim transaction too: a lease
// requeued after a restart must fail before nextQueued can hand it out.
func (s *Service) expirePrivateTx(ctx context.Context, tx *sql.Tx, now string) ([]transition, error) {
	queued, err := s.lostPrivateRequests(ctx, tx)
	if err != nil {
		return nil, err
	}
	return expireRequestsTx(ctx, tx, queued, now, "The follow request expired. Follow the feed again.")
}

// expireRequestsTx fails the queued follow requests ids (code request_expired, which
// the player reads as "follow again") with message, and returns them as ended.
func expireRequestsTx(ctx context.Context, tx *sql.Tx, ids []int64, now, message string) ([]transition, error) {
	result, err := json.Marshal(FetchError{Code: "request_expired", Message: message})
	if err != nil {
		return nil, err
	}
	ended := make([]transition, 0, len(ids))
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE bridge_jobs SET state='failed',error=?1,result=?2,finished_at=?3,updated_at=?3 WHERE id=?4`, message, string(result), now, id); err != nil {
			return nil, err
		}
		got, err := getJob(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		ended = append(ended, transition{job: got, from: StateQueued})
	}
	return ended, nil
}

// offlineSubscribesSQL is the queued follow requests, with literals so the
// partial idx_bridge_jobs_queue (state = 'queued') serves it.
const offlineSubscribesSQL = `FROM bridge_jobs WHERE state='queued' AND kind='` + KindPodcastSubscribe + `'`

// offlineRequestMessage is a follow request expireOfflineSubscribes failed.
const offlineRequestMessage = "The Bridge went offline before it took up the follow request. Follow the feed again."

// expireOfflineSubscribes fails the queued follow requests while no online
// Bridge runs podcast.subscribe (its heartbeat lapsed, it was unpaired, or it
// stopped offering the kind), so a request never waits on a Bridge that left:
// an OPML import's next wave then answers its rows unavailable instead of
// waiting on them (server#179). The silence must have lasted OnlineWindow since
// a sweep first saw it (offlineLasted), so a server restart, a host waking from
// sleep or a wall clock that jumped fails none before the Bridge's next beat.
// Run by the player's poll of its requests (SubscribeRequests) and the
// scheduler's sweep (EndedPodcasts).
func (s *Service) expireOfflineSubscribes(ctx context.Context) error {
	offline := func(h *Heartbeat) bool { return !h.Online(s.now()) || !h.Offers(KindPodcastSubscribe) }
	h, err := s.LastHeartbeat(ctx)
	if err != nil || !s.offlineLasted(offline(h)) {
		return err
	}
	// The reader pool first (idx_bridge_jobs_queue): the writer only when
	// there is a request to fail.
	var queued bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 `+offlineSubscribesSQL+`)`).Scan(&queued); err != nil || !queued {
		return err
	}
	return s.endRequests(ctx, "bridge.expireOffline", func(tx *sql.Tx) ([]transition, error) {
		// The heartbeat again, in the transaction: one saved since the cached
		// read keeps every request.
		h, err := readHeartbeat(ctx, tx)
		if err != nil || !offline(h) {
			return nil, err
		}
		ids, err := queryIDs(ctx, tx, `SELECT id `+offlineSubscribesSQL)
		if err != nil {
			return nil, err
		}
		return expireRequestsTx(ctx, tx, ids, s.ts(), offlineRequestMessage)
	})
}

// offlineLasted records one sighting of the Bridge (offline or not) and reports
// whether it has been offline at every sighting for OnlineWindow, counted on the
// Service's clock from the first.
func (s *Service) offlineLasted(offline bool) bool {
	s.offlineMu.Lock()
	defer s.offlineMu.Unlock()
	if !offline {
		s.offlineSince = time.Time{}
		return false
	}
	now := s.now()
	if s.offlineSince.IsZero() {
		s.offlineSince = now
	}
	return now.Sub(s.offlineSince) >= OnlineWindow
}

// lostPrivateRequests is the queued private subscriptions whose feed URL this
// server doesn't hold (it restarted since they were asked for), or whose
// requester's account was deleted since (requested_by is set NULL: a private
// feed is that person's credential, never followed for nobody), read through q.
// One whose params can't be read is passed by (ParamSQL): its claim ends it (claimPriority), where a
// malformed row here would fail every claim.
func (s *Service) lostPrivateRequests(ctx context.Context, q rowsQuerier) ([]int64, error) {
	type request struct {
		id       int64
		orphaned bool
	}
	rows, err := q.QueryContext(ctx, `SELECT id, requested_by IS NULL FROM bridge_jobs WHERE kind=? AND state=? AND `+ParamSQL("params", "$.private")+`=1`, KindPodcastSubscribe, StateQueued)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var queued []request
	for rows.Next() {
		var r request
		if err := rows.Scan(&r.id, &r.orphaned); err != nil {
			return nil, err
		}
		queued = append(queued, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.secretMu.Lock()
	defer s.secretMu.Unlock()
	var lost []int64
	for _, r := range queued {
		if r.orphaned || s.privateURLs[r.id] == "" {
			lost = append(lost, r.id)
		}
	}
	return lost, nil
}

func queryIDs(ctx context.Context, db rowsQuerier, q string, args ...any) ([]int64, error) {
	return queryColumn[int64](ctx, db, q, args...)
}

// queryColumn reads a query's one column.
func queryColumn[T any](ctx context.Context, db rowsQuerier, q string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var v T
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Service) reportEnded(ctx context.Context, j *Job, from string) {
	if from == j.State || !j.Ended() {
		return
	}
	s.secretMu.Lock()
	delete(s.privateURLs, j.ID)
	s.secretMu.Unlock()
	s.forgetPark(j.ID)
	if IsPodcast(j.Kind) {
		// Only podcast outcomes are folded; other kinds needn't wake the scheduler.
		s.ended.fire()
	}
	if s.OnEnded != nil {
		fold, cancel := foldContext(ctx)
		defer cancel()
		s.OnEnded(fold, *j)
	}
}

// Ended is a wakeup for background folding, independent of notification policy.
func (s *Service) Ended() <-chan struct{} { return s.ended.wait() }

// podcastURLs runs a URL to the next space, whatever it holds: a quote or angle
// bracket inside a private URL mustn't end the match and leave the rest behind.
var podcastURLs = regexp.MustCompile(`(?i)https?://\S+`)

func redactPodcastText(s string) string { return podcastURLs.ReplaceAllStringFunc(s, feed.RedactURL) }
func redactPodcastJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return json.RawMessage(`{}`)
	}
	var walk func(any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case string:
			return redactPodcastText(x)
		case []any:
			for i := range x {
				x[i] = walk(x[i])
			}
		case map[string]any:
			clean := make(map[string]any, len(x))
			for k, v := range x {
				clean[redactPodcastText(k)] = walk(v)
			}
			return clean
		}
		return v
	}
	b, err := json.Marshal(walk(v))
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

// RedactedJob is suitable for console and listener responses; claim injection is
// the sole response path that carries a private credential. Stored JSON that
// can't be read (a damaged row) already reads as null (scanJob, readableJob).
func RedactedJob(j Job) Job {
	if !IsPodcast(j.Kind) {
		return j
	}
	if j.Kind == KindPodcastSubscribe {
		var p SubscribeParams
		if json.Unmarshal(j.Params, &p) == nil {
			if p.FeedURL != "" {
				p.FeedURL = feed.RedactURL(p.FeedURL)
			}
			j.Params, _ = json.Marshal(p)
		}
	}
	j.Error = redactPodcastText(j.Error)
	j.Progress = redactPodcastJSON(j.Progress)
	j.Result = redactPodcastJSON(j.Result)
	return j
}

// PollFoldWindow is how long an ended poll (or follow) waits for its fold:
// EndedPodcasts sweeps those that ended within it. The scheduler counts an
// unfolded poll as the show's poll in hand over a shorter window of its own
// (catalog.DuePodcastPolls).
const PollFoldWindow = 24 * time.Hour

// UnfoldedSQL holds for a bridge_jobs row aliased j whose outcome is not folded
// yet: the sweep's rule, shared with the scheduler's poll in hand.
const UnfoldedSQL = `NOT EXISTS(SELECT 1 FROM podcast_folded f WHERE f.job_id=j.id)`

// FoldSweepEvery is how often EndedPodcasts reads every ended fetch and
// retention job not yet folded; between those sweeps it reads only those that
// ended within it, as idx_bridge_jobs_kind_finished finds them.
const FoldSweepEvery = time.Hour

// EndedPodcasts recovers a crash between the job commit and folding
// (idx_bridge_jobs_kind_finished serves it), after failing the follow requests
// left queued on a Bridge that went offline (expireOfflineSubscribes). A poll
// or follow is swept while it ended within PollFoldWindow. A fetch or
// retention job is swept whenever it ended, but read only at the first sweep
// and every FoldSweepEvery after it, otherwise only while it ended within
// FoldSweepEvery: each episode's last fetch stays (prunePolls), and the sweep
// runs at every job's end, so reading them all each time cost a show's
// archive download a sweep of every episode fetched so far, 38 ms at 20,000
// (server#180). A fold that keeps failing is tried again within the hour.
func (s *Service) EndedPodcasts(ctx context.Context) ([]Job, error) {
	if err := s.expireDue(ctx); err != nil {
		return nil, err
	}
	if err := s.expireOfflineSubscribes(ctx); err != nil {
		return nil, err
	}
	now := s.now()
	s.sweptAllMu.Lock()
	all := s.sweptAll.IsZero() || now.Sub(s.sweptAll) >= FoldSweepEvery || now.Before(s.sweptAll)
	s.sweptAllMu.Unlock()
	episodes := `j.kind IN ('` + KindPodcastFetch + `','` + KindPodcastRetain + `')`
	args := []any{at(now.Add(-PollFoldWindow))}
	if !all {
		episodes += ` AND j.finished_at>=?`
		args = append(args, at(now.Add(-FoldSweepEvery)))
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+jobFrom+` WHERE j.state IN `+EndedStatesSQL+` AND (j.kind IN ('`+KindPodcastSubscribe+`','`+KindPodcastPoll+`') AND j.finished_at>=? OR `+episodes+`) AND `+UnfoldedSQL+` ORDER BY j.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if all {
		s.sweptAllMu.Lock()
		s.sweptAll = now
		s.sweptAllMu.Unlock()
	}
	return out, nil
}

// SubscribeRequests returns only this person's recent requests, never URLs held
// in memory, and includes all open requests even if they are older than a week.
// A request still queued while no online Bridge runs podcast.subscribe is
// failed first (expireOfflineSubscribes).
func (s *Service) SubscribeRequests(ctx context.Context, user int64) ([]Job, error) {
	if err := s.expireDue(ctx); err != nil {
		return nil, err
	}
	if err := s.expireOfflineSubscribes(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+jobFrom+` WHERE j.kind='`+KindPodcastSubscribe+`' AND j.requested_by=? AND (j.state IN `+OpenStatesSQL+` OR j.finished_at>=? AND NOT `+subscribeDismissedSQL+`) ORDER BY j.id DESC`, user, at(s.now().Add(-7*24*time.Hour)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, RedactedJob(*j))
	}
	return out, rows.Err()
}

// ErrRequestNotDismissable is a follow request DismissSubscribe may not
// clear yet: still open, ended done (its row opens the show), or ended within
// PollFoldWindow and not folded yet (the sweep still reads it).
var ErrRequestNotDismissable = errors.New("the follow request has not failed or been cancelled")

// subscribeDismissedSQL is true for a request its listener cleared
// (SubscribeParams.Dismissed); a damaged row's params read as not cleared.
var subscribeDismissedSQL = "coalesce(" + ParamSQL("j.params", "$.dismissed") + ",0)=1"

// DismissSubscribe clears user's own follow request id from their list once it
// failed or was cancelled and its outcome is folded, or its fold can no longer
// land (it ended before PollFoldWindow, which EndedPodcasts no longer sweeps,
// while the listener's list still shows it for a week) (fe#126: a listener
// clears a failed row from Shows being added). The job is marked
// (SubscribeParams.Dismissed), not deleted: a follow request is never pruned,
// and the console's job history keeps the failure, its error and who asked
// for it. One statement, so a request that changes state meanwhile is never
// cleared open. ErrNotFound for no such request of user's, or one already
// cleared; ErrRequestNotDismissable for one that may not go (yet). A following
// import may queue the feed again (RecentSubscribeFailure skips a cleared
// request): the listener let the failure go.
func (s *Service) DismissSubscribe(ctx context.Context, user, id int64) error {
	mine := `j.id=? AND j.kind='` + KindPodcastSubscribe + `' AND j.requested_by=? AND NOT ` + subscribeDismissedSQL
	res, err := s.db.ExecContext(ctx, `UPDATE bridge_jobs AS j SET params=json_set(j.params,'$.dismissed',json('true')), updated_at=? WHERE `+mine+` AND json_valid(j.params) AND j.state IN ('`+StateFailed+`','`+StateCancelled+`') AND (NOT `+UnfoldedSQL+` OR j.finished_at<?)`, at(s.now()), id, user, at(s.now().Add(-PollFoldWindow)))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	var exists bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bridge_jobs j WHERE `+mine+`)`, id, user).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	return ErrRequestNotDismissable
}

// checkLibraryKind refuses a job of a kind for one kind of library
// (kindSpec.libraryKind) on a library of the other.
func (s *Service) checkLibraryKind(ctx context.Context, j NewJob) error {
	want := kinds[j.Kind].libraryKind
	if want == "" {
		return nil
	}
	var kind string
	if err := s.db.QueryRowContext(ctx, `SELECT kind FROM libraries WHERE id=?`, j.LibraryID).Scan(&kind); err != nil {
		return err
	}
	switch {
	case kind == want:
		return nil
	case want == libraryPodcasts:
		return ErrNotPodcastLibrary
	default:
		return ErrNotBookLibrary
	}
}

// prunePolls keeps the newest ended job at this kind, library and path. For
// fetch and retain it also keeps older results until the server folds them.
func prunePolls(ctx context.Context, tx *sql.Tx, j NewJob, _ string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM bridge_jobs WHERE library_id=?1 AND rel_path=?2 AND kind=?3 AND state IN `+EndedStatesSQL+`
		AND (kind='podcast.poll' OR EXISTS(SELECT 1 FROM podcast_folded f WHERE f.job_id=bridge_jobs.id)) AND id<>(SELECT MAX(id) FROM bridge_jobs WHERE library_id=?1 AND rel_path=?2 AND kind=?3 AND state IN `+EndedStatesSQL+`)`, j.LibraryID, j.Path, j.Kind)
	return err
}
func sanitizePodcastUpdate(u *Update) {
	if u.Error != nil {
		v := redactPodcastText(*u.Error)
		u.Error = &v
	}
	u.Progress = redactPodcastJSON(u.Progress)
	u.Result = redactPodcastJSON(u.Result)
}

func validShowPath(p *string) bool {
	return p != nil && feed.ShowPath(*p)
}

func (s *Service) claim(ctx context.Context, token int64, kinds []string) (*Job, error) {
	return s.claimPriority(ctx, token, kinds, ClaimOptions{})
}

// claimPriority claims the next job (claimSecret), then gives a claimed
// audible.sync its titles (fillAudibleSync) outside the podcast secrets' lock.
// A job of any kind whose stored params can't be read (ParamsUnreadable: not
// the JSON its queueing stored, or for a podcast.subscribe not its params) can
// never be handed out, so its first claim ends it (paramsUnreadReason) rather
// than handing the Bridge a job with no options. A job ended so (failed,
// never claimed again) hands out the job behind it.
func (s *Service) claimPriority(ctx context.Context, token int64, kinds []string, opt ClaimOptions) (*Job, error) {
	for {
		j, err := s.claimSecret(ctx, token, kinds, opt)
		if err != nil || j == nil {
			return j, err
		}
		if j.ParamsUnreadable {
			if err := s.endUnfillableClaim(ctx, j, paramsUnreadReason(j.Kind),
				fmt.Errorf("%s %d: stored params unreadable", j.Kind, j.ID),
				"bridge: a claimed job ended, its stored params unreadable", "kind", j.Kind); err != nil {
				return nil, err
			}
			continue
		}
		if j.Kind != KindAudibleSync || s.ClaimAudibleSync == nil {
			return j, nil
		}
		if j, err = s.fillAudibleSync(ctx, j); j != nil || err != nil {
			return j, err
		}
	}
}

// paramsUnread is the error of a job ended at its claim because the params
// stored when it was queued can't be read (claimPriority); a podcast.subscribe
// and an audible.sync name what they lost.
const (
	paramsUnread          = "The server could not read this job's options."
	subscribeParamsUnread = "The server could not read which feed this subscription is for."
)

// paramsUnreadReason is the error a job of kind ends with when its claim finds
// its stored params unreadable.
func paramsUnreadReason(kind string) string {
	switch kind {
	case KindPodcastSubscribe:
		return subscribeParamsUnread
	case KindAudibleSync:
		return syncParamsUnread
	}
	return paramsUnread
}

// claimSecret claims the next job, a private podcast.subscribe with its feed
// URL put back from memory, under secretFlowMu. A podcast.subscribe whose
// params can't be read comes back as stored, flagged (ParamsUnreadable), for
// claimPriority to end outside the lock.
func (s *Service) claimSecret(ctx context.Context, token int64, kinds []string, opt ClaimOptions) (j *Job, err error) {
	err = s.withSecretFlow(ctx, func(ended *expiry) error {
		if j, err = s.claimStored(ctx, token, kinds, opt, ended); err != nil || j == nil {
			return err
		}
		if j.Kind == KindPodcastSubscribe {
			var p SubscribeParams
			if err := json.Unmarshal(j.Params, &p); err != nil {
				j.ParamsUnreadable = true
				return nil
			}
			if p.Private {
				s.secretMu.Lock()
				p.FeedURL = s.privateURLs[j.ID]
				s.secretMu.Unlock()
				j.Params, err = json.Marshal(p)
			}
		}
		return err
	})
	return j, err
}

var ErrIdentityChanged = errors.New("podcast identity changed")

func validEpisodePath(p string) bool { return feed.EpisodePath(strings.SplitN(p, "/", 2)[0], p) }
func samePodcastIdentity(a, b json.RawMessage) bool {
	var x, y EpisodeParams
	_ = json.Unmarshal(a, &x)
	_ = json.Unmarshal(b, &y)
	return x.ShowID == y.ShowID && x.EpisodeID == y.EpisodeID
}

// checkPodcastTarget refuses podcast work naming an identity its show or
// episode no longer has (ErrIdentityChanged), so a stale request never replaces
// the current one's open job. A poll's show may have no row yet: its identity is
// then none ("").
func checkPodcastTarget(ctx context.Context, tx *sql.Tx, j NewJob) error {
	switch j.Kind {
	case KindPodcastFetch, KindPodcastRetain, KindPodcastPoll:
	default:
		return nil
	}
	var p EpisodeParams // a poll's and a retain's show_id read the same
	_ = json.Unmarshal(j.Params, &p)
	var showID, episodeID string
	var err error
	if j.Kind == KindPodcastFetch {
		err = tx.QueryRowContext(ctx, `SELECT s.show_id,e.episode_id FROM podcast_episodes e JOIN books b ON b.id=e.book_id JOIN podcast_shows s ON s.library_id=e.library_id AND s.show_path=e.show_path WHERE b.library_id=? AND b.rel_path=?`, j.LibraryID, j.Path).Scan(&showID, &episodeID)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT show_id FROM podcast_shows WHERE library_id=? AND show_path=?`, j.LibraryID, j.Path).Scan(&showID)
	}
	if errors.Is(err, sql.ErrNoRows) && j.Kind != KindPodcastPoll {
		return ErrNotFound
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if showID != p.ShowID || j.Kind == KindPodcastFetch && episodeID != p.EpisodeID {
		return ErrIdentityChanged
	}
	return nil
}

// WakePodcasts asks the scheduler to reconsider policies and follows immediately.
func (s *Service) WakePodcasts() { s.ended.fire() }

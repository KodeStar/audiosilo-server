package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// beatLibrary records a heartbeat offering kinds with the test library mapped as
// given.
func (q *testQueue) beatLibrary(t *testing.T, mapped, writable bool, kinds ...string) {
	t.Helper()
	q.beatStatus(t, Status{Version: "0.2.0", Kinds: kinds,
		Libraries: []LibraryStatus{{LibraryID: q.lib, MountPath: "/media/books", Mapped: mapped, Writable: writable}}})
}

// beatContributing records a heartbeat offering sidecars.generate on the test
// library, mapped and writable, with estimates (nil: none sent).
func (q *testQueue) beatContributing(t *testing.T, est *SidecarsEstimates) {
	t.Helper()
	st := Status{Version: "0.2.0", Kinds: []string{KindVerify, KindSidecars},
		Libraries: []LibraryStatus{{LibraryID: q.lib, MountPath: "/media/books", Mapped: true, Writable: true}}}
	if est != nil {
		st.Estimates = &Estimates{Sidecars: est}
	}
	q.beatStatus(t, st)
}

func (q *testQueue) beatStatus(t *testing.T, st Status) {
	t.Helper()
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := q.SaveHeartbeat(context.Background(), q.token, st); err != nil {
		t.Fatal(err)
	}
}

func (q *testQueue) sidecars(params string, path *string) (*Job, bool, error) {
	j := NewJob{Kind: KindSidecars, LibraryID: &q.lib, Path: path, RequestedBy: q.admin}
	if params != "" {
		j.Params = json.RawMessage(params)
	}
	return q.Enqueue(context.Background(), j)
}

func TestSidecarsParams(t *testing.T) {
	t.Parallel()
	q := newTestQueue(t)
	q.beatLibrary(t, true, true, KindVerify, KindSidecars)
	// Defaults are filled in, so the Bridge reads one complete object.
	job, created, err := q.sidecars("", ptr("Author/Book"))
	if err != nil || !created || string(job.Params) != `{"source":"auto","contribute":"local"}` {
		t.Fatalf("defaults: %v, %v, %+v", err, created, job)
	}
	q.beatContributing(t, &SidecarsEstimates{CanContribute: true})
	job, _, err = q.sidecars(`{"source":"ebook","contribute":"issue","work_id":"the-way-of-kings"}`, ptr("Author/Other"))
	if err != nil || string(job.Params) != `{"source":"ebook","contribute":"issue","work_id":"the-way-of-kings"}` {
		t.Fatalf("explicit: %v, %+v", err, job)
	}
	for name, params := range map[string]string{
		"unknown field":     `{"source":"audio","rm":"-rf"}`,
		"bad source":        `{"source":"video"}`,
		"bad contribute":    `{"contribute":"upstream"}`,
		"source wrong type": `{"source":1}`,
		"work id too long":  `{"work_id":"` + strings.Repeat("w", maxWorkIDLen+1) + `"}`,
		"work id control":   `{"work_id":"the-way\nof-kings"}`,
		"not an object":     `["auto"]`,
	} {
		if _, _, err := q.sidecars(params, ptr("Author/Third")); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
	// A book is required: the library alone is refused.
	if _, _, err := q.sidecars("", nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("no path: %v, want ErrInvalid", err)
	}
}

// Security-relevant: a job that writes is queued only for a library the Bridge
// reports mapped AND writable; bridge.verify keeps working on any library.
func TestSidecarsNeedsAWritableLibrary(t *testing.T) {
	t.Parallel()
	q := newTestQueue(t)
	book := ptr("Author/Book")
	for name, l := range map[string][2]bool{"unmapped": {false, true}, "read only": {true, false}, "neither": {false, false}} {
		q.beatLibrary(t, l[0], l[1], KindVerify, KindSidecars)
		if _, _, err := q.sidecars("", book); !errors.Is(err, ErrLibraryNotWritable) {
			t.Errorf("denied (%s): %v, want ErrLibraryNotWritable", name, err)
		}
		if _, created, err := q.Enqueue(context.Background(), NewJob{Kind: KindVerify, LibraryID: &q.lib, Path: ptr(name), RequestedBy: q.admin}); err != nil || !created {
			t.Errorf("bridge.verify on a %s library: %v, %v", name, created, err)
		}
	}
	// A heartbeat that doesn't mention the library at all.
	q.beat(t, KindVerify, KindSidecars)
	if _, _, err := q.sidecars("", book); !errors.Is(err, ErrLibraryNotWritable) {
		t.Errorf("denied (not reported): %v, want ErrLibraryNotWritable", err)
	}
	// Allowed: mapped and writable. A second press returns the same job.
	q.beatLibrary(t, true, true, KindVerify, KindSidecars)
	first, created, err := q.sidecars(`{"source":"audio"}`, book)
	if err != nil || !created || first.Kind != KindSidecars || *first.Path != "Author/Book" {
		t.Fatalf("allowed: %v, %v, %+v", err, created, first)
	}
	again, created, err := q.sidecars(`{"source":"ebook"}`, book)
	if err != nil || created || again.ID != first.ID {
		t.Fatalf("second press: %v, %v, %+v; want the open job", err, created, again)
	}
	// The open job is still answered once the library turns read-only (nothing
	// new is queued).
	q.beatLibrary(t, true, false, KindVerify, KindSidecars)
	if again, created, err := q.sidecars("", book); err != nil || created || again.ID != first.ID {
		t.Fatalf("second press, read-only now: %v, %v, %+v", err, created, again)
	}
	open, err := q.OpenJob(context.Background(), KindSidecars, q.lib, "Author/Book")
	if err != nil || open == nil || open.ID != first.ID {
		t.Fatalf("OpenJob = %+v, %v", open, err)
	}
	if none, err := q.OpenJob(context.Background(), KindSidecars, q.lib, "Author/Other"); err != nil || none != nil {
		t.Fatalf("OpenJob for a book with none = %+v, %v", none, err)
	}
}

// A job that offers its results to the community (contribute "issue") is
// queued only for a Bridge whose last estimates say it can contribute; one that
// sent no estimates can't. A job kept on this server is queued either way, and
// the open job is still answered.
func TestSidecarsContributeNeedsABridgeThatCan(t *testing.T) {
	t.Parallel()
	q := newTestQueue(t)
	issue := `{"contribute":"issue"}`
	for name, est := range map[string]*SidecarsEstimates{"no estimates": nil, "can't": {AgentReady: true}} {
		q.beatContributing(t, est)
		if _, _, err := q.sidecars(issue, ptr("Author/Book")); !errors.Is(err, ErrCannotContribute) {
			t.Errorf("denied (%s): %v, want ErrCannotContribute", name, err)
		}
	}
	if _, created, err := q.sidecars(`{"contribute":"local"}`, ptr("Author/Local")); err != nil || !created {
		t.Fatalf("a local job: %v, %v", created, err)
	}
	q.beatContributing(t, &SidecarsEstimates{CanContribute: true})
	first, created, err := q.sidecars(issue, ptr("Author/Book"))
	if err != nil || !created {
		t.Fatalf("allowed: %v, %v", created, err)
	}
	q.beatContributing(t, nil)
	if again, created, err := q.sidecars(issue, ptr("Author/Book")); err != nil || created || again.ID != first.ID {
		t.Fatalf("the open job, once the Bridge can't: %+v, %v, %v", again, created, err)
	}
}

func TestFeaturesIncludeSidecars(t *testing.T) {
	t.Parallel()
	st := Status{Kinds: []string{KindSidecars, KindVerify}}
	if got := st.Features(); !slices.Equal(got, []string{"bridge", "sidecars"}) {
		t.Fatalf("Features = %v", got)
	}
}

// contribute is a feature while the Bridge can file contributions (it holds a
// GitHub sign-in), never because of a kind; sorted among the families, once.
func TestFeaturesIncludeContribute(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		st   Status
		want []string
	}{
		{"no estimates", Status{Kinds: []string{KindSidecars}}, []string{"sidecars"}},
		{"no sidecars estimates", Status{Kinds: []string{KindSidecars}, Estimates: &Estimates{}}, []string{"sidecars"}},
		{"cannot contribute", Status{Kinds: []string{KindSidecars}, Estimates: &Estimates{Sidecars: &SidecarsEstimates{}}}, []string{"sidecars"}},
		{"can contribute", Status{Kinds: []string{KindVerify, KindSidecars}, Estimates: &Estimates{Sidecars: &SidecarsEstimates{CanContribute: true}}},
			[]string{"bridge", FeatureContribute, "sidecars"}},
		{"can contribute, no kinds", Status{Estimates: &Estimates{Sidecars: &SidecarsEstimates{CanContribute: true}}}, []string{FeatureContribute}},
		{"a kind named contribute is not it", Status{Kinds: []string{"contribute.file"}}, []string{}},
	}
	for _, c := range cases {
		if got := c.st.Features(); !slices.Equal(got, c.want) {
			t.Errorf("%s: Features = %v, want %v", c.name, got, c.want)
		}
	}
}

// heard records what OnTransition is told, as "from>to:park code".
func (q *testQueue) heard() *[]string {
	var got []string
	q.OnTransition = func(_ context.Context, j Job, from string) {
		got = append(got, from+">"+j.State+":"+j.ParkCode())
	}
	return &got
}

// UpdateHeld reports the moves an admin is told about (OnTransition, by
// Notable): into done or failed, and into needs_attention unless the park is a
// transient one (the agent's rate limit, a short outage, a wait for an ASR
// worker, a share the server couldn't confirm), whatever its
// retry_at: a monthly budget that resumes next month, or a refused credential,
// is news. A park that hardens in place (a transient one turning into one that
// isn't, still parked) is news too, once; a keepalive never is.
func TestUpdateHeldReportsTheMove(t *testing.T) {
	t.Parallel()
	q := newTestQueue(t)
	ctx := context.Background()
	heard := q.heard()
	job := q.verify(t, "A", 0)
	if _, err := q.ClaimFor(ctx, q.token, nil, 0); err != nil {
		t.Fatal(err)
	}
	const later = `"retry_at":"2026-11-01T00:00:00Z"`
	for _, step := range []struct {
		state    string
		progress string
	}{
		{StateRunning, `{"step":"asr"}`},
		{StateRunning, `{"step":"asr","done":2}`}, // a keepalive
		// Transient parks are not news, with or without a retry_at...
		{StateNeedsAttention, `{"step":"waiting","park":{"code":"agent_unavailable","hint":"x"}}`},
		{StateNeedsAttention, `{"step":"waiting","park":{"code":"agent_unavailable"}}`},
		{StateRunning, `{"step":"fact_pass"}`},
		{StateNeedsAttention, `{"step":"waiting","park":{"code":"agent_rate_limited",` + later + `}}`},
		{StateRunning, `{"step":"asr"}`},
		{StateNeedsAttention, `{"step":"asr","park":{"code":"asr_worker_waiting"}}`},
		{StateRunning, `{"step":"asr"}`},
		// A share the server couldn't confirm before filing is a blip, not news.
		{StateNeedsAttention, `{"step":"contributing","park":{"code":"share_unconfirmed",` + later + `}}`},
		{StateRunning, `{"step":"contributing"}`},
		{StateNeedsAttention, `{"step":"waiting","park":{"code":"agent_rate_limited",` + later + `}}`},
		// ...until, still parked, one turns into a park that isn't (its retry ran
		// into the book's budget), once.
		{StateNeedsAttention, `{"step":"waiting","park":{"code":"budget_exceeded"}}`},
		{StateNeedsAttention, `{"step":"waiting","park":{"code":"budget_exceeded","hint":"raise it"}}`},
		{StateRunning, `{"step":"fact_pass"}`},
		// The monthly budget resumes by itself next month, but a month is long
		// enough to hear about, and under the book's budget's code it is a new
		// wait (on a timer, not a person).
		{StateNeedsAttention, `{"step":"waiting","park":{"code":"budget_exceeded",` + later + `}}`},
		{StateRunning, `{"step":"fact_pass"}`},
		// A refused credential waits on a person, whatever its retry_at says.
		{StateNeedsAttention, `{"step":"waiting","park":{"code":"agent_credential_refused",` + later + `}}`},
		{StateRunning, `{"step":"fact_pass"}`},
		{StateDone, ``},
	} {
		u := Update{Attempt: 1, State: ptr(step.state)}
		if step.progress != "" {
			u.Progress = json.RawMessage(step.progress)
		}
		if _, err := q.UpdateHeld(ctx, job.ID, u); err != nil {
			t.Fatalf("%s: %v", step.state, err)
		}
	}
	want := []string{
		"needs_attention>needs_attention:budget_exceeded",
		"running>needs_attention:budget_exceeded",
		"running>needs_attention:agent_credential_refused",
		"running>done:",
	}
	if !slices.Equal(*heard, want) {
		t.Fatalf("heard = %v, want %v", *heard, want)
	}
}

// A park the Bridge retries on a timer (GitHub down for a signed-in Bridge, a
// credential still refused) is announced once per outage, not on every retry
// that parks again: news again when its code changes to another that isn't
// transient, on a new claim, or six hours after it was last announced. Another
// job's park is its own news, and a job that ends is forgotten.
func TestReparkAnnouncedOncePerOutage(t *testing.T) {
	t.Parallel()
	q := newTestQueue(t)
	ctx := context.Background()
	heard := q.heard()
	job := q.verify(t, "A", 0)
	other := q.verify(t, "B", 0)
	if _, err := q.claim(ctx, q.token, []string{KindVerify}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.claim(ctx, q.token, []string{KindVerify}); err != nil {
		t.Fatal(err)
	}
	const retry = `"retry_at":"2026-10-15T12:10:00Z"`
	park := func(code string) string {
		return `{"step":"contributing","park":{"code":"` + code + `",` + retry + `}}`
	}
	step := func(id int64, attempt int, state, progress string) {
		t.Helper()
		u := Update{Attempt: attempt, State: ptr(state)}
		if progress != "" {
			u.Progress = json.RawMessage(progress)
		}
		if _, err := q.UpdateHeld(ctx, id, u); err != nil {
			t.Fatalf("%d %s %s: %v", id, state, progress, err)
		}
	}
	running := `{"step":"contributing"}`
	// repark is a timed retry that runs, then parks for code.
	repark := func(id int64, attempt int, code string) {
		t.Helper()
		step(id, attempt, StateRunning, running)
		step(id, attempt, StateNeedsAttention, park(code))
	}
	// GitHub is down: the first park is news; six retries that park again are not.
	repark(job.ID, 1, "contrib_unavailable")
	for range 6 {
		repark(job.ID, 1, "contrib_unavailable")
	}
	// Another job parked for the same reason is its own news.
	repark(other.ID, 1, "contrib_unavailable")
	// A transient park in between changes nothing.
	repark(job.ID, 1, "agent_rate_limited")
	repark(job.ID, 1, "contrib_unavailable")
	// A new reason is news, and so is the old one coming back after it.
	repark(job.ID, 1, "agent_credential_refused")
	repark(job.ID, 1, "agent_credential_refused")
	repark(job.ID, 1, "contrib_unavailable")
	// Six hours after its last announcement the same park is news again,
	// once: a later outage on the same claim is not silent for ever.
	q.advance(reannounceAfter - time.Minute)
	repark(job.ID, 1, "contrib_unavailable")
	q.advance(time.Minute)
	repark(job.ID, 1, "contrib_unavailable")
	repark(job.ID, 1, "contrib_unavailable")
	// The Bridge stops reporting on a run: the job is queued again, and its
	// next claim parking for the same reason is news.
	step(job.ID, 1, StateRunning, running)
	q.advance(Lease + time.Second)
	if j, err := q.claim(ctx, q.token, []string{KindVerify}); err != nil || j == nil || j.ID != job.ID {
		t.Fatalf("claim = %+v, %v", j, err)
	}
	repark(job.ID, 2, "contrib_unavailable")
	repark(job.ID, 2, "contrib_unavailable")
	step(job.ID, 2, StateRunning, running)
	step(job.ID, 2, StateDone, "")
	if _, err := q.Cancel(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"running>needs_attention:contrib_unavailable",
		"running>needs_attention:contrib_unavailable",
		"running>needs_attention:agent_credential_refused",
		"running>needs_attention:contrib_unavailable",
		"running>needs_attention:contrib_unavailable",
		"running>needs_attention:contrib_unavailable",
		"running>done:",
	}
	if !slices.Equal(*heard, want) {
		t.Fatalf("heard = %v, want %v", *heard, want)
	}
	q.announcedMu.Lock()
	left := len(q.announced)
	q.announcedMu.Unlock()
	if left != 0 {
		t.Fatalf("announced parks kept for ended jobs: %d", left)
	}
}

// One code can wait on a person or on a timer (budget_exceeded: the book's
// budget, then the month's), so a park that turns from one to the other is
// news; and an announcement six hours old, which quiets nothing, is dropped
// even for a job whose end the Service never hears about.
func TestReparkTimedIsNewsAndOldEntriesGo(t *testing.T) {
	t.Parallel()
	q := newTestQueue(t)
	ctx := context.Background()
	heard := q.heard()
	claim := func(name string) *Job {
		t.Helper()
		job := q.verify(t, name, 0)
		if _, err := q.claim(ctx, q.token, []string{KindVerify}); err != nil {
			t.Fatal(err)
		}
		return job
	}
	job := claim("A")
	repark := func(id int64, progress string) {
		t.Helper()
		for _, u := range []Update{
			{Attempt: 1, State: ptr(StateRunning), Progress: json.RawMessage(`{"step":"fact_pass"}`)},
			{Attempt: 1, State: ptr(StateNeedsAttention), Progress: json.RawMessage(progress)},
		} {
			if _, err := q.UpdateHeld(ctx, id, u); err != nil {
				t.Fatal(err)
			}
		}
	}
	book := `{"step":"waiting","park":{"code":"budget_exceeded"}}`
	month := `{"step":"waiting","park":{"code":"budget_exceeded","retry_at":"2026-11-01T00:00:00Z"}}`
	repark(job.ID, book)
	repark(job.ID, book)
	repark(job.ID, month)
	repark(job.ID, month)
	q.advance(reannounceAfter)
	other := claim("B")
	repark(other.ID, book)
	want := []string{
		"running>needs_attention:budget_exceeded",
		"running>needs_attention:budget_exceeded",
		"running>needs_attention:budget_exceeded",
	}
	if !slices.Equal(*heard, want) {
		t.Fatalf("heard = %v, want %v", *heard, want)
	}
	q.announcedMu.Lock()
	_, kept := q.announced[job.ID]
	left := len(q.announced)
	q.announcedMu.Unlock()
	if kept || left != 1 {
		t.Fatalf("announced = %d entries, %v kept for the old park", left, kept)
	}
}

// A lease that runs out on the last attempt fails the job, and an admin hears
// about it once (whichever call expires it); one that runs out earlier requeues
// the job, which is not news, and neither is a keepalive.
func TestLeaseExpiryReportsTheFailure(t *testing.T) {
	t.Parallel()
	q := newTestQueue(t)
	ctx := context.Background()
	heard := q.heard()
	job := q.verify(t, "A", 0)
	for attempt := 1; attempt <= MaxAttempts; attempt++ {
		if j, err := q.claim(ctx, q.token, []string{KindVerify}); err != nil || j == nil {
			t.Fatalf("claim %d = %+v, %v", attempt, j, err)
		}
		if _, err := q.UpdateHeld(ctx, job.ID, Update{Attempt: attempt, State: ptr(StateRunning)}); err != nil {
			t.Fatal(err)
		}
		if _, err := q.UpdateHeld(ctx, job.ID, Update{Attempt: attempt, Progress: json.RawMessage(`{"step":"hold"}`)}); err != nil {
			t.Fatal(err)
		}
		if len(*heard) != 0 {
			t.Fatalf("attempt %d: heard %v before the lease ran out", attempt, *heard)
		}
		q.advance(Lease + time.Second)
		// A console read expires it (expireDue), and the reads after it find
		// nothing more to expire.
		for range 2 {
			if _, _, err := q.List(ctx, Filter{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if want := []string{"running>failed:"}; !slices.Equal(*heard, want) {
		t.Fatalf("heard = %v, want %v", *heard, want)
	}
	if j, _ := q.Job(ctx, job.ID); j.State != StateFailed {
		t.Fatalf("job = %+v", j)
	}

	// Expired inside a write (here a claim) rather than a read: heard the same.
	other := q.verify(t, "B", 0)
	for attempt := 1; attempt <= MaxAttempts; attempt++ {
		if j, err := q.claim(ctx, q.token, []string{KindVerify}); err != nil || j == nil || j.ID != other.ID {
			t.Fatalf("claim %d = %+v, %v", attempt, j, err)
		}
		q.advance(Lease + time.Second)
	}
	if _, err := q.claim(ctx, q.token, []string{KindVerify}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"running>failed:", "claimed>failed:"}; !slices.Equal(*heard, want) {
		t.Fatalf("heard = %v, want %v", *heard, want)
	}
}

func TestParkCode(t *testing.T) {
	t.Parallel()
	for progress, want := range map[string]string{
		`{"park":{"code":"core_needed"}}`: "core_needed",
		`{"step":"asr"}`:                  "",
		`{"park":null}`:                   "",
		`{"park":"x"}`:                    "",
		`not json`:                        "",
		`{"park":{"code":"a\u0000b"}}`:    "a b",
	} {
		if got := (&Job{Progress: json.RawMessage(progress)}).ParkCode(); got != want {
			t.Errorf("ParkCode(%s) = %q, want %q", progress, got, want)
		}
	}
}

// decodeStatus decodes a heartbeat as the API does: unknown fields refused.
func decodeStatus(t *testing.T, body string) (Status, error) {
	t.Helper()
	var st Status
	dec := json.NewDecoder(bytes.NewReader([]byte(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil {
		return st, err
	}
	return st, st.Validate()
}

func TestHeartbeatEstimates(t *testing.T) {
	t.Parallel()
	st, err := decodeStatus(t, `{"version":"0.2.0","estimates":{"sidecars":{"asr_seconds_per_audio_hour":900,
		"agent_usd_per_audio_hour":1.6,"agent_usd_per_ebook":null,"samples":12,"agent_backend":"claude\u0007","agent_ready":true,
		"subscription":true,"monthly_budget_usd":100,"month_spent_usd":12.3,"future_figure":7},"read_along":{"x":1}}}`)
	if err != nil {
		t.Fatalf("a full estimate with unknown keys: %v", err)
	}
	sc := st.Estimates.Sidecars
	if sc == nil || sc.ASRSecondsPerAudioHour != 900 || sc.AgentUSDPerAudioHour == nil || *sc.AgentUSDPerAudioHour != 1.6 ||
		sc.AgentUSDPerEbook != nil || sc.Samples != 12 || sc.AgentBackend != "claude " || !sc.AgentReady || !sc.Subscription ||
		sc.MonthlyBudgetUSD != 100 || sc.MonthSpentUSD != 12.3 {
		t.Fatalf("estimates = %+v", sc)
	}
	// Stored and read back (the database's copy is decoded leniently).
	body, _ := json.Marshal(st)
	var back Status
	if err := json.Unmarshal(body, &back); err != nil || back.Estimates == nil || back.Estimates.Sidecars.Samples != 12 {
		t.Fatalf("round trip: %v, %s", err, body)
	}
	if st, err := decodeStatus(t, `{"version":"0.2.0"}`); err != nil || st.Estimates != nil {
		t.Fatalf("no estimates: %+v, %v", st.Estimates, err)
	}
	for name, est := range map[string]string{
		"negative asr":     `{"asr_seconds_per_audio_hour":-1}`,
		"huge asr":         `{"asr_seconds_per_audio_hour":1e12}`,
		"negative cost":    `{"agent_usd_per_audio_hour":-0.5}`,
		"huge ebook cost":  `{"agent_usd_per_ebook":1e9}`,
		"negative samples": `{"samples":-3}`,
		"negative budget":  `{"monthly_budget_usd":-100}`,
		"negative spent":   `{"month_spent_usd":-1}`,
		"wrong type":       `{"samples":"twelve"}`,
	} {
		// Dropped, never refused: a refused heartbeat takes the Bridge offline.
		st, err := decodeStatus(t, `{"estimates":{"sidecars":`+est+`}}`)
		if err != nil || (st.Estimates != nil && st.Estimates.Sidecars != nil) {
			t.Errorf("%s: kept %+v, %v", name, st.Estimates, err)
		}
	}
}

// estimateWith is a Status whose heartbeat sent est as its estimates (nil: none).
func estimateWith(est *SidecarsEstimates) Status {
	if est == nil {
		return Status{}
	}
	return Status{Estimates: &Estimates{Sidecars: est}}
}

func TestEstimateSidecars(t *testing.T) {
	t.Parallel()
	est := &SidecarsEstimates{ASRSecondsPerAudioHour: 900, AgentUSDPerAudioHour: ptr(1.6), AgentUSDPerEbook: ptr(4.0),
		AgentReady: true, Subscription: true, CanContribute: true}
	// Ten hours of audio: 2.5 hours of ASR, 16 dollars of agent.
	c := estimateWith(est).EstimateSidecars(36000, false)
	if c.Source != SourceAudio || c.ASRHours != 2.5 || c.AgentCostUSD == nil || *c.AgentCostUSD != 16 || !c.AgentReady || !c.Subscription ||
		!c.CanContribute || !c.Figures {
		t.Fatalf("audio = %+v", c)
	}
	// An ebook needs no ASR and costs its flat figure.
	c = estimateWith(est).EstimateSidecars(36000, true)
	if c.Source != SourceEbook || c.ASRHours != 0 || c.AgentCostUSD == nil || *c.AgentCostUSD != 4 {
		t.Fatalf("ebook = %+v", c)
	}
	// No history yet: no cost, the ASR time still.
	c = estimateWith(&SidecarsEstimates{ASRSecondsPerAudioHour: 600}).EstimateSidecars(5400, false)
	if c.AgentCostUSD != nil || c.ASRHours != 0.25 {
		t.Fatalf("no history = %+v", c)
	}
	if c := estimateWith(&SidecarsEstimates{}).EstimateSidecars(5400, true); c.AgentCostUSD != nil {
		t.Fatalf("no ebook history = %+v", c)
	}
	// No figures at all (an older Bridge, or one just started): nothing but the
	// source, and said so (figures false), so "not ready" isn't read into it.
	if c := estimateWith(nil).EstimateSidecars(36000, false); c.Source != SourceAudio || c.ASRHours != 0 || c.AgentCostUSD != nil || c.AgentReady ||
		c.CanContribute || c.Figures {
		t.Fatalf("no figures = %+v", c)
	}
	// Rounded to hundredths; audio of unknown (or nonsense) length has no
	// estimate, never a free run.
	if c := estimateWith(&SidecarsEstimates{ASRSecondsPerAudioHour: 1000, AgentUSDPerAudioHour: ptr(1.0)}).EstimateSidecars(1000, false); c.ASRHours != 0.08 || *c.AgentCostUSD != 0.28 {
		t.Fatalf("rounding = %+v", c)
	}
	if c := estimateWith(est).EstimateSidecars(0, false); c.ASRHours != 0 || c.AgentCostUSD != nil || !c.AgentReady {
		t.Fatalf("unknown length = %+v", c)
	}
	if c := estimateWith(est).EstimateSidecars(-10, false); c.ASRHours != 0 || c.AgentCostUSD != nil {
		t.Fatalf("negative duration = %+v", c)
	}
	// can_contribute is the Bridge's answer (Status.CanContribute): a setup
	// block's wins over the estimates', and counts with no figures at all.
	st := estimateWith(est)
	st.Setup = &Setup{CanContribute: false}
	if c := st.EstimateSidecars(36000, false); c.CanContribute || !c.Figures {
		t.Fatalf("setup says no = %+v", c)
	}
	if c := (Status{Setup: &Setup{CanContribute: true}}).EstimateSidecars(36000, false); !c.CanContribute || c.Figures {
		t.Fatalf("setup says yes, no figures = %+v", c)
	}
}

func (q *testQueue) describe(params string, path *string) (*Job, bool, error) {
	j := NewJob{Kind: KindDescribe, LibraryID: &q.lib, Path: path, RequestedBy: q.admin}
	if params != "" {
		j.Params = json.RawMessage(params)
	}
	return q.Enqueue(context.Background(), j)
}

// sidecars.describe takes no params (none or {} is stored as {}; anything else
// is refused), needs a book, a Bridge that runs it and a writable library, and
// is refused while a sidecars.generate job is open for the book (it writes the
// description itself); a generate job is never refused for an open describe.
func TestDescribeQueueRules(t *testing.T) {
	t.Parallel()
	q := newTestQueue(t)
	q.beatLibrary(t, true, true, KindVerify, KindSidecars)
	if _, _, err := q.describe("", ptr("Author/Book")); !errors.Is(err, ErrKindUnavailable) {
		t.Fatalf("a Bridge without the kind: %v, want ErrKindUnavailable", err)
	}
	q.beatLibrary(t, true, true, KindVerify, KindSidecars, KindDescribe)
	for _, params := range []string{"", `{}`, `null`} {
		job, _, err := q.describe(params, ptr("Author/Book"))
		if err != nil || string(job.Params) != `{}` {
			t.Fatalf("params %q: %v, %+v", params, err, job)
		}
	}
	for name, params := range map[string]string{
		"a field":       `{"source":"audio"}`,
		"not an object": `[]`,
		"trailing data": `{} {}`,
	} {
		if _, _, err := q.describe(params, ptr("Author/Other")); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
	if _, _, err := q.describe("", nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("no path: %v, want ErrInvalid", err)
	}
	// A generate job beside the open describe job is queued.
	if _, created, err := q.sidecars("", ptr("Author/Book")); err != nil || !created {
		t.Fatalf("generate beside a describe: %v, %v", created, err)
	}
	// A describe for a book whose generate job is open is refused; once it ends,
	// it is queued.
	gen, _, err := q.sidecars("", ptr("Author/Third"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.describe("", ptr("Author/Third")); !errors.Is(err, ErrGenerateOpen) {
		t.Fatalf("describe with a generate open: %v, want ErrGenerateOpen", err)
	}
	if _, err := q.Cancel(context.Background(), gen.ID); err != nil {
		t.Fatal(err)
	}
	if _, created, err := q.describe("", ptr("Author/Third")); err != nil || !created {
		t.Fatalf("describe once the generate ended: %v, %v", created, err)
	}
	// A library the Bridge can't write to.
	q.beatLibrary(t, true, false, KindVerify, KindSidecars, KindDescribe)
	if _, _, err := q.describe("", ptr("Author/Fourth")); !errors.Is(err, ErrLibraryNotWritable) {
		t.Errorf("read-only library: %v, want ErrLibraryNotWritable", err)
	}
	if got := (Status{Kinds: []string{KindDescribe}}).Features(); !slices.Equal(got, []string{"sidecars"}) {
		t.Errorf("features = %v", got)
	}
}

// R-40: a Bridge resuming a parked job after a restart reports progress that
// names no park before it hears the park again. The stored park is kept, so
// neither report is news and the console keeps the reason; a new park, or the
// job running again, still drops or replaces it.
func TestUpdateHeldKeepsTheParkAcrossAResume(t *testing.T) {
	t.Parallel()
	q := newTestQueue(t)
	ctx := context.Background()
	heard := q.heard()
	job := q.verify(t, "A", 0)
	if _, err := q.ClaimFor(ctx, q.token, nil, 0); err != nil {
		t.Fatal(err)
	}
	update := func(state, progress string) *Job {
		t.Helper()
		j, err := q.UpdateHeld(ctx, job.ID, Update{Attempt: 1, State: ptr(state), Progress: json.RawMessage(progress)})
		if err != nil {
			t.Fatalf("%s %s: %v", state, progress, err)
		}
		return j
	}
	update(StateRunning, `{"step":"asr"}`)
	update(StateNeedsAttention, `{"step":"waiting","park":{"code":"budget_exceeded"}}`)
	// The restart: progress without the park, a null one, then the park again.
	if j := update(StateNeedsAttention, `{"step":"asr"}`); j.ParkCode() != "budget_exceeded" || !strings.Contains(string(j.Progress), `"step":"asr"`) {
		t.Fatalf("park dropped: %s", j.Progress)
	}
	if j := update(StateNeedsAttention, `{"step":"asr","park":null}`); j.ParkCode() != "budget_exceeded" {
		t.Fatalf("null park dropped it: %s", j.Progress)
	}
	// A park with no code reads as none everywhere, so it names none here too.
	for _, codeless := range []string{`{"step":"asr","park":{}}`, `{"step":"asr","park":{"code":""}}`} {
		if j := update(StateNeedsAttention, codeless); j.ParkCode() != "budget_exceeded" {
			t.Fatalf("%s dropped the park: %s", codeless, j.Progress)
		}
	}
	// The kept park neither escapes the report's text nor breaks the cap.
	if j := update(StateNeedsAttention, `{"step":"asr <1/3> & more"}`); !strings.Contains(string(j.Progress), `"asr <1/3> & more"`) {
		t.Fatalf("escaped: %s", j.Progress)
	}
	full := `{"step":"` + strings.Repeat("x", maxProgressBytes-len(`{"step":""}`)) + `"}`
	if j := update(StateNeedsAttention, full); j.ParkCode() != "budget_exceeded" || len(j.Progress) > maxProgressBytes {
		t.Fatalf("near the cap: %d bytes, park %q", len(j.Progress), j.ParkCode())
	}
	update(StateNeedsAttention, `{"step":"waiting","park":{"code":"budget_exceeded"}}`)
	// A different park is news; running again drops the park.
	update(StateNeedsAttention, `{"step":"waiting","park":{"code":"agent_credential_refused"}}`)
	if j := update(StateRunning, `{"step":"fact_pass"}`); j.ParkCode() != "" {
		t.Fatalf("a running job kept its park: %s", j.Progress)
	}
	want := []string{
		"running>needs_attention:budget_exceeded",
		"needs_attention>needs_attention:agent_credential_refused",
	}
	if !slices.Equal(*heard, want) {
		t.Fatalf("heard = %v, want %v", *heard, want)
	}
}

// OpenJobsFor reads many books' open jobs of a kind at once: a queued, a
// running and a parked job each answer for their book; an ended job, another
// kind's job and another library's book answer nothing.
func TestOpenJobsFor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	q := newTestQueue(t)
	q.beatLibrary(t, true, true, KindVerify, KindSidecars, KindDetectChapters)
	queued, _, err := q.sidecars("", ptr("S/1"))
	if err != nil {
		t.Fatal(err)
	}
	running, _, err := q.sidecars("", ptr("S/2"))
	if err != nil {
		t.Fatal(err)
	}
	ended, _, err := q.sidecars("", ptr("S/3"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Cancel(ctx, ended.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.detect("", ptr("S/4")); err != nil {
		t.Fatal(err)
	}
	// The queue claims by id: S/1 first, so S/2 is claimed and run second.
	first := q.work(t, KindSidecars, "agent_unavailable")
	second := q.work(t, KindSidecars, "")
	if first.ID != queued.ID || second.ID != running.ID {
		t.Fatalf("claimed %d then %d, want %d then %d", first.ID, second.ID, queued.ID, running.ID)
	}
	got, err := q.OpenJobsFor(ctx, KindSidecars, q.lib, []string{"S/1", "S/2", "S/3", "S/4", "S/5"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["S/1"] == nil || got["S/1"].State != StateNeedsAttention ||
		got["S/2"] == nil || got["S/2"].State != StateRunning {
		t.Fatalf("OpenJobsFor = %+v", got)
	}
	if other, err := q.OpenJobsFor(ctx, KindSidecars, q.lib+1, []string{"S/1", "S/2"}); err != nil || len(other) != 0 {
		t.Fatalf("another library = %+v, %v", other, err)
	}
	if none, err := q.OpenJobsFor(ctx, KindSidecars, q.lib, nil); err != nil || len(none) != 0 {
		t.Fatalf("no books = %+v, %v", none, err)
	}
}

// BlockersFor answers Blocker's rule for many books at once: a queued detect,
// contribute or read-along job refuses a generate job (denied: its book has
// that job), while a parked read-along job and a detect job being cancelled
// give way (allowed: no entry); with two refusing kinds open the first by name
// answers, as Blocker's; another library's books and no books answer nothing.
func TestBlockersFor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	q := newTestQueue(t)
	q.beatSetup(t, true, true, KindVerify, KindSidecars, KindDetectChapters, KindContribute, KindReadalong)
	q.ModuleOn = func(string) bool { return true }
	must := func(j *Job, _ bool, err error) *Job {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	// Each claimed in turn before the next of its kind is queued (the queue
	// hands out the oldest first).
	stopping := must(q.detect("", ptr("S/5")))
	q.work(t, KindDetectChapters, "")
	if _, err := q.Cancel(ctx, stopping.ID); err != nil {
		t.Fatal(err)
	}
	must(q.readalong("", ptr("S/4")))
	q.work(t, KindReadalong, "no_ebook_text")
	detect := must(q.detect("", ptr("S/1")))
	contribute := must(q.contribute("", ptr("S/2")))
	readalong := must(q.readalong("", ptr("S/3")))
	must(q.contribute("", ptr("S/6")))
	both := must(q.readalong("", ptr("S/6")))

	paths := []string{"S/1", "S/2", "S/3", "S/4", "S/5", "S/6", "S/7"}
	got, err := q.BlockersFor(ctx, KindSidecars, q.lib, paths)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"S/1": detect.ID, "S/2": contribute.ID, "S/3": readalong.ID, "S/6": both.ID}
	if len(got) != len(want) {
		t.Fatalf("BlockersFor = %+v, want %v", got, want)
	}
	for p, id := range want {
		if got[p] == nil || got[p].ID != id {
			t.Fatalf("BlockersFor[%s] = %+v, want job %d", p, got[p], id)
		}
	}
	// One rule with Blocker, book by book.
	for _, p := range paths {
		one, err := q.Blocker(ctx, KindSidecars, q.lib, p)
		if err != nil {
			t.Fatal(err)
		}
		if (one == nil) != (got[p] == nil) || (one != nil && one.ID != got[p].ID) {
			t.Fatalf("Blocker(%s) = %+v, BlockersFor = %+v", p, one, got[p])
		}
	}
	if other, err := q.BlockersFor(ctx, KindSidecars, q.lib+1, paths); err != nil || len(other) != 0 {
		t.Fatalf("another library = %+v, %v", other, err)
	}
	if none, err := q.BlockersFor(ctx, KindSidecars, q.lib, nil); err != nil || len(none) != 0 {
		t.Fatalf("no books = %+v, %v", none, err)
	}
}

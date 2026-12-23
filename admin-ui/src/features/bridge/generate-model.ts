import type {
  AdminBook,
  BridgeEstimate,
  BridgeJob,
  BridgeJobRequest,
  BridgeStatus,
  EarlierBook,
  SeriesBook,
  SeriesBookState,
  ServerInfo,
  SidecarsContributeParams,
  SidecarsCoverage,
  SidecarsGenerateParams,
} from '@/api/types';
import { refKey } from '@/lib/book-route';
import type { Phrase } from '@/lib/phrase';
import { relBaseName } from '@/lib/paths';
import { spanIn } from '@/features/library/series/series-model';
import {
  bridgeTabLink,
  isOpen,
  knownKey,
  mappingState,
  num,
  progressOf,
  safeHttpUrl,
  text,
} from './bridge-model';

// Characters and recaps from the Bridge (BRIDGE-PLAN.md Phase 1a), the
// description written from their notes (Phase 1c), the chapters found in the
// narration (Phase 1d) and sharing them and corrections with the community
// (Phase 2b), and the read-along map (Phase 3c): the rules the book page's
// Community, Chapters and Read-along cards, its generate dialog, the series
// batch, Health's Detect chapters and the Bridge page's job rows follow for
// `sidecars.generate`, `sidecars.describe`, `chapters.detect`,
// `sidecars.contribute`, `meta.correct` and `readalong.align`. Pure: no React, no i18n instance;
// callers pass the keys these return to t().

/** The job kind, and the feature (job family) the Bridge advertises for it. */
export const KIND_GENERATE = 'sidecars.generate';
export const FEATURE_SIDECARS = 'sidecars';
/** Phase 1c's description-only kind: a description from the notes the Bridge kept. */
export const KIND_DESCRIBE = 'sidecars.describe';
/**
 * Phase 1d's chapter detection for a book with no chapter markers (speech
 * recognition, no agent), and its feature (job family).
 */
export const KIND_DETECT = 'chapters.detect';
export const FEATURE_CHAPTERS = 'chapters';
/**
 * Phase 2b's "Share with the community": the community issues filed from the
 * characters and recaps already generated for a book (sidecars family).
 */
export const KIND_CONTRIBUTE = 'sidecars.contribute';
/**
 * Phase 2b's corrections: an admin's edited fields filed as one correction-batch
 * issue, and the feature (job family) the Bridge advertises for it.
 */
export const KIND_CORRECT = 'meta.correct';
export const FEATURE_META = 'meta';
/**
 * Phase 3c's read-along map: where each sentence of the book's ebook is spoken
 * in its audio (speech recognition and alignment, no agent), and its feature.
 */
export const KIND_READALONG = 'readalong.align';
/** The read-along job's stage that lines up the ebook with the narration (after transcription). */
export const READALONG_ALIGNING = 'readalong_aligning';
export const FEATURE_READALONG = 'readalong';
/**
 * The Bridge makes a read-along from a book's narration when it has no ebook
 * (Bridge Phase 3d: it writes an EPUB from the transcript too).
 */
export const FEATURE_READALONG_NARRATION = 'readalong_narration';

/**
 * A read-along's coverage (0 to 1) rounded down to a whole percent, as the
 * server's notification words it: 0.996 reads 99%, never 100%.
 */
export function coverageDown(fraction: number): number {
  if (!Number.isFinite(fraction)) return 0;
  return Math.min(1, Math.max(0, Math.floor(fraction * 100 + 1e-9) / 100));
}

/**
 * The kinds the book page follows: generate, describe and share (the sidecars
 * family; the Community card's sections), corrections (its corrections part),
 * chapter detection, whose end changes the book's chapters (the Chapters card
 * follows it), and the read-along map (the Read-along card).
 */
const BOOK_KINDS: readonly string[] = [
  KIND_GENERATE,
  KIND_DESCRIBE,
  KIND_DETECT,
  KIND_CONTRIBUTE,
  KIND_CORRECT,
  KIND_READALONG,
];

/** The kinds that hold the book's generated files on the Bridge (a describe job waits for them). */
const FILE_KINDS: readonly string[] = [KIND_GENERATE, KIND_DESCRIBE, KIND_DETECT];

/**
 * The kinds that write the book's files (their end changes the book; a share or
 * correction doesn't): the generated files, or a read-along map, which a
 * describe job doesn't wait for (the server queues one beside it).
 */
const WRITING_KINDS: readonly string[] = [...FILE_KINDS, KIND_READALONG];

/** Whether a kind writes the book's files (WRITING_KINDS), so its end changes the book. */
export function writesBookFiles(kind: string): boolean {
  return WRITING_KINDS.includes(kind);
}

/**
 * Whether a kind's end can change what the book's community metadata answer
 * holds (the generated files, FILE_KINDS); a read-along map doesn't.
 */
export function changesBookMeta(kind: string): boolean {
  return FILE_KINDS.includes(kind);
}

/**
 * Whether a kind is one the book page follows; its progress and result are
 * worded by GenerateStatus, on the book page and the Bridge page's job rows.
 */
export function isBookKind(kind: string): boolean {
  return BOOK_KINDS.includes(kind);
}

/** The book's jobs of these kinds (the book page's, by default) that are still open. */
function openBookJobs<J extends Pick<BridgeJob, 'kind' | 'state'>>(
  jobs: readonly J[] | undefined,
  kinds: readonly string[] = BOOK_KINDS,
): J[] {
  return jobs?.filter((j) => kinds.includes(j.kind) && isOpen(j.state)) ?? [];
}

/**
 * Whether the Generate action is offered at all: community metadata is on (the
 * generated content is served through /meta, which needs it) and an online
 * Bridge offers the sidecars family.
 */
export function generateAvailable(server: ServerInfo | undefined): boolean {
  if (!server?.capabilities.metadata || !server.capabilities.bridge) return false;
  return server.bridge?.features.includes(FEATURE_SIDECARS) ?? false;
}

/**
 * Whether the contributions module is on (Settings > Modules, and an online
 * Bridge that can contribute: the capability is both). Off, every Contribute,
 * Share and Suggest corrections control is gone.
 */
export function contributionsOn(server: ServerInfo | undefined): boolean {
  return Boolean(server?.capabilities.contributions);
}

/**
 * Whether a generate dialog offers the contribute switch: the module is on and
 * the Bridge can file contributions now (`canContribute`: the estimate's, which
 * the server reads from the Bridge's checklist, else its older figures). The
 * switch then starts on: a signed-in Bridge contributes unless told not to.
 */
export function contributeOffered(server: ServerInfo | undefined, canContribute: boolean): boolean {
  return contributionsOn(server) && canContribute;
}

/**
 * Whether "Detect chapters" is offered (Health's books without chapters): an
 * online Bridge offers the chapters family (chapters.detect). It needs no
 * community metadata: the chapters are the book's own.
 */
export function detectAvailable(server: ServerInfo | undefined): boolean {
  if (!server?.capabilities.bridge) return false;
  return server.bridge?.features.includes(FEATURE_CHAPTERS) ?? false;
}

/** What the Detect chapters confirmation says about the books it queues. */
export interface DetectPlan {
  /**
   * The transcription time in hours, all books together; null without the
   * Bridge's figures (or a figure of 0), any known length, or a total that
   * rounds to nothing.
   */
  asrHours: number | null;
  /** A book's library the Bridge can't write to: the server refuses its job. */
  notWritable: boolean;
}

/**
 * The Detect chapters confirmation's figures, from the Bridge's status (its
 * heartbeat's ASR figure and library mappings): the transcription time over
 * the books' known lengths, rounded per book to hundredths of an hour as the
 * server's generate estimate rounds asr_hours (and, as estimateView reads that,
 * no time at all is no estimate), and whether any book's library can't be
 * written to.
 */
export function detectPlan(
  status: Pick<BridgeStatus, 'libraries' | 'estimates'> | undefined,
  books: readonly Pick<AdminBook, 'library_id' | 'duration'>[],
): DetectPlan {
  const perHour = status?.estimates?.sidecars?.asr_seconds_per_audio_hour ?? 0;
  const total = books
    .filter((b) => b.duration > 0)
    .reduce((sum, b) => sum + Math.round(((b.duration / 3600) * perHour) / 36) / 100, 0);
  const writable = (id: number) =>
    mappingState(status?.libraries.find((l) => l.id === id)?.mapping ?? null) === 'ready';
  return {
    asrHours: total > 0 ? total : null,
    notWritable: status ? books.some((b) => !writable(b.library_id)) : false,
  };
}

/**
 * Whether the book page should ask for its generate and describe jobs at all: a
 * server that knows the Bridge (it reports the capability, on or off) with
 * metadata on. A job queued while the Bridge was online stays worth showing
 * while it's away.
 */
export function generateJobsKnown(server: ServerInfo | undefined): boolean {
  return Boolean(server?.capabilities.metadata && server.capabilities.bridge !== undefined);
}

/**
 * Whether the book page should follow its chapter detection jobs: a server
 * that knows the Bridge (on or off). Detection needs no community metadata, so
 * unlike generateJobsKnown this doesn't ask for it.
 */
export function detectJobsKnown(server: ServerInfo | undefined): boolean {
  return server?.capabilities.bridge !== undefined;
}

/**
 * What the card offers (BRIDGE-PLAN.md Phase 1e, the one offer rule the player
 * follows too): `covered` when the community has both characters and recaps
 * (no Generate; a line says so and links to the Characters and recaps card,
 * even over files generated here before, which the community's masks), else
 * Regenerate while either dimension is generated here and shown
 * (`generatedShown`), else Generate. Generated content only ever fills a
 * dimension the community lacks (/meta's per-dimension merge), so Generate
 * stays offered while either is missing. `community` is the community's own
 * coverage (the estimate's `has.community`), never generated.
 */
export type GenerateAction = 'generate' | 'regenerate' | 'covered';

/** The two parts a generate job writes and the community can cover. */
const DIMENSIONS: readonly ShareDimension[] = ['characters', 'recaps'];

export function generateAction(has: {
  community: SidecarsCoverage;
  local: SidecarsCoverage;
}): GenerateAction {
  if (has.community.characters && has.community.recaps) return 'covered';
  return DIMENSIONS.some((d) => generatedShown(has, d)) ? 'regenerate' : 'generate';
}

/**
 * Whether a dimension is generated here AND shown (server#218, the one rule the
 * player reads from /meta's `work.generated`): the book has the file and the
 * community lacks that dimension, so /meta lays it in. `local` counts every
 * generated file, one the community's dimension masks included (recaps only
 * with a recap list); a masked file shows nowhere, so it is no reason for
 * Regenerate, nor anything to share.
 */
export function generatedShown(
  has: { community: SidecarsCoverage; local: SidecarsCoverage },
  dimension: ShareDimension,
): boolean {
  return has.local[dimension] && !has.community[dimension];
}

/**
 * The community issues filed for the book's generated files, by what each
 * offers (`characters`, `recaps`): the Characters and recaps card's
 * "Contributed, waiting for review" links, and what Share no longer offers.
 * Read from the finished jobs newest first: each finished share adds the
 * issues it filed (a share of one dimension leaves the other's link standing),
 * down to the newest finished generate job, whose issues count too and before
 * which none do (that run made new content, not yet offered). An open or
 * failed job since doesn't hide them (they still wait). Whether a contribution
 * was reviewed doesn't reach the server yet (decision D8).
 */
export function contributedLinks(
  jobs: readonly Pick<BridgeJob, 'kind' | 'state' | 'result'>[] | undefined,
): ContributedLinks {
  const out: ContributedLinks = {};
  for (const j of jobs ?? []) {
    if (j.state !== 'done' || (j.kind !== KIND_GENERATE && j.kind !== KIND_CONTRIBUTE)) continue;
    for (const c of generateResult(j.result)?.contributed ?? []) {
      if ((c.what === 'characters' || c.what === 'recaps') && !out[c.what]) out[c.what] = c.url;
    }
    if (j.kind === KIND_GENERATE) break;
  }
  return out;
}

/** A generate job's community issues for the two dimensions it offers. */
export type ContributedLinks = { characters?: string; recaps?: string };

/** The two things a book's generated files offer the community. */
export type ShareDimension = 'characters' | 'recaps';

/**
 * What "Share with the community" would offer: each dimension generated here
 * that the community lacks and no finished job has filed yet.
 */
export function shareDimensions(
  has: { community: SidecarsCoverage; local: SidecarsCoverage },
  links: ContributedLinks,
): ShareDimension[] {
  return DIMENSIONS.filter((d) => generatedShown(has, d) && !links[d]);
}

/**
 * Whether the Community card offers "Share with the community" (Phase 2b's
 * contribute later), and for what: the module is on, an online Bridge offers
 * the sidecars family and can contribute now, the community answered (unknown
 * is never "lacks"), the book's jobs have loaded (what was filed already is
 * read from them), no generate or share job is open for the book (the server
 * refuses one then), and something generated here is still to offer. Empty
 * when not offered.
 */
export function shareOffered(
  server: ServerInfo | undefined,
  e: Pick<BridgeEstimate, 'can_contribute' | 'has' | 'open_job'> | undefined,
  jobs: readonly Pick<BridgeJob, 'kind' | 'state' | 'result'>[] | undefined,
): ShareDimension[] {
  if (!contributionsOn(server) || !generateAvailable(server)) return [];
  if (!e?.can_contribute || e.has.community_unknown || !jobs) return [];
  // The estimate's open job: a generate run (it may contribute itself) or a
  // share already queued (its status shows; never a second Share).
  const oj = e.open_job;
  if (oj && (oj.kind === KIND_GENERATE || oj.kind === KIND_CONTRIBUTE) && isOpen(oj.state))
    return [];
  if (openBookJobs(jobs, [KIND_GENERATE, KIND_CONTRIBUTE]).length) return [];
  return shareDimensions(e.has, contributedLinks(jobs));
}

/** The share job for a book: only the dimensions still to offer (the Bridge skips what the community has). */
export function shareRequest(
  book: { library_id: number; path: string },
  dimensions: readonly ShareDimension[],
): BridgeJobRequest {
  const params: SidecarsContributeParams = { dimensions: [...dimensions] };
  return {
    kind: KIND_CONTRIBUTE,
    library_id: book.library_id,
    path: book.path,
    params: { ...params },
  };
}

/**
 * How often a book's generate and describe jobs are asked again: about every
 * 10 s while one is queued or working, every minute while one is parked (it
 * waits on a person or a reset), else not at all.
 */
export const GENERATE_POLL_MS = 10_000;
export const GENERATE_PARKED_POLL_MS = 60_000;

export function generatePollMs(
  jobs: readonly Pick<BridgeJob, 'kind' | 'state'>[] | undefined,
): number | false {
  const open = openBookJobs(jobs);
  if (open.some((j) => j.state !== 'needs_attention')) return GENERATE_POLL_MS;
  return open.length ? GENERATE_PARKED_POLL_MS : false;
}

/** The kinds whose open job keeps a new generate job from being queued (blocksGenerate). */
const GENERATE_BLOCKER_KINDS: readonly string[] = [KIND_DETECT, KIND_CONTRIBUTE, KIND_READALONG];

/**
 * Whether a job keeps a new generate job from being queued for its book: a
 * chapter detection (the server's detect_open), a share with the community
 * (contribute_open, Phase 2b) or a read-along (readalong_open, Phase 3c)
 * queued or working, not being cancelled. A parked one gives way (the generate
 * job cancels it: a detection's chapters it finds itself, a share it offers
 * again from the new run, a read-along is made again after), as one being
 * cancelled does,
 * and so does a share queued while the contributions module is off
 * (`contributions`, its toggle: no claim hands that share out, so the server
 * cancels it for the generate job too).
 */
export function blocksGenerate(
  j: Pick<BridgeJob, 'kind' | 'state' | 'cancel_requested'>,
  contributions = true,
): boolean {
  if (!GENERATE_BLOCKER_KINDS.includes(j.kind) || j.cancel_requested) return false;
  if (j.state === 'queued') return contributions || j.kind !== KIND_CONTRIBUTE;
  return j.state === 'claimed' || j.state === 'running';
}

/**
 * The book's job that keeps Generate from being offered now (blocksGenerate,
 * with the contributions module's toggle): from its job list once loaded (the
 * live answer), else the estimate's `open_job`, which names such a job when no
 * generate job is open.
 */
export function generateBlocker(
  jobs: readonly BridgeJob[] | undefined,
  openJob: BridgeJob | undefined,
  contributions = true,
): BridgeJob | undefined {
  if (!jobs) return openJob && blocksGenerate(openJob, contributions) ? openJob : undefined;
  return newestBlocker(jobs, GENERATE_BLOCKER_KINDS, (j) => blocksGenerate(j, contributions));
}

/**
 * The first of kinds whose newest job on the book (the list is newest first)
 * holds a new job back by `blocks`, if any.
 */
export function newestBlocker(
  jobs: readonly BridgeJob[] | undefined,
  kinds: readonly string[],
  blocks: (j: BridgeJob) => boolean,
): BridgeJob | undefined {
  return kinds
    .map((k) => latestJobOf(jobs, k))
    .find((j): j is BridgeJob => j !== undefined && blocks(j));
}

/** The book's newest job of a kind (the list is newest first), if any. */
export function latestJobOf<J extends Pick<BridgeJob, 'kind'>>(
  jobs: readonly J[] | undefined,
  kind: string,
): J | undefined {
  return jobs?.find((j) => j.kind === kind);
}

/**
 * Whether the card offers "Write a description": the Bridge can (online, runs
 * sidecars.describe) and can write to the library (the server refuses a job
 * otherwise), the book has characters or recaps generated here (their notes are
 * what the description is written from), it has no description yet, here or
 * from the community (which must have answered: unknown is never "none"), and
 * no generate, describe or chapter detection job is open for it (a generate job
 * writes one when it finishes; a detection, running or parked, holds the book
 * on the Bridge, which fails a describe meanwhile; the estimate's own open
 * generate or detection job counts too, so a job list not loaded yet can't
 * offer what the server would refuse, but never its share: a share or a
 * correction holds nothing back).
 */
export function describeOffered(
  e: Pick<BridgeEstimate, 'can_describe' | 'writable' | 'has' | 'open_job'> | undefined,
  jobs: readonly Pick<BridgeJob, 'kind' | 'state'>[] | undefined,
): boolean {
  if (!e?.can_describe || !e.writable) return false;
  if (e.open_job && FILE_KINDS.includes(e.open_job.kind)) return false;
  const { local, community, community_unknown } = e.has;
  if (
    !(local.characters || local.recaps) ||
    local.description ||
    community.description ||
    community_unknown
  ) {
    return false;
  }
  return openBookJobs(jobs, FILE_KINDS).length === 0;
}

/** A generated description long enough to clamp, with a Show more toggle (about four lines). */
export const DESCRIPTION_CLAMP_CHARS = 240;

export function clampsDescription(text: string): boolean {
  return text.trim().length > DESCRIPTION_CLAMP_CHARS;
}

// The engine's stage names (state.State) and the Bridge's own steps, each with a
// label of its own (bridge.stage.<name>); any other name reads title-cased.
export const KNOWN_STAGES = [
  'queued',
  'inspecting',
  'splitting',
  'asr',
  'chapter_detecting',
  'sanitizing',
  'qa_sweep',
  'qa_adjudicating',
  'retranscribing',
  'markers_normalizing',
  'spelling_research',
  'correcting',
  'fact_pass',
  'synthesizing',
  'auditing',
  'fixing',
  'validating',
  'ready',
  'contributing',
  'extracting',
  'chapter_mapping',
  'waiting',
  'writing',
  'rescanning',
  'describing',
  'readalong_aligning',
] as const;

/** "qa_sweep" -> "Qa sweep": a name this console has no label for, made readable. */
export function titleCase(name: string): string {
  const words = name.replace(/[_.-]+/g, ' ').trim();
  return words ? words[0].toUpperCase() + words.slice(1) : '';
}

/** A stage's label key and its fallback (a stage the console doesn't know reads title-cased). */
export function stageLabel(stage: string): { key: string; fallback: string } {
  return { key: `bridge.stage.${stage}`, fallback: titleCase(stage) };
}

// The engine's park codes (state.ParkCode) and the Bridge's own, each with a
// sentence (bridge.park.<code>); any other code is the generic one with the code.
export const KNOWN_PARKS = [
  'agent_unavailable',
  'agent_rate_limited',
  'agent_validation_exhausted',
  'markers_not_confident',
  'chapters_not_detected',
  'qa_no_converge',
  'spelling_gate_failure',
  'media_tools_unavailable',
  'asr_unavailable',
  'manifest_changed',
  'fix_loop_exhausted',
  'asr_decode_timeout',
  'asr_worker_waiting',
  'contrib_unavailable',
  'share_unconfirmed',
  'core_needed',
  'core_pending',
  'ebook_unreadable',
  'ebook_no_chapters',
  'ebook_chapters_not_confident',
  'budget_exceeded',
  'supervisor_escalated',
  'supervisor_budget',
  'book_not_writable',
  'library_not_writable',
  'agent_credential_refused',
] as const;

/** A park code's sentence key: its own, or the generic one (which names the code). */
export function parkKey(code: string): string {
  return (KNOWN_PARKS as readonly string[]).includes(code)
    ? `bridge.park.${code}`
    : 'bridge.park.unknown';
}

/**
 * Park codes whose console wording already says what to do, so the Bridge's own
 * hint is left out rather than stacked under it in other words (BRIDGE-19: a
 * chapters job's hint spoke of "a new generate job").
 */
const PARKS_WITH_OWN_HINT: readonly string[] = ['chapters_not_detected'];

/** The hint to show under a park's wording: the Bridge's, else the job's error; none when the wording has its own. */
export function parkHint(
  code: string | undefined,
  hint: string | undefined,
  error: string,
): string | undefined {
  if (code && PARKS_WITH_OWN_HINT.includes(code)) return undefined;
  return hint ?? (error || undefined);
}

/** A lower-case phrase as a sentence: from a capital, with a closing full stop. */
function asSentence(phrase: string): string {
  const s = phrase.charAt(0).toUpperCase() + phrase.slice(1);
  return /[.!?]$/.test(s) ? s : `${s}.`;
}

/** How a cancelled job reads: who cancelled it, the server's reason, and the park it was cancelled from. */
export interface CancelledView {
  /** An admin asked (cancel_requested), not the server for a reason of its own. */
  byAdmin: boolean;
  /** The server's own reason as a sentence, when it cancelled the job itself. */
  reason?: string;
  /** The park the job was waiting in, with the Bridge's plain hint (never the raw error). */
  park?: { code: string; hint?: string };
}

/** Whether the server cancelled the job (or asked it to stop) for the reason in its error. */
export function isServerCancelled(job: Pick<BridgeJob, 'error_code'>): boolean {
  return job.error_code === 'server_cancelled';
}

export function cancelledView(
  job: Pick<BridgeJob, 'error' | 'error_code' | 'cancel_requested' | 'progress'>,
): CancelledView {
  if (isServerCancelled(job)) return { byAdmin: false, reason: asSentence(job.error) };
  const park = generateProgress(job.progress).park;
  const hint = park ? parkHint(park.code, park.hint, '') : undefined;
  return {
    byAdmin: job.cancel_requested,
    ...(park ? { park: { code: park.code, ...(hint ? { hint } : {}) } } : {}),
  };
}

/** A parked job's page on the Bridge (`<ui_url>#/jobs/<id>`), only for an http(s) ui_url. */
export function bridgeJobLink(uiUrl: string | undefined, jobId: number): string | undefined {
  return bridgeTabLink(uiUrl, `jobs/${jobId}`);
}

/** A figure that can't be below zero (a count, an ETA, a cost), else undefined. */
const amount = (v: unknown): number | undefined => {
  const n = num(v);
  return n !== undefined && n >= 0 ? n : undefined;
};

/** A generate job's progress as the card words it; every field only when the Bridge sent it. */
export interface GenerateProgress {
  /** The engine stage, else the step. */
  stage?: string;
  message?: string;
  /** The message by its code, which the card words in the admin's language (progressText). */
  said?: Phrase;
  /**
   * The job has the book but waits for its turn at the Bridge's one speech
   * recognition slot, at whatever stage (`asr_turn_wait`): the sentence to show
   * instead of the stage, which isn't moving, with no message, count or ETA.
   */
  wait?: Phrase;
  done?: number;
  total?: number;
  etaSeconds?: number;
  costUsd?: number;
  park?: { code: string; hint?: string; retryAt?: string };
}

/** Reads a sidecars.generate progress leniently (the server stores it opaquely). */
export function generateProgress(progress: unknown): GenerateProgress {
  if (!progress || typeof progress !== 'object') return {};
  const p = progress as Record<string, unknown>;
  // The message (else the step) and the count, as any kind's progress reads.
  const { text: words, said, done, total } = progressOf(p);
  const step = text(p.step);
  const out: GenerateProgress = {};
  // The Bridge's own last steps (the description, saving the files, the
  // rescan) say what is happening; the engine's stage by then is only where it
  // stopped ("done", or "contributing").
  const stage =
    (step === 'describing' || step === 'writing' || step === 'rescanning' ? step : undefined) ??
    text(p.stage) ??
    step;
  if (stage) out.stage = stage;
  // Nothing but a wait is said of a job waiting for its turn: the stage isn't moving.
  if (said?.key === 'bridge.progress.asr_turn_wait') {
    out.wait = said;
  } else {
    // The step alone is no message: it is the stage when there is none. Nor is the
    // Bridge's wording of a stage this console labels (an English restatement of
    // the stage and its count, already shown in the admin's language).
    const labelled = stage !== undefined && (KNOWN_STAGES as readonly string[]).includes(stage);
    if (words && words !== step && !labelled) {
      out.message = words;
      if (said) out.said = said;
    }
    if (done !== undefined && total !== undefined) {
      out.done = done;
      out.total = total;
    }
    const eta = amount(p.eta_seconds);
    if (eta !== undefined) out.etaSeconds = eta;
  }
  const cost = amount(p.cost_usd);
  if (cost !== undefined) out.costUsd = cost;
  if (p.park && typeof p.park === 'object') {
    const k = p.park as Record<string, unknown>;
    const code = text(k.code);
    if (code) {
      out.park = { code };
      const hint = text(k.hint);
      if (hint) out.park.hint = hint;
      const retryAt = text(k.retry_at);
      if (retryAt && !Number.isNaN(Date.parse(retryAt))) out.park.retryAt = retryAt;
    }
  }
  return out;
}

/** A finished generate (or describe) job's result as the card words it. */
export interface GenerateResult {
  characters?: number;
  recaps?: number;
  /** A chapters.detect job's chapters found. */
  chapters?: number;
  costUsd?: number;
  /** The description was written (true) or not (false, with why); absent from an older Bridge. */
  description?: boolean;
  descriptionError?: string;
  /** The community issues filed (http(s) links only), by what each offers. */
  contributed: { what: string; url: string }[];
  /**
   * Why a generate job that was to share kept its results local (the Bridge's
   * code: `contributions_off` when the server's Contributions module was
   * turned off, server#218); absent when it shared, or from an older Bridge.
   */
  shareSkipped?: string;
  /** A share job's dimensions the community already had (nothing filed for them). */
  covered?: string[];
  /** A corrections job's issue (an http(s) link) and its number. */
  issue?: { url: string; number?: number };
  /** A corrections job's change count, and its fields by who applies them. */
  changes?: number;
  auto?: string[];
  maintainer?: string[];
  /** A read-along job's share of the ebook's text it lined up (0 to 1). */
  coverage?: number;
  /** A read-along job transcribed the audio (false: it reused the Bridge's transcript). */
  transcribed?: boolean;
  /** A read-along job's ebook was written from the narration. */
  fromNarration?: boolean;
  /** A read-along job's warning, as the Bridge wrote it: the chapters that lost text. */
  warning?: string;
}

/** A list of non-blank strings from an opaque result, else undefined. */
function strings(v: unknown): string[] | undefined {
  if (!Array.isArray(v)) return undefined;
  return v.map(text).filter((s): s is string => s !== undefined);
}

/** Reads a sidecars.generate (or chapters.detect) result leniently, or null when it holds none of its facts. */
export function generateResult(result: unknown): GenerateResult | null {
  if (!result || typeof result !== 'object') return null;
  const r = result as Record<string, unknown>;
  const out: GenerateResult = { contributed: [] };
  const characters = amount(r.characters);
  if (characters !== undefined) out.characters = characters;
  const recaps = amount(r.recaps);
  if (recaps !== undefined) out.recaps = recaps;
  const chapters = amount(r.chapters);
  if (chapters !== undefined) out.chapters = chapters;
  const cost = amount(r.cost_usd);
  if (cost !== undefined) out.costUsd = cost;
  if (typeof r.description === 'boolean') out.description = r.description;
  const why = text(r.description_error);
  if (out.description === false && why) out.descriptionError = why;
  if (r.contributed && typeof r.contributed === 'object') {
    for (const [what, url] of Object.entries(r.contributed as Record<string, unknown>)) {
      const safe = typeof url === 'string' ? safeHttpUrl(url) : undefined;
      if (safe) out.contributed.push({ what, url: safe });
    }
  }
  const shareSkipped = text(r.share_skipped);
  if (shareSkipped) out.shareSkipped = shareSkipped;
  const covered = strings(r.covered);
  if (covered?.length) out.covered = covered;
  const issueUrl = typeof r.issue_url === 'string' ? safeHttpUrl(r.issue_url) : undefined;
  if (issueUrl) {
    out.issue = { url: issueUrl };
    const n = amount(r.issue_number);
    if (n) out.issue.number = n;
  }
  // The change count, or the changes themselves.
  const changes = Array.isArray(r.changes) ? r.changes.length : amount(r.changes);
  if (changes !== undefined) out.changes = changes;
  const auto = strings(r.auto);
  if (auto?.length) out.auto = auto;
  const maintainer = strings(r.maintainer);
  if (maintainer?.length) out.maintainer = maintainer;
  const coverage =
    r.coverage && typeof r.coverage === 'object'
      ? amount((r.coverage as Record<string, unknown>).text)
      : undefined;
  if (coverage !== undefined && coverage <= 1) out.coverage = coverage;
  if (typeof r.transcribed === 'boolean') out.transcribed = r.transcribed;
  if (r.from_narration === true) out.fromNarration = true;
  const warning = text(r.warning);
  if (warning) out.warning = warning;
  const any =
    out.characters !== undefined ||
    out.recaps !== undefined ||
    out.chapters !== undefined ||
    out.costUsd !== undefined ||
    out.description !== undefined ||
    out.contributed.length > 0 ||
    out.shareSkipped !== undefined ||
    out.covered !== undefined ||
    out.issue !== undefined ||
    out.changes !== undefined ||
    out.coverage !== undefined ||
    out.transcribed !== undefined ||
    out.fromNarration !== undefined ||
    out.warning !== undefined;
  return any ? out : null;
}

/**
 * An ETA rounded to what a person can use: a minute at least, whole minutes
 * under an hour, 5 minutes under ten hours, then half hours.
 */
export function roundEta(seconds: number): number {
  if (!Number.isFinite(seconds) || seconds <= 0) return 0;
  if (seconds < 60) return 60;
  const step = seconds < 3600 ? 60 : seconds < 36_000 ? 300 : 1800;
  return Math.max(step, Math.round(seconds / step) * step);
}

/**
 * The confirmation dialog's estimate, as facts the dialog words: the ebook's
 * file when it reads one, the transcription it needs, the agent cost the
 * Bridge's history predicts, and what stops or warns.
 */
export interface EstimateView {
  ebook?: { name: string; path: string };
  /** Transcription hours; 0 = none needed (an ebook); null = no estimate yet. */
  asrHours: number | null;
  /** The expected agent cost; null = no estimate yet. */
  costUsd: number | null;
  /** The Bridge's agent runs on a subscription: the cost is an estimate of usage. */
  subscription: boolean;
  /** The agent isn't ready: the job parks until it is. */
  agentNotReady: boolean;
  /** The Bridge hasn't sent its figures yet: whether the agent is ready isn't known. */
  noFigures: boolean;
  /** The Bridge can't write to the library: nothing can be queued. */
  notWritable: boolean;
}

export function estimateView(e: BridgeEstimate): EstimateView {
  const ebook = e.source === 'ebook';
  const asr = amount(e.asr_hours);
  return {
    ...(ebook && e.ebook ? { ebook: { name: relBaseName(e.ebook), path: e.ebook } } : {}),
    asrHours: ebook ? 0 : asr && asr > 0 ? asr : null,
    costUsd: amount(e.agent_cost_usd) ?? null,
    subscription: e.subscription,
    agentNotReady: e.figures && !e.agent_ready,
    noFigures: !e.figures,
    notWritable: !e.writable,
  };
}

/** Where the results appear, by the contribute choice. */
export function destinationKey(contribute: Contribute): string {
  return contribute === 'issue' ? 'bridge.generate.whereIssue' : 'bridge.generate.whereLocal';
}

/** Where generated content goes: this server only, or offered to the community too. */
export type Contribute = NonNullable<SidecarsGenerateParams['contribute']>;

/**
 * The jobs queued for books already in reading order (the book dialog's
 * chosen series books around the book, or the series batch's queue), each book once.
 * Ids ascend, so the Bridge claims them in that order.
 */
export function generatePlan(
  books: readonly { library_id: number; path: string }[],
  contribute: Contribute,
): BridgeJobRequest[] {
  const params: SidecarsGenerateParams = { source: 'auto', contribute };
  const seen = new Set<string>();
  const out: BridgeJobRequest[] = [];
  for (const b of books) {
    const key = refKey(b);
    if (seen.has(key)) continue;
    seen.add(key);
    out.push({
      kind: KIND_GENERATE,
      library_id: b.library_id,
      path: b.path,
      params: { ...params },
    });
  }
  return out;
}

/**
 * A series' books in reading order for the batch: by their position in this
 * series (each spelling of it), books without one last in the order they came,
 * each book once.
 */
export function seriesBatchOrder<B extends AdminBook>(books: readonly B[], series: string): B[] {
  const seen = new Set<string>();
  const unique = books.filter((b) => {
    const key = refKey(b);
    if (seen.has(key)) return false;
    seen.add(key);
    return true;
  });
  // Its position in this series; 0 when it has none.
  const pos = (b: B) => spanIn(b, series).position;
  return unique
    .map((b, i) => ({ b, i, p: pos(b) }))
    .sort((x, y) => {
      const xa = x.p > 0;
      const ya = y.p > 0;
      if (xa !== ya) return xa ? -1 : 1;
      return (xa && x.p !== y.p ? x.p - y.p : 0) || x.i - y.i;
    })
    .map((x) => x.b);
}

/** What the series batch knows of a book once its estimate answered (or failed). */
export interface BatchCheck {
  /** It has recaps already, from the community or its own folder: skipped. */
  covered: boolean;
  /**
   * A generate job is already open for it (and not being cancelled), or its
   * chapters are being found (the estimate's `open_job` names that job): skipped.
   */
  open: boolean;
  /**
   * It couldn't be checked (its estimate failed: a book gone since the list was
   * read, the Bridge away; or the community couldn't be asked): skipped rather
   * than queued on a guess, since the community may have its recaps.
   */
  unknown: boolean;
  /** The Bridge can't write to its library. */
  notWritable: boolean;
  /** Its expected agent cost; null when there is no estimate. */
  costUsd: number | null;
  /** The Bridge's agent is on a subscription: the cost is an estimate of usage. */
  subscription: boolean;
  /** The Bridge can offer the results to the community. */
  canContribute: boolean;
}

export function batchCheck(e: BridgeEstimate | undefined): BatchCheck {
  if (!e) {
    return {
      covered: false,
      open: false,
      unknown: true,
      notWritable: false,
      costUsd: null,
      subscription: false,
      canContribute: false,
    };
  }
  const covered = e.has.community.recaps || e.has.local.recaps;
  return {
    covered,
    // A job being cancelled ends without running, so it doesn't cover the book:
    // queueing it again ends it and queues a new one (the server's Enqueue).
    open: Boolean(e.open_job && isOpen(e.open_job.state) && !e.open_job.cancel_requested),
    unknown: !covered && Boolean(e.has.community_unknown),
    notWritable: !e.writable,
    costUsd: amount(e.agent_cost_usd) ?? null,
    subscription: e.subscription,
    canContribute: e.can_contribute,
  };
}

/** The series batch's plan: the books to queue (in order), what they cost in all, and how many were skipped and why. */
export interface BatchPlan<B> {
  queue: B[];
  covered: number;
  open: number;
  unknown: number;
  /** A book to be queued is in a library the Bridge can't write to: nothing can be. */
  notWritable: boolean;
  /** The queued books' agent cost in all; null when any has no estimate (or none is queued). */
  costUsd: number | null;
  subscription: boolean;
  /** Every book to be queued may be contributed (the Bridge can): the contribute choice is offered. */
  canContribute: boolean;
}

export function batchPlan<B extends { library_id: number; path: string }>(
  ordered: readonly B[],
  checks: ReadonlyMap<string, BatchCheck>,
): BatchPlan<B> {
  const plan: BatchPlan<B> = {
    queue: [],
    covered: 0,
    open: 0,
    unknown: 0,
    notWritable: false,
    costUsd: 0,
    subscription: false,
    canContribute: true,
  };
  for (const b of ordered) {
    const c = checks.get(refKey(b));
    if (c?.covered) plan.covered++;
    else if (c?.open) plan.open++;
    else if (!c || c.unknown) plan.unknown++;
    else {
      // Only a book that would be queued can stop the batch.
      if (c.notWritable) plan.notWritable = true;
      plan.costUsd = plan.costUsd === null || c.costUsd === null ? null : plan.costUsd + c.costUsd;
      plan.subscription ||= c.subscription;
      plan.canContribute &&= c.canContribute;
      plan.queue.push(b);
    }
  }
  if (!plan.queue.length) {
    plan.costUsd = null;
    plan.canContribute = false;
  }
  return plan;
}

/**
 * What the book dialog's plan costs in all: this book (its estimate) and the
 * other books it queues with it (each costed as audio from its length). A
 * total is null when any book's figure is unknown; `books` counts the runs.
 */
export function planEstimate(
  e: BridgeEstimate,
  others: readonly Pick<EarlierBook, 'asr_hours' | 'agent_cost_usd'>[],
): { books: number; asrHours: number | null; costUsd: number | null } {
  const v = estimateView(e);
  let { asrHours, costUsd } = v;
  for (const b of others) {
    // Another book is costed as audio: no transcription figure is no estimate.
    const asr = amount(b.asr_hours);
    asrHours = asrHours === null || !asr ? null : asrHours + asr;
    const cost = amount(b.agent_cost_usd);
    costUsd = costUsd === null || cost === undefined ? null : costUsd + cost;
  }
  return { books: others.length + 1, asrHours, costUsd };
}

/**
 * The generate dialog's choice over the book's series (server#638): the missing
 * books before it and then it (`upTo`, the default), every missing book of the
 * list in reading order (`whole`), or the book alone (`just`).
 */
export type SeriesChoice = 'upTo' | 'whole' | 'just';

/** Where a listed book's place in the series starts (a range's start). */
const placeStart = (b: SeriesBook) => parseFloat(b.series_index);

/**
 * The series block's books split around the dialog's book, in reading order,
 * and `earlier`: the ones before it that start below its place. A copy at its
 * place, or a single book at a range's start, is listed before it but is never
 * generated first or built on (the server's `earlier` alike).
 */
function aroundCurrent(books: readonly SeriesBook[]): {
  before: SeriesBook[];
  earlier: SeriesBook[];
  current?: SeriesBook;
  after: SeriesBook[];
} {
  const at = books.findIndex((b) => b.current);
  if (at < 0) return { before: [], earlier: [], after: [] };
  const current = books[at];
  const before = books.slice(0, at);
  const start = placeStart(current);
  return {
    before,
    earlier: before.filter((b) => !(placeStart(b) >= start)),
    current,
    after: books.slice(at + 1),
  };
}

const missing = (b: SeriesBook) => b.state === 'missing';

/**
 * The choices worth offering, in order: `upTo` while an earlier book is
 * missing, `whole` while one after it is, and `just` beside either; none when
 * every choice would queue the book alone.
 */
export function seriesChoices(books: readonly SeriesBook[]): SeriesChoice[] {
  const { earlier, after } = aroundCurrent(books);
  const out: SeriesChoice[] = [];
  if (earlier.some(missing)) out.push('upTo');
  if (after.some(missing)) out.push('whole');
  return out.length ? [...out, 'just'] : [];
}

/** The choice the dialog starts on: `upTo` when offered, else the book alone. */
export function defaultSeriesChoice(books: readonly SeriesBook[]): SeriesChoice {
  return seriesChoices(books)[0] === 'upTo' ? 'upTo' : 'just';
}

/**
 * The books a choice queues besides the dialog's book, in reading order: only
 * missing ones (a book done, with an open generate job, busy with another job
 * or that couldn't be checked is never queued), `upTo` only the earlier ones.
 * The dialog's book goes in its place among them. `busy` is the busy books the
 * choice passes over (its range's, none for `just`), which the dialog counts
 * apart.
 */
export function seriesChoiceBooks(
  books: readonly SeriesBook[],
  choice: SeriesChoice,
): { before: SeriesBook[]; after: SeriesBook[]; busy: SeriesBook[] } {
  const { before, earlier, after } = aroundCurrent(books);
  const inBefore = choice === 'just' ? [] : choice === 'upTo' ? earlier : before;
  const inAfter = choice === 'whole' ? after : [];
  return {
    before: inBefore.filter(missing),
    after: inAfter.filter(missing),
    busy: [...inBefore, ...inAfter].filter((b) => b.state === 'busy'),
  };
}

/** Each series state's label; the one list of the states this console knows. */
const SERIES_STATE_KEY = {
  done: 'bridge.generate.series.state.done',
  queued: 'bridge.generate.series.state.queued',
  generating: 'bridge.generate.series.state.generating',
  waiting: 'bridge.generate.series.state.waiting',
  busy: 'bridge.generate.series.state.busy',
  missing: 'bridge.generate.series.state.missing',
  unknown: 'bridge.generate.series.state.unknown',
} as const satisfies Record<SeriesBookState, string>;

/**
 * A listed book's state label (a done book's by where its recaps come from); a
 * state from a newer server reads as one that couldn't be checked, never as done.
 */
export function seriesStateKey(b: Pick<SeriesBook, 'state' | 'recaps_from'>): string {
  if (b.state === 'done' && b.recaps_from === 'community')
    return 'bridge.generate.series.state.doneCommunity';
  return SERIES_STATE_KEY[knownKey(SERIES_STATE_KEY, b.state) ?? 'unknown'];
}

/**
 * The one sentence saying what the run builds on, from the nearest earlier book
 * (aroundCurrent): an open generate job there means it waits for that book
 * and builds on it; a missing one goes first when the choice queues it, else
 * the book starts without it; a done one is built on, unless its recaps are
 * only the community's and the Bridge can't build on those
 * (the estimate's `can_carryover`, `carryover`): then the book runs as a series
 * opener; one busy with another job isn't generated now, so the book may start
 * without it (it never goes first); one that couldn't be checked may be missed.
 * No book before it: it opens the series.
 */
export function seriesSentence(
  books: readonly SeriesBook[],
  choice: SeriesChoice,
  carryover: boolean,
): Phrase {
  const { earlier, current } = aroundCurrent(books);
  const prev = earlier.at(-1);
  const values = { book: current?.series_index ?? '', prev: prev?.series_index ?? '' };
  if (!prev) return { key: 'bridge.generate.series.opens', values };
  switch (prev.state) {
    case 'queued':
    case 'generating':
    case 'waiting':
      return { key: 'bridge.generate.series.waits', values };
    case 'missing':
      return {
        key: choice === 'just' ? 'bridge.generate.series.without' : 'bridge.generate.series.first',
        values,
      };
    case 'busy':
      return { key: 'bridge.generate.series.busy', values };
    case 'done':
      return {
        key:
          prev.recaps_from === 'community' && !carryover
            ? 'bridge.generate.series.communityOnly'
            : 'bridge.generate.series.builds',
        values,
      };
    default:
      // 'unknown', or a state from a newer server: never read as done.
      return { key: 'bridge.generate.series.unchecked', values };
  }
}

/**
 * The listed books the dialog may also write a description for (Bridge Phase
 * 1c, describeOffered's rule per book): the Bridge can describe and write the
 * library, the book is done from recaps generated here (their notes are what
 * the description is written from) and is known to have no description, here
 * or the community's. The dialog's own book is left out: its generate run
 * writes one.
 */
export function describeCandidates(
  e: Pick<BridgeEstimate, 'can_describe' | 'writable' | 'series'>,
): SeriesBook[] {
  if (!e.can_describe || !e.writable || !e.series) return [];
  return e.series.books.filter(
    (b) =>
      !b.current && b.state === 'done' && b.recaps_from === 'generated' && b.description === false,
  );
}

/** The describe jobs for books, in their order. */
export function describePlan(
  books: readonly { library_id: number; path: string }[],
): BridgeJobRequest[] {
  return books.map((b) => ({
    kind: KIND_DESCRIBE,
    library_id: b.library_id,
    path: b.path,
    params: {},
  }));
}

/**
 * The dialog's warning that a run rewrites files the book has, as a key, or
 * undefined for none: any generated characters or recaps, and a hand-placed
 * recaps.json holding only a summary, which has.local doesn't count but
 * `has.files` does (server#616), in words of its own. From an older server
 * (no `files`), has.local alone.
 */
export function replaceWarning(e: Pick<BridgeEstimate, 'has'>): string | undefined {
  const { local, files = local } = e.has;
  if (local.characters || local.recaps || files.characters) return 'bridge.generate.replaces';
  return files.recaps ? 'bridge.generate.replacesSummary' : undefined;
}

/**
 * Runs `fn` over the items at most `limit` at a time, resolving every outcome
 * in the items' order (a failure is undefined, never a rejection), and calls
 * `onEach` as each settles. The series batch checks its books this way, so a
 * long series doesn't send every estimate at once.
 */
export async function settleLimited<T, R>(
  items: readonly T[],
  limit: number,
  fn: (item: T) => Promise<R>,
  onEach?: (settled: number) => void,
  signal?: AbortSignal,
): Promise<(R | undefined)[]> {
  const out: (R | undefined)[] = new Array<R | undefined>(items.length).fill(undefined);
  let next = 0;
  let settled = 0;
  const worker = async () => {
    while (next < items.length && !signal?.aborted) {
      const i = next++;
      try {
        out[i] = await fn(items[i]);
      } catch {
        out[i] = undefined;
      }
      onEach?.(++settled);
    }
  };
  await Promise.all(Array.from({ length: Math.max(1, Math.min(limit, items.length)) }, worker));
  return out;
}

/**
 * A failed read-along job's error as a sentence for the card (S265-CARD): the
 * Bridge's "the ebook and the narration don't match: N% lined up" becomes the
 * key and percent of one that says what to do; anything else is shown as the
 * Bridge wrote it, from a capital. The refusal's result says when the edition
 * isn't what to blame, so that advice isn't given: the ebook was written from
 * the narration itself (`fromNarration`), or chapters of the narration lost
 * text (`warning`, which names them and is shown after the sentence).
 */
export function readalongFailure(
  error: string,
  result: Pick<GenerateResult, 'fromNarration' | 'warning'> | null = null,
): { key: string; percent: number; warning?: string } | { text: string } | undefined {
  const text = error.trim();
  const m = /^the ebook and the narration don't match: (\d+)% lined up$/.exec(text);
  if (m) {
    const why = result?.fromNarration ? 'narration' : result?.warning ? 'lostText' : 'noMatch';
    return {
      key: `book.readalong.failed.${why}`,
      percent: Number(m[1]) / 100,
      ...(result?.warning ? { warning: result.warning } : {}),
    };
  }
  return text ? { text: text.charAt(0).toUpperCase() + text.slice(1) } : undefined;
}

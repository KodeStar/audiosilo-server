import i18n, { type TFunction } from 'i18next';
import type { FolderAccess } from '@/api/types';
import { ApiError } from '@/api/client';
import { toast } from './toast';

// Failures a person can fix carry a machine-readable code from the server
// (respond.go); those get localized copy that says how. A code that comes with a
// reason (invalid_target: which rule a field broke) is worded per reason as
// `errors.<code>.<reason>`, with the limit in `max`; a reason this console doesn't
// know yet falls back to the server's own sentence. Anything else is shown
// as the server's message, which is still specific (invalid_override among
// them: the server's sentence names the field and the rule, and the book page
// maps it onto the field itself).
const BY_CODE: Record<string, string> = {
  username_taken: 'errors.usernameTaken',
  username_required: 'setup.account.usernameEmpty',
  name_taken: 'errors.nameTaken',
  last_admin: 'errors.lastAdmin',
  admin_needs_password: 'errors.adminNeedsPassword',
  // A person's email that isn't an address (People > a person > Sign-in).
  invalid_email: 'errors.invalidEmail',
  // People > Waiting sign-ins: Link and Create.
  not_linkable: 'errors.notLinkable',
  user_has_identity: 'errors.userHasIdentity',
  identity_linked: 'errors.identityLinked',
  password_too_short: 'errors.passwordTooShort',
  cannot_delete_self: 'errors.deleteSelf',
  folder_unreadable: 'errors.folderUnreadable',
  root_overlaps: 'errors.rootOverlaps',
  // A podcast library on (or moved to) a folder that already holds audiobooks.
  folder_has_books: 'errors.folderHasBooks',
  // A library the config declares: its name and folder are set there.
  config_library: 'libraries.form.configLocked',
  // A request past one of the server's bounds (a selection of books, a share's
  // rules, a body). The cover upload words its own (book.cover.tooLarge).
  too_large: 'errors.tooLarge',
  unsupported_image: 'book.cover.unsupported',
  // Any action that needs community metadata (a match, Check now) while it's off.
  metadata_off: 'errors.metadataOff',
  // Check now on a server that isn't keeping a local copy (remote mode, or
  // mirror mode saved but not restarted into).
  not_mirror_mode: 'system.mirror.checkNotMirror',
  book_not_found: 'errors.bookNotFound',
  no_access: 'errors.noAccess',
  current_device: 'errors.currentDevice',
  backup_running: 'errors.backupRunning',
  backup_not_found: 'errors.backupNotFound',
  invalid_backup: 'errors.invalidBackup',
  backup_too_new: 'errors.backupTooNew',
  too_many_targets: 'errors.tooManyTargets',
  // Settings > Import: connecting to Audiobookshelf, and an import's state.
  // (interrupted is only ever a failed import's reason: imports.failure.*.)
  invalid_url: 'errors.invalidUrl',
  invalid_import: 'errors.invalidImport',
  abs_unreachable: 'errors.absUnreachable',
  abs_certificate: 'errors.absCertificate',
  abs_certificate_redirect: 'imports.connect.certificateRedirect',
  not_abs: 'errors.notAbs',
  abs_unauthorized: 'errors.absUnauthorized',
  fetch_failed: 'errors.fetchFailed',
  import_running: 'errors.importRunning',
  import_not_found: 'errors.importNotFound',
  import_not_ready: 'errors.importNotReady',
  import_not_applied: 'errors.importNotApplied',
  import_applied: 'errors.importApplied',
  // A match run is working (starting another, applying or counting what an
  // apply takes, clearing matches, unlinking a book).
  match_run_busy: 'errors.matchRunBusy',
  // The match dialog's Accept, refused: the book changed since its proposal.
  book_changed: 'book.match.changedSince',
  // Finding matches by title for the unknown-ASIN books while the report that
  // finds them is off (Health hides the action then; a stale page can still ask).
  report_off: 'errors.reportOff',
  // Household members: assigning someone, making them an admin, deleting an owner.
  member_not_admin: 'errors.memberNotAdmin',
  owner_is_member: 'errors.ownerIsMember',
  owner_is_demo: 'errors.ownerIsDemo',
  self_managed: 'errors.selfManaged',
  has_members: 'errors.hasMembers',
  member_fields_required: 'errors.memberFieldsRequired',
  // The person page disables Assign for a demo account; this is the server's
  // answer when the page was stale.
  member_is_demo: 'user.household.blocked.demo',
  kid_no_password: 'errors.kidNoPassword',
  // Minting or rotating an invite for a kid (409): a kid holds none.
  kid_account: 'errors.kidAccount',
  invalid_keep_members: 'errors.invalidKeepMembers',
  // A member the delete dialog listed is no longer theirs (the owner removed it).
  invalid_delete_members: 'errors.invalidKeepMembers',
  // The Bridge: queueing a job kind the paired Bridge doesn't run, cancelling a
  // job that already ended.
  kind_unavailable: 'errors.kindUnavailable',
  // Audible's Check now for an account whose library was deleted, or one the
  // Bridge removed since the page loaded.
  account_paused: 'errors.accountPaused',
  unknown_account: 'errors.unknownAccount',
  finished: 'errors.jobFinished',
  // Queueing a job that writes (sidecars.generate, sidecars.describe) for a
  // library the Bridge's last heartbeat doesn't report as mapped and writable.
  library_not_writable: 'errors.libraryNotWritable',
  // Queueing sidecars.generate with contribute "issue" on a Bridge that last
  // said it can't contribute (or sent no figures).
  cannot_contribute: 'errors.cannotContribute',
  // Queueing sidecars.describe while a sidecars.generate job is open for the
  // book (it writes the description when it finishes).
  generate_open: 'errors.generateOpen',
  // Queueing sidecars.generate while a chapters.detect job is queued or working
  // for the book (the generate run reuses its transcription once it is done),
  // or sidecars.describe while one is open (both rewrite the book's bridge.json).
  detect_open: 'errors.detectOpen',
  // Queueing chapters.detect while a sidecars.describe job is open for the book.
  describe_open: 'errors.describeOpen',
  // Queueing chapters.detect for a book whose chapter source an admin chose: the
  // chapters found would never be used.
  chapters_chosen: 'errors.chaptersChosen',
  // Queueing chapters.detect for a book whose edited chapters apply: an edit
  // stands over every other source (server#410).
  chapters_edited: 'errors.chaptersEdited',
  // Bridge Phase 2b: a contribution kind (or a generate job offered to the
  // community) while the contributions module is off; a share while one is
  // open for the book; a correction whose value isn't the book's edit any more.
  module_off: 'errors.moduleOff',
  already_matched: 'errors.audibleMatched',
  import_open: 'errors.audibleImportOpen',
  not_available: 'errors.audibleNotAvailable',
  contribute_open: 'errors.contributeOpen',
  not_edited: 'errors.notEdited',
  // Bridge Phase 3c: a generate or detect job while the book's read-along job
  // is queued or working (both run over the same audio on the Bridge), and a
  // read-along job for a book with no ebook.
  readalong_open: 'errors.readalongOpen',
  no_ebook: 'errors.noEbook',
  // Library > LibriVox: the recording is on this server already.
  in_library: 'errors.librivoxInLibrary',
  // Settings > Audible: a title's destination, an account's placement template
  // (bridge.CheckAudibleDestPath, CheckAudibleTemplate); a backup's refusal of
  // a stored one carries the reason (account, title).
  invalid_dest_path: 'errors.invalidDestPath',
  invalid_template: 'errors.invalidTemplate',
};

/**
 * A failure as one sentence for a toast or a field. byCode words a code for one
 * action, over the general wording (a cover upload's too_large names the image).
 */
export function errorMessage(
  err: unknown,
  t: TFunction = i18n.t,
  byCode?: Record<string, string>,
): string {
  if (err instanceof ApiError) {
    if (err.code && err.reason) {
      const text = t(`errors.${err.code}.${err.reason}`, { max: err.max, defaultValue: '' });
      if (text) return text;
    }
    const key = err.code ? (byCode?.[err.code] ?? BY_CODE[err.code]) : undefined;
    if (key) return t(key) + folderAccessText(err.folderAccess, t);
    if (err.status === 429) return t('auth.rateLimited');
    return err.message;
  }
  return t('auth.unreachable');
}

/** The server and folder owner identified by a bounded filesystem check. */
export function folderAccessText(access: FolderAccess | undefined, t: TFunction): string {
  if (!access?.server_user) return '';
  return (
    ' ' +
    t(access.owner ? 'folders.access.owner' : 'folders.access.user', {
      server_user: access.server_user,
      owner: access.owner,
    })
  );
}

/** Toasts a failed action: what didn't happen, and why. */
export function toastError(title: string, err: unknown, byCode?: Record<string, string>) {
  toast.add({ title, description: errorMessage(err, i18n.t, byCode), type: 'error' });
}

/**
 * A form field's message: schema messages are i18n keys (translated here), and
 * server errors set on a field are already sentences.
 */
export function fieldMessage(message: string | undefined, t: TFunction): string | undefined {
  if (!message) return undefined;
  return i18n.exists(message) ? t(message) : message;
}
